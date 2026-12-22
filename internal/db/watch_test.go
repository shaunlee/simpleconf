package db

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func watchDB(t *testing.T) {
	t.Helper()
	Init(t.TempDir())
	t.Cleanup(func() { Close() })
	if err := Replace(`{"app":{"name":"x","list":[1,2,3]},"a.b":1}`); err != nil {
		t.Fatal(err)
	}
}

func watchKey(t *testing.T, key string) *Watcher {
	t.Helper()
	w, err := Watch(key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Close)
	return w
}

// next returns the next changed value, or "none" if there is none.
func next(w *Watcher) string {
	for {
		select {
		case <-w.C:
			if v, changed := w.Value(); changed {
				return v
			}
		default:
			return "none"
		}
	}
}

func TestWatch(t *testing.T) {
	watchDB(t)
	name, app, all := watchKey(t, "app.name"), watchKey(t, "app"), watchKey(t, "")
	last, esc := watchKey(t, "app.list.2"), watchKey(t, `a\.b`)
	watches := []*Watcher{name, app, all, last, esc}

	step := func(what string, want ...string) {
		t.Helper()
		for i, w := range watches {
			if got := next(w); got != want[i] {
				t.Errorf("%s: watch %q got %s want %s", what, w.key, got, want[i])
			}
		}
	}
	step("start", `"x"`, `{"name":"x","list":[1,2,3]}`, `{"app":{"name":"x","list":[1,2,3]},"a.b":1}`, "3", "1")
	step("no write", "none", "none", "none", "none", "none")

	if err := Set("app.name", "x"); err != nil {
		t.Fatal(err)
	}
	step("same value", "none", "none", "none", "none", "none")

	if err := SetRaw("other", []byte("1")); err != nil {
		t.Fatal(err)
	}
	step("unrelated key", "none", "none", `{"app":{"name":"x","list":[1,2,3]},"a.b":1,"other":1}`, "none", "none")

	if err := Del("app.list.0"); err != nil {
		t.Fatal(err)
	}
	step("element before it deleted", "none", `{"name":"x","list":[2,3]}`, `{"app":{"name":"x","list":[2,3]},"a.b":1,"other":1}`, "", "none")

	if err := Clone("other", `a\.b`); err != nil {
		t.Fatal(err)
	}
	if err := Clone("app.list", "app.name"); err != nil {
		t.Fatal(err)
	}
	step("clone", "[2,3]", `{"name":[2,3],"list":[2,3]}`, `{"app":{"name":[2,3],"list":[2,3]},"a.b":1,"other":1}`, "none", "none")

	if err := Set("app", 1); err != nil {
		t.Fatal(err)
	}
	step("parent replaced", "", "1", `{"app":1,"a.b":1,"other":1}`, "none", "none")

	if err := Replace(`{"app":{"name":"y"}}`); err != nil {
		t.Fatal(err)
	}
	step("document replaced", `"y"`, `{"name":"y"}`, `{"app":{"name":"y"}}`, "none", "")

	// Several writes before the watcher looks are one change.
	for i := range 5 {
		if err := Set("app.name", i); err != nil {
			t.Fatal(err)
		}
	}
	if got := next(name); got != "4" {
		t.Errorf("after five writes got %s", got)
	}
}

func TestWatchCloseAndQuery(t *testing.T) {
	watchDB(t)
	before := watching.Load()
	for _, k := range []string{"", "app"} {
		w := watchKey(t, k)
		w.Close()
		w.Close()
	}
	if n := watching.Load(); n != before {
		t.Fatalf("%d watchers left", n-before)
	}
	if len(watchers) != 0 || len(watchRoot) != 0 {
		t.Fatal("closed watchers are still registered")
	}
	for _, k := range []string{"a.#", "*", "a?"} {
		if _, err := Watch(k); err != ErrWatchQuery {
			t.Errorf("Watch(%q) = %v", k, err)
		}
	}
}

// Whatever the interleaving, a watcher ends on the last value written, even
// one that registers during the writes.
func TestWatchNeverMissesLastValue(t *testing.T) {
	watchDB(t)
	const rounds, watchersPerRound = 200, 4
	for r := range rounds {
		final := fmt.Sprintf("%d", r*10+9)
		key := fmt.Sprintf("k%d", r)
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range 10 {
				_ = Set(key, r*10+i)
			}
		})
		for range watchersPerRound {
			wg.Go(func() {
				w, err := Watch(key)
				if err != nil {
					t.Error(err)
					return
				}
				defer w.Close()
				timeout := time.After(5 * time.Second)
				for {
					select {
					case <-w.C:
						if v, _ := w.Value(); v == final {
							return
						}
					case <-timeout:
						t.Errorf("round %d: stuck at %s, want %s", r, w.last, final)
						return
					}
				}
			})
		}
		wg.Wait()
	}
}

func BenchmarkSetWatched(b *testing.B) {
	Init(b.TempDir())
	defer Close()
	for i := range 100 {
		w, _ := Watch(fmt.Sprintf("other%d", i))
		defer w.Close()
	}
	for i := 0; b.Loop(); i++ {
		_ = Set("k", i)
	}
}
