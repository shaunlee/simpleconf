package db

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
)

// ErrWatchQuery is returned for a watch on gjson query syntax.
var ErrWatchQuery = errors.New("only a plain key path can be watched")

// A Watcher follows the value at one key path, whatever changes it: a client,
// the Raft log, another peer, or a restored snapshot. It reports states, not
// writes: several quick writes may show up as one change to the last value,
// but the last value always shows up.
type Watcher struct {
	// C receives when the value may have changed, and once at the start.
	C <-chan struct{}

	c    chan struct{}
	key  string
	seg  string // the key's first segment, which it is woken by
	sent bool
	last string
}

var (
	// watching counts watchers, so a write with none costs one atomic load.
	watching  atomic.Int64
	watchMu   sync.RWMutex
	watchers  = map[string]map[*Watcher]struct{}{} // by first segment
	watchRoot = map[*Watcher]struct{}{}            // of the whole document
)

// Watch follows key, or the whole document if key is empty. The caller must
// Close the Watcher.
func Watch(key string) (*Watcher, error) {
	if !isPlainPath(key) {
		return nil, ErrWatchQuery
	}
	key = strings.Clone(key) // it may point into a request buffer
	c := make(chan struct{}, 1)
	c <- struct{}{}
	w := &Watcher{C: c, c: c, key: key}
	watchMu.Lock()
	defer watchMu.Unlock()
	if key == "" {
		watchRoot[w] = struct{}{}
	} else {
		w.seg = firstSeg(key)
		if watchers[w.seg] == nil {
			watchers[w.seg] = map[*Watcher]struct{}{}
		}
		watchers[w.seg][w] = struct{}{}
	}
	watching.Add(1)
	return w, nil
}

// Value returns the current value, empty if there is none, and whether it
// differs from what the last call returned. The first call always reports a
// change. It must not be called from two goroutines at once.
func (w *Watcher) Value() (val string, changed bool) {
	val = Get(w.key)
	if w.sent && val == w.last {
		return val, false
	}
	w.sent, w.last = true, val
	return val, true
}

func (w *Watcher) Close() {
	watchMu.Lock()
	defer watchMu.Unlock()
	set := watchRoot
	if w.key != "" {
		set = watchers[w.seg]
	}
	if _, ok := set[w]; !ok {
		return
	}
	delete(set, w)
	if w.key != "" && len(set) == 0 {
		delete(watchers, w.seg)
	}
	watching.Add(-1)
}

func firstSeg(key string) string {
	if strings.IndexByte(key, '\\') >= 0 {
		return splitTreePath(key)[0]
	}
	seg, _, _ := cutSeg(key)
	return seg
}

// notifyWatchers wakes the watchers a write to key may concern: those of the
// document and those whose path starts with the same segment. That is coarser
// than it could be, but a woken watcher compares values anyway, and it stays
// right for array paths, where a delete moves every later element.
//
// It is called with configMu held, after the change. A watcher that registers
// too late to be seen here reads the value after configMu is released.
func notifyWatchers(key string) {
	if watching.Load() == 0 {
		return
	}
	watchMu.RLock()
	defer watchMu.RUnlock()
	wake(watchRoot)
	wake(watchers[firstSeg(key)])
}

func notifyAllWatchers() {
	if watching.Load() == 0 {
		return
	}
	watchMu.RLock()
	defer watchMu.RUnlock()
	wake(watchRoot)
	for _, set := range watchers {
		wake(set)
	}
}

func wake(set map[*Watcher]struct{}) {
	for w := range set {
		select {
		case w.c <- struct{}{}:
		default: // already due to look
		}
	}
}
