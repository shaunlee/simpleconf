package auth

import (
	"strings"
	"testing"
)

func grant(t *testing.T, read, write []string) *Grant {
	t.Helper()
	a, err := New("", []Token{{Token: "t", Read: read, Write: write}})
	if err != nil {
		t.Fatal(err)
	}
	if a.Lookup("T") != nil || a.Lookup("") != nil {
		t.Fatal("an unknown token must have no grant")
	}
	return a.Lookup("t")
}

func TestGrant(t *testing.T) {
	g := grant(t, []string{"app", `fav\.movie`, "list.0", `odd\\`}, []string{"app.flags"})
	read := map[string]bool{
		"app": true, "app.name": true, "app.flags.x": true,
		`fav\.movie`: true, `fav\.movie.year`: true, `a\pp`: true,
		"list.0": true, "list.0.x": true,

		"": false, "apple": false, "ap": false, "fav": false, "fav.movie": false,
		"list": false, "list.1": false, "secret": false, ".app": false, `app\.name`: false,

		// Queries: allowed only from below a readable path.
		"app.#": true, "app.*.x": true, "app.users.#(age>1)#.name": true, "app.x*": true,
		"#": false, "*": false, "ap*": false, "a?p.name": false, "app*": false, "secret.#": false,
		"*.password": false, "[secret,app.#]": false, "app|@this.#": false, "@this.#": false,
		"..#": false, "..0.app.#": false, `fav.#`: false, `fav\.movie.#`: true,
		`odd\.x*`: false, `odd\\.x*`: true, `app\.x.#`: false, `app\*.x`: false,
	}
	for key, want := range read {
		if got := g.CanRead(key); got != want {
			t.Errorf("CanRead(%q) = %v", key, got)
		}
	}
	write := map[string]bool{
		"app.flags": true, "app.flags.x": true, "app.flags.#": true,
		"": false, "app": false, "app.name": false, "app.flagship": false, `fav\.movie`: false, "app.*": false,
	}
	for key, want := range write {
		if got := g.CanWrite(key); got != want {
			t.Errorf("CanWrite(%q) = %v", key, got)
		}
	}
	if !g.CanClone("app.name", "app.flags.name") {
		t.Error("readable to writable should be allowed")
	}
	if g.CanClone("secret", "app.flags.s") || g.CanClone("app.flags", "app.name") {
		t.Error("clone needs read on the source and write on the target")
	}
}

func TestWholeDocument(t *testing.T) {
	full, err := New("root", []Token{{Name: "viewer", Token: "v", Read: []string{"*"}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []*Grant{full.Lookup("root"), Full} {
		for _, k := range []string{"", "a", "#", "a.*"} {
			if !g.CanRead(k) || !g.CanWrite(k) {
				t.Errorf("full access refused %q", k)
			}
		}
	}
	v := full.Lookup("v")
	if !v.CanRead("") || !v.CanRead("*.x") || v.CanWrite("") || v.CanWrite("a") {
		t.Error("read * should allow every read and no write")
	}
}

func TestNewErrors(t *testing.T) {
	r := []string{"a"}
	for want, tokens := range map[string][]Token{
		"no tokens":       nil,
		"is empty":        {{Name: "x", Read: r}},
		"printable":       {{Token: "a b", Read: r}},
		"longer than":     {{Token: strings.Repeat("x", MaxToken+1), Read: r}},
		"neither":         {{Token: "x"}},
		"same as another": {{Token: "x", Read: r}, {Token: "x", Write: r}},
		"queries":         {{Token: "x", Read: []string{"a.*"}}},
		"empty segment":   {{Token: "x", Write: []string{""}}},
	} {
		if _, err := New("", tokens); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}
