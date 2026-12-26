package db

// The document is held as a parsed tree rather than as one JSON string. A
// keyed read or write costs O(depth) instead of O(offset), so the cost of an
// operation no longer depends on where in the document the key happens to sit.
//
// Two properties of the gjson/sjson representation this replaces have to be
// preserved exactly, because they are visible through the API:
//
//   - Document order. gjson/sjson keep keys in insertion order, so objects
//     here are ordered, and a key's original JSON text is kept alongside it.
//   - Scalar text. gjson hands back the source bytes of a value, so leaves are
//     stored as raw JSON rather than parsed, and are copied out untouched.
//
// Query paths (`#`, `#(...)`, wildcards) are not reimplemented. They are
// delegated to gjson against the snapshot the tree already maintains; see
// Get in db.go.

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/tidwall/gjson"
)

// textCache holds a container's JSON text from the first read of it until the
// next change to it or to anything below it. Readers fill it while holding
// configMu for reading, so a text built from an older state can never be
// stored after a change; writers drop it while holding configMu for writing.
type textCache struct{ p atomic.Pointer[string] }

func (t *textCache) drop() {
	// Most writes find nothing cached, and a load is cheaper than a store.
	if t.p.Load() != nil {
		t.p.Store(nil)
	}
}

// treeObj is an insertion-ordered object. A deleted key leaves an empty slot
// behind, marked by an empty raws entry: closing the gap at once would mean
// moving and reindexing every key after it.
type treeObj struct {
	keys []string // unescaped, for lookup
	raws []string // the key's JSON text, including quotes; "" in an empty slot
	vals []any
	idx  map[string]int // live keys only
	text textCache
}

func newTreeObj() *treeObj { return &treeObj{idx: map[string]int{}} }

// size is the number of live keys.
func (o *treeObj) size() int { return len(o.idx) }

func (o *treeObj) get(k string) (any, bool) {
	i, ok := o.idx[k]
	if !ok {
		return nil, false
	}
	return o.vals[i], true
}

func (o *treeObj) set(k, raw string, v any) {
	o.text.drop()
	if i, ok := o.idx[k]; ok {
		o.vals[i] = v
		return
	}
	// Callers such as Fiber route params and gjson hand over strings that
	// alias a buffer the next request will reuse. A key already in the tree
	// has to own its bytes.
	k = strings.Clone(k)
	raw = strings.Clone(raw)
	o.idx[k] = len(o.keys)
	o.keys = append(o.keys, k)
	o.raws = append(o.raws, raw)
	o.vals = append(o.vals, v)
}

// put stores v at k. An existing key keeps its JSON text; quoting happens
// only when the key is first inserted. Every write to something below k ends
// in a put here, which is what keeps the cached text of all ancestors right.
func (o *treeObj) put(k string, v any) {
	if i, ok := o.idx[k]; ok {
		o.text.drop()
		o.vals[i] = v
		return
	}
	o.set(k, string(stringifyJSON(k)), v)
}

func (o *treeObj) del(k string) {
	i, ok := o.idx[k]
	if !ok {
		return
	}
	o.text.drop()
	delete(o.idx, k)
	o.keys[i], o.raws[i], o.vals[i] = "", "", nil
	// Empty slots at the end can go at once.
	n := len(o.keys)
	for n > 0 && o.raws[n-1] == "" {
		n--
	}
	o.truncate(n)
	// Closing the gaps only once they are the majority spreads its cost over
	// the deletes that made them.
	if len(o.keys) > 2*len(o.idx) {
		o.compact()
	}
}

func (o *treeObj) truncate(n int) {
	o.keys, o.raws, o.vals = o.keys[:n], o.raws[:n], o.vals[:n]
}

func (o *treeObj) compact() {
	n := 0
	for i, raw := range o.raws {
		if raw == "" {
			continue
		}
		if i != n {
			o.keys[n], o.raws[n], o.vals[n] = o.keys[i], raw, o.vals[i]
			o.idx[o.keys[n]] = n
		}
		n++
	}
	clear(o.keys[n:])
	clear(o.raws[n:])
	clear(o.vals[n:])
	o.truncate(n)
}

// treeArr is an array. A nil element is a null that a write past the end
// padded it with.
type treeArr struct {
	vals []any
	text textCache
}

func (a *treeArr) set(i int, v any) {
	a.text.drop()
	a.vals[i] = v
}

func (a *treeArr) push(v any) {
	a.text.drop()
	a.vals = append(a.vals, v)
}

func (a *treeArr) del(i int) {
	a.text.drop()
	a.vals = slices.Delete(a.vals, i, i+1)
}

// treeLeaf is the raw JSON text of a scalar. It is a string so a keyed read
// can hand the text back without copying it.
type treeLeaf string

// ---- serialization ----

// appendTree appends n's JSON text to b, copying the text of any container
// that has it cached. It does not fill caches itself: only what clients read
// is kept, not every level of the document.
func appendTree(b []byte, n any) []byte {
	switch v := n.(type) {
	case treeLeaf:
		return append(b, v...)
	case *treeObj:
		if t := v.text.p.Load(); t != nil {
			return append(b, *t...)
		}
		b = append(b, '{')
		first := true
		for i, raw := range v.raws {
			if raw == "" {
				continue
			}
			if !first {
				b = append(b, ',')
			}
			first = false
			b = append(b, raw...)
			b = append(b, ':')
			b = appendTree(b, v.vals[i])
		}
		return append(b, '}')
	case *treeArr:
		if t := v.text.p.Load(); t != nil {
			return append(b, *t...)
		}
		b = append(b, '[')
		for i, e := range v.vals {
			if i > 0 {
				b = append(b, ',')
			}
			b = appendTree(b, e)
		}
		return append(b, ']')
	case nil:
		return append(b, "null"...)
	}
	return b
}

var textBufs = sync.Pool{New: func() any { return new([]byte) }}

// buildText renders n in a reused buffer, so that the only allocation is the
// string itself, whatever its size.
func buildText(n any) string {
	buf := textBufs.Get().(*[]byte)
	*buf = appendTree((*buf)[:0], n)
	s := string(*buf)
	textBufs.Put(buf)
	return s
}

// treeText returns n's JSON text, and keeps a container's for the next read.
// The caller holds configMu.
func treeText(n any) string {
	var cache *textCache
	switch v := n.(type) {
	case *treeObj:
		cache = &v.text
	case *treeArr:
		cache = &v.text
	default:
		return buildText(n)
	}
	if t := cache.p.Load(); t != nil {
		return *t
	}
	s := buildText(n)
	cache.p.Store(&s)
	return s
}

// ---- parsing ----

func parseTree(r gjson.Result) any {
	switch {
	case r.IsObject():
		o := newTreeObj()
		r.ForEach(func(k, v gjson.Result) bool {
			o.set(k.String(), k.Raw, parseTree(v))
			return true
		})
		return o
	case r.IsArray():
		a := &treeArr{}
		r.ForEach(func(_, v gjson.Result) bool {
			a.vals = append(a.vals, parseTree(v))
			return true
		})
		return a
	default:
		// Raw aliases the input buffer. A float is rewritten to the same
		// decimal text Set stores, so an old log line like 1e+21 reloads as
		// the value a live write would have kept. An integer is kept verbatim:
		// float64 cannot hold 9007199254740993. Anything else is copied
		// unchanged, including a string's own escape sequences.
		if c, ok := canonicalNumberText(r.Raw); ok {
			return treeLeaf(c)
		}
		return treeLeaf(strings.Clone(r.Raw))
	}
}

// canonicalNumberText accepts a JSON number. Integers are returned unchanged.
// Other numbers are rendered the way valueToNode renders a float64.
func canonicalNumberText(raw string) (string, bool) {
	if len(raw) == 0 || raw[0] == '"' {
		return "", false
	}
	i := 0
	if raw[0] == '-' {
		i++
		if i == len(raw) {
			return "", false
		}
	}
	if raw[i] < '0' || raw[i] > '9' {
		return "", false
	}
	if raw[i] == '0' {
		i++
	} else {
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
	}
	frac := false
	if i < len(raw) && raw[i] == '.' {
		frac = true
		i++
		start := i
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == start {
			return "", false
		}
	}
	exp := false
	if i < len(raw) && (raw[i] == 'e' || raw[i] == 'E') {
		exp = true
		i++
		if i < len(raw) && (raw[i] == '+' || raw[i] == '-') {
			i++
		}
		start := i
		for i < len(raw) && raw[i] >= '0' && raw[i] <= '9' {
			i++
		}
		if i == start {
			return "", false
		}
	}
	if i != len(raw) {
		return "", false
	}
	if !frac && !exp {
		return strings.Clone(raw), true
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return "", false
	}
	return string(strconv.AppendFloat(nil, f, 'f', -1, 64)), true
}

func parseTreeRaw(raw []byte) any { return parseTree(gjson.ParseBytes(raw)) }

// ---- paths ----

// isPlainPath reports whether the path is a plain dot path, so it can take the
// tree walk. Anything else is gjson query syntax and goes to gjson.
func isPlainPath(p string) bool {
	for i := 0; i < len(p); i++ {
		switch p[i] {
		case '#', '*', '?':
			return false
		}
	}
	return true
}

// IsPlainPath reports whether p is a key path rather than a query.
func IsPlainPath(p string) bool { return isPlainPath(p) }

// SplitPath returns the unescaped segments of a key path.
func SplitPath(p string) []string { return splitTreePath(p) }

// splitTreePath splits on unescaped dots, with `\` escaping the next
// character, matching sjson.
func splitTreePath(p string) []string {
	// Without escapes the segments can share the path's memory.
	if strings.IndexByte(p, '\\') < 0 {
		return strings.Split(p, ".")
	}
	out := make([]string, 0, 4)
	cur := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		switch {
		case p[i] == '\\' && i+1 < len(p):
			cur = append(cur, p[i+1])
			i++
		case p[i] == '.':
			out = append(out, string(cur))
			cur = cur[:0]
		default:
			cur = append(cur, p[i])
		}
	}
	return append(out, string(cur))
}

// ---- read ----

func treeLookup(n any, segs []string) (any, bool) {
	for _, s := range segs {
		switch c := n.(type) {
		case *treeObj:
			v, ok := c.get(s)
			if !ok {
				return nil, false
			}
			n = v
		case *treeArr:
			i, err := strconv.Atoi(s)
			if err != nil || i < 0 || i >= len(c.vals) {
				return nil, false
			}
			n = c.vals[i]
		default:
			return nil, false
		}
	}
	return n, true
}

// ---- write ----

type pathError struct{ msg string }

func (e *pathError) Error() string { return e.msg }

func treeSet(n any, segs []string, val any) (any, error) {
	s := segs[0]
	last := len(segs) == 1
	switch c := n.(type) {
	case *treeObj:
		if last {
			c.put(s, val)
			return c, nil
		}
		child, ok := c.get(s)
		if !ok || !isTreeContainer(child) {
			child = newTreeObj()
		}
		nc, err := treeSet(child, segs[1:], val)
		if err != nil {
			return nil, err
		}
		c.put(s, nc)
		return c, nil
	case *treeArr:
		if s == "-1" {
			if last {
				c.push(val)
				return c, nil
			}
			nc, err := treeSet(newTreeObj(), segs[1:], val)
			if err != nil {
				return nil, err
			}
			c.push(nc)
			return c, nil
		}
		i, err := strconv.Atoi(s)
		if err != nil || i < 0 {
			return nil, &pathError{"cannot set array element for non-numeric key '" + s + "'"}
		}
		for len(c.vals) <= i {
			c.push(nil)
		}
		if last {
			c.set(i, val)
			return c, nil
		}
		child := c.vals[i]
		if !isTreeContainer(child) {
			child = newTreeObj()
		}
		nc, err := treeSet(child, segs[1:], val)
		if err != nil {
			return nil, err
		}
		c.set(i, nc)
		return c, nil
	default:
		return treeSet(newTreeObj(), segs, val)
	}
}

func isTreeContainer(n any) bool {
	switch n.(type) {
	case *treeObj, *treeArr:
		return true
	}
	return false
}

// cutSeg splits one unescaped segment off path. The returned strings share
// path's backing array, so a lookup does not allocate.
func cutSeg(path string) (seg, rest string, last bool) {
	i := strings.IndexByte(path, '.')
	if i < 0 {
		return path, "", true
	}
	return path[:i], path[i+1:], false
}

func treeLookupPath(n any, path string) (any, bool) {
	if strings.IndexByte(path, '\\') >= 0 {
		return treeLookup(n, splitTreePath(path))
	}
	for {
		seg, rest, last := cutSeg(path)
		switch c := n.(type) {
		case *treeObj:
			v, ok := c.get(seg)
			if !ok {
				return nil, false
			}
			n = v
		case *treeArr:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(c.vals) {
				return nil, false
			}
			n = c.vals[i]
		default:
			return nil, false
		}
		if last {
			return n, true
		}
		path = rest
	}
}

func treeSetPath(n any, path string, val any) (any, error) {
	if strings.IndexByte(path, '\\') >= 0 {
		return treeSet(n, splitTreePath(path), val)
	}
	return treeSetPlain(n, path, val)
}

func treeSetPlain(n any, path string, val any) (any, error) {
	seg, rest, last := cutSeg(path)
	switch c := n.(type) {
	case *treeObj:
		if last {
			c.put(seg, val)
			return c, nil
		}
		child, ok := c.get(seg)
		if !ok || !isTreeContainer(child) {
			child = newTreeObj()
		}
		nc, err := treeSetPlain(child, rest, val)
		if err != nil {
			return nil, err
		}
		c.put(seg, nc)
		return c, nil
	case *treeArr:
		if seg == "-1" {
			if last {
				c.push(val)
				return c, nil
			}
			nc, err := treeSetPlain(newTreeObj(), rest, val)
			if err != nil {
				return nil, err
			}
			c.push(nc)
			return c, nil
		}
		i, err := strconv.Atoi(seg)
		if err != nil || i < 0 {
			return nil, &pathError{"cannot set array element for non-numeric key '" + seg + "'"}
		}
		for len(c.vals) <= i {
			c.push(nil)
		}
		if last {
			c.set(i, val)
			return c, nil
		}
		child := c.vals[i]
		if !isTreeContainer(child) {
			child = newTreeObj()
		}
		nc, err := treeSetPlain(child, rest, val)
		if err != nil {
			return nil, err
		}
		c.set(i, nc)
		return c, nil
	default:
		return treeSetPlain(newTreeObj(), path, val)
	}
}

func treeDelPath(n any, path string) any {
	if strings.IndexByte(path, '\\') >= 0 {
		return treeDel(n, splitTreePath(path))
	}
	return treeDelPlain(n, path)
}

func treeDelPlain(n any, path string) any {
	seg, rest, last := cutSeg(path)
	switch c := n.(type) {
	case *treeObj:
		if last {
			c.del(seg)
			return c
		}
		if child, ok := c.get(seg); ok {
			c.put(seg, treeDelPlain(child, rest))
		}
		return c
	case *treeArr:
		i, err := strconv.Atoi(seg)
		if err != nil || i < 0 || i >= len(c.vals) {
			return c
		}
		if last {
			c.del(i)
			return c
		}
		c.set(i, treeDelPlain(c.vals[i], rest))
		return c
	}
	return n
}

func treeDel(n any, segs []string) any {
	s := segs[0]
	last := len(segs) == 1
	switch c := n.(type) {
	case *treeObj:
		if last {
			c.del(s)
			return c
		}
		if child, ok := c.get(s); ok {
			c.put(s, treeDel(child, segs[1:]))
		}
		return c
	case *treeArr:
		i, err := strconv.Atoi(s)
		if err != nil || i < 0 || i >= len(c.vals) {
			return c
		}
		if last {
			// sjson shifts the remaining elements down
			c.del(i)
			return c
		}
		c.set(i, treeDel(c.vals[i], segs[1:]))
		return c
	}
	return n
}
