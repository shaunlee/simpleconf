package db

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"testing"
)

// A small key space, so that operations keep hitting the same containers.
// Paths through e\.f take the escaped code path.
var cachePaths = []string{
	"a", "a.b", "a.b.c", "a.b.d", "a.x", "a.y",
	"arr", "arr.0", "arr.1", "arr.1.k", "arr.4", "arr.0.k.z",
	`e\.f`, `e\.f.g`, `e\.f.g.h`, `e\.f.0`, `e\.f.1.k`,
	"o", "o.arr", "o.arr.0", "o.arr.2.v", "o.p.q",
}

var cacheValues = []string{
	`1`, `"s"`, `null`, `{}`, `[]`, `{"b":{"c":1,"d":2},"x":3,"y":4}`,
	`[1,{"k":{"z":1}},3]`, `{"g":{"h":1},"0":2}`, `{"arr":[1,2,3],"p":{"q":5}}`,
}

// numericKeyOnObject reports a write that would create a numeric key outside
// an array. sjson makes a new parent an array there and the tree makes it an
// object, so the two cannot be compared after it.
func numericKeyOnObject(ref *refDoc, path string) bool {
	segs := strings.Split(path, ".")
	for i, s := range segs {
		if s[0] >= '0' && s[0] <= '9' && !strings.HasPrefix(ref.get(strings.Join(segs[:i], ".")), "[") {
			return true
		}
	}
	return false
}

// TestCachedTextMatchesReference compares every path with the string
// representation after each random operation. Reading all of them each time
// also fills every cache, so a write that forgets to drop one is caught at
// the next step.
func TestCachedTextMatchesReference(t *testing.T) {
	for seed := range uint64(40) {
		rnd := rand.New(rand.NewPCG(seed, 1))
		pick := func(s []string) string { return s[rnd.IntN(len(s))] }
		resetConfig()
		ref := newRefDoc()
		var log []string
		for range 300 {
			var op string
			switch k := pick(cachePaths); rnd.IntN(10) {
			case 0, 1, 2, 3:
				if numericKeyOnObject(ref, k) {
					continue
				}
				v := pick(cacheValues)
				op = "set " + k + " " + v
				if e1, e2 := errText(ref.setRaw(k, []byte(v))), errText(setrawonly(k, []byte(v))); e1 != e2 {
					t.Fatalf("seed %d: %s: error %q, want %q", seed, op, e2, e1)
				}
			case 4:
				// -1 appends to an array only; on an object it is a key.
				if !strings.HasPrefix(ref.get("arr"), "[") {
					continue
				}
				op = "append arr"
				_ = ref.setRaw("arr.-1", []byte(`{"k":1}`))
				_ = setrawonly("arr.-1", []byte(`{"k":1}`))
			case 5, 6, 7:
				op = "del " + k
				ref.del(k)
				delonly(k)
			case 8:
				to := pick(cachePaths)
				if numericKeyOnObject(ref, to) {
					continue
				}
				op = "clone " + k + " " + to
				ref.clone(k, to)
				cloneonly(k, to)
			case 9:
				if rnd.IntN(10) > 0 {
					continue
				}
				op = "replace"
				raw := `{"a":{"b":{"c":1}},"arr":[1,2],"o":{"p":{}}}`
				ref.buf = []byte(raw)
				if err := Replace(raw); err != nil {
					t.Fatal(err)
				}
			}
			log = append(log, op)
			for _, p := range append([]string{""}, cachePaths...) {
				if got, want := Get(p), ref.get(p); got != want {
					t.Fatalf("seed %d: after %s: Get(%q)\n got %s\nwant %s\nops:\n%s",
						seed, op, p, got, want, strings.Join(log, "\n"))
				}
			}
		}
	}
	resetConfig()
}

// TestObjectDeleteOrder drives one object through many deletes and re-adds,
// past the point where empty slots are compacted.
func TestObjectDeleteOrder(t *testing.T) {
	rnd := rand.New(rand.NewPCG(7, 7))
	o := newTreeObj()
	var want []string
	for step := range 20000 {
		k := fmt.Sprintf("k%d", rnd.IntN(200))
		if step%4000 == 3999 {
			k = "" // a legal key, unlike an empty raws entry
		}
		at := -1
		for i, w := range want {
			if w == k {
				at = i
			}
		}
		// Phases that grow the object alternate with phases that shrink it.
		if grow := step/1000%2 == 0; rnd.IntN(10) < 8 == grow {
			o.put(k, treeLeaf("1"))
			if at < 0 {
				want = append(want, k)
			}
		} else {
			o.del(k)
			if at >= 0 {
				want = append(want[:at], want[at+1:]...)
			}
		}
		var sb strings.Builder
		for i, w := range want {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString(`"` + w + `":1`)
		}
		if got := string(appendTree(nil, o)); got != "{"+sb.String()+"}" {
			t.Fatalf("step %d: got %s\nwant {%s}", step, got, sb.String())
		}
		if o.size() != len(want) || len(o.keys) > 2*len(want) {
			t.Fatalf("step %d: size %d, %d slots, want %d keys", step, o.size(), len(o.keys), len(want))
		}
	}
}

func TestEmptyAfterDeletes(t *testing.T) {
	resetConfig()
	defer resetConfig()
	for _, k := range []string{"a", "b", "c"} {
		setonly(k, 1)
	}
	for _, k := range []string{"a", "c", "b"} {
		if Empty() {
			t.Fatalf("empty before %s is deleted", k)
		}
		delonly(k)
	}
	if !Empty() || Get("") != "{}" {
		t.Fatalf("not empty after deleting every key: %s", Get(""))
	}
}

// TestConcurrentSubtreeRead checks that a reader never sees a container older
// than a write that finished before the read began.
func TestConcurrentSubtreeRead(t *testing.T) {
	resetConfig()
	defer resetConfig()
	setonly("app.svc.n", 0)
	setonly("app.other", map[string]any{"x": 1})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					Get("app")
					Get("app.svc")
				}
			}
		})
	}
	for i := range 5000 {
		setonly("app.svc.n", i)
		if got, want := Get("app"), fmt.Sprintf(`{"svc":{"n":%d},"other":{"x":1}}`, i); got != want {
			t.Errorf("got %s, want %s", got, want)
			break
		}
	}
	close(stop)
	wg.Wait()
}
