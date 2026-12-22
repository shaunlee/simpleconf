// Package auth decides which client may read and write which key paths.
//
// A token carries rules, each a key path that covers itself and everything
// below it. There are only allow rules, so a path spelled in a way that does
// not match a rule is refused rather than let through.
package auth

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/shaunlee/simpleconf/internal/db"
)

// Token is one configured token. Write rules also allow reading.
type Token struct {
	Name  string
	Token string
	Read  []string
	Write []string
}

// everything is the rule that covers the whole document.
const everything = "*"

// Auth holds the configured tokens. A nil *Auth means authentication is off.
type Auth struct {
	// Keyed by hash, so that looking a token up takes no time that depends
	// on how much of a guess is right.
	grants map[[sha256.Size]byte]*Grant
}

// New builds an Auth. full, if set, is a token that may do everything.
func New(full string, tokens []Token) (*Auth, error) {
	if full != "" {
		tokens = append([]Token{{Name: "auth.token", Token: full, Write: []string{everything}}}, tokens...)
	}
	if len(tokens) == 0 {
		return nil, errors.New("auth: no tokens configured")
	}
	a := &Auth{grants: make(map[[sha256.Size]byte]*Grant, len(tokens))}
	for i, t := range tokens {
		name := t.Name
		if name == "" {
			name = fmt.Sprintf("#%d", i+1)
		}
		if t.Token == "" {
			return nil, fmt.Errorf("auth: token %s is empty", name)
		}
		// It travels in an HTTP header and on a line of the TCP protocol.
		for _, c := range []byte(t.Token) {
			if c <= ' ' || c > '~' {
				return nil, fmt.Errorf("auth: token %s may only hold printable ASCII without spaces", name)
			}
		}
		if len(t.Token) > MaxToken {
			return nil, fmt.Errorf("auth: token %s is longer than %d bytes", name, MaxToken)
		}
		if len(t.Read)+len(t.Write) == 0 {
			return nil, fmt.Errorf("auth: token %s has neither read nor write paths", name)
		}
		g := &Grant{}
		var err error
		if g.write, err = parseRules(t.Write); err != nil {
			return nil, fmt.Errorf("auth: token %s: %w", name, err)
		}
		if g.read, err = parseRules(t.Read); err != nil {
			return nil, fmt.Errorf("auth: token %s: %w", name, err)
		}
		g.read = append(g.read, g.write...)
		h := sha256.Sum256([]byte(t.Token))
		if _, dup := a.grants[h]; dup {
			return nil, fmt.Errorf("auth: token %s is the same as another", name)
		}
		a.grants[h] = g
	}
	return a, nil
}

// MaxToken is the longest token accepted, so that a TCP client that has not
// authenticated can be held to a short line.
const MaxToken = 1024

// Lookup returns what token may do, or nil if it is not a known token.
func (a *Auth) Lookup(token string) *Grant {
	return a.grants[sha256.Sum256([]byte(token))]
}

type rule []string // key path segments; none covers the whole document

func parseRules(paths []string) ([]rule, error) {
	rules := make([]rule, 0, len(paths))
	for _, p := range paths {
		if p == everything {
			rules = append(rules, rule{})
			continue
		}
		if !db.IsPlainPath(p) {
			return nil, fmt.Errorf("path %q: queries are not allowed in a rule, only a key path or %q", p, everything)
		}
		segs := db.SplitPath(p)
		for _, s := range segs {
			if s == "" {
				return nil, fmt.Errorf("path %q has an empty segment", p)
			}
		}
		rules = append(rules, segs)
	}
	return rules, nil
}

// Grant is what one token may do.
type Grant struct {
	read, write []rule
}

// Full may do everything. It stands in for a token when authentication is off.
var Full = &Grant{read: []rule{{}}, write: []rule{{}}}

// CanRead reports whether key may be read. key may be a query; "" is the
// whole document.
func (g *Grant) CanRead(key string) bool {
	if coversAll(g.read) {
		return true
	}
	return covers(g.read, queryPrefix(key))
}

// CanWrite reports whether key may be set or deleted. Writes take the path
// literally, query characters included. "" stands for the whole document.
func (g *Grant) CanWrite(key string) bool {
	return coversAll(g.write) || covers(g.write, key)
}

// CanClone reports whether from may be copied to to.
func (g *Grant) CanClone(from, to string) bool {
	return g.CanRead(from) && g.CanWrite(to)
}

// queryPrefix returns the plain segments a query starts with. The query only
// ever descends from there, so whoever may read that may run it. A plain key
// path is returned whole.
func queryPrefix(key string) string {
	dot := 0 // the last separator before the first query character
	for i := 0; i < len(key); i++ {
		switch key[i] {
		case '#', '*', '?':
			return key[:dot]
		case '.':
			dot = i
		case '\\':
			// Skip an escaped dot, but stop at an escaped query character:
			// the key goes to the query engine all the same.
			if i+1 < len(key) && !strings.ContainsRune("#*?", rune(key[i+1])) {
				i++
			}
		}
	}
	return key
}

func coversAll(rules []rule) bool {
	for _, r := range rules {
		if len(r) == 0 {
			return true
		}
	}
	return false
}

func covers(rules []rule, key string) bool {
	if key == "" {
		return false
	}
	segs := db.SplitPath(key)
next:
	for _, r := range rules {
		if len(r) > len(segs) {
			continue
		}
		for i, s := range r {
			if segs[i] != s {
				continue next
			}
		}
		return true
	}
	return false
}
