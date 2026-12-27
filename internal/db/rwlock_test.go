package db

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func makeBiased(l *biasedLock) {
	for range biasAfter {
		l.RUnlock(l.RLock())
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

func TestBiasedLockModes(t *testing.T) {
	l := newBiasedLock()
	writes := 0
	write := func() {
		l.Lock()
		writes++
		l.Unlock()
	}
	for range biasAfter - 1 {
		l.RUnlock(l.RLock())
	}
	if l.biased.Load() {
		t.Fatal("biased too early")
	}
	write()
	l.RUnlock(l.RLock())
	if l.biased.Load() {
		t.Fatal("a write did not reset the count")
	}
	makeBiased(l)
	s := l.RLock()
	if s == nil {
		t.Fatal("not on the fast path after many reads")
	}
	l.RUnlock(s)
	write()
	if s := l.RLock(); s != nil {
		t.Fatal("still on the fast path after a write")
	}
	l.RUnlock(nil)
}

// A writer waits for a reader on the fast path, and a reader that comes
// while it waits or writes does not get in.
func TestBiasedLockWriterWaits(t *testing.T) {
	l := newBiasedLock()
	makeBiased(l)
	s := l.RLock()
	if s == nil {
		t.Fatal("not on the fast path")
	}
	var locked, read atomic.Bool
	release := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		l.Lock()
		locked.Store(true)
		<-release
		l.Unlock()
	})
	waitFor(t, "the writer stops the fast path", func() bool { return !l.biased.Load() })
	wg.Go(func() {
		l.RUnlock(l.RLock())
		read.Store(true)
	})
	time.Sleep(20 * time.Millisecond)
	if locked.Load() || read.Load() {
		t.Fatalf("with a reader inside: writer in %v, second reader in %v", locked.Load(), read.Load())
	}
	l.RUnlock(s)
	waitFor(t, "the writer gets the lock", locked.Load)
	time.Sleep(10 * time.Millisecond)
	if read.Load() {
		t.Fatal("a reader got in during a write")
	}
	close(release)
	wg.Wait()
}

// A writer that still waits for a reader on the mutex already stops the fast
// path. Without that, readers keep running past it, and with every processor
// busy a write took over 100 ms.
func TestBiasedLockWaitingWriterStopsFastPath(t *testing.T) {
	l := newBiasedLock()
	slow := l.RLock()
	makeBiased(l)
	fast := l.RLock()
	if slow != nil || fast == nil {
		t.Fatal("want one reader on the mutex and one on the fast path")
	}
	var locked atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		l.Lock()
		locked.Store(true)
		l.Unlock()
	})
	waitFor(t, "the waiting writer stops the fast path", func() bool { return !l.biased.Load() })
	// It got the mutex, but not yet the reader that was let in before.
	l.RUnlock(slow)
	time.Sleep(20 * time.Millisecond)
	if locked.Load() {
		t.Fatal("the writer did not wait for the reader on the fast path")
	}
	l.RUnlock(fast)
	wg.Wait()
}

// TestBiasedLockExcludes keeps switching between the two modes. The fields
// are plain, so the race detector checks the ordering as well.
func TestBiasedLockExcludes(t *testing.T) {
	l := newBiasedLock()
	var a, b int
	var fast atomic.Int64
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				for range 50 {
					s := l.RLock()
					if a != b {
						t.Errorf("read during a write: %d, %d", a, b)
					}
					if s != nil {
						fast.Add(1)
					}
					l.RUnlock(s)
				}
				runtime.Gosched()
			}
		})
	}
	const writes = 500
	var writers sync.WaitGroup
	for range 2 {
		writers.Go(func() {
			for range writes {
				l.Lock()
				a++
				b++
				l.Unlock()
				makeBiased(l)
			}
		})
	}
	writers.Wait()
	close(stop)
	wg.Wait()
	if a != 2*writes || b != a {
		t.Fatalf("lost writes: %d, %d", a, b)
	}
	if fast.Load() == 0 {
		t.Fatal("the fast path was never taken")
	}
}

// BenchmarkMixedParallel reads and writes single keys from every processor,
// with one write in so many operations.
func BenchmarkMixedParallel(b *testing.B) {
	for _, every := range []int{100000, 10000, 1000, 100, 10, 1} {
		b.Run(fmt.Sprintf("write_1_in_%d", every), func(b *testing.B) {
			resetConfig()
			defer resetConfig()
			setonly("bench", "mark")
			var seed atomic.Int64
			b.RunParallel(func(pb *testing.PB) {
				i := int(seed.Add(1)) * every / 12
				for pb.Next() {
					if i++; i%every == 0 {
						setonly("bench", "mark")
					} else {
						Get("bench")
					}
				}
			})
		})
	}
}
