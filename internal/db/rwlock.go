package db

import (
	"runtime"
	"sync"
	"sync/atomic"
)

// biasAfter is how many reads in a row, with no write between them, make a
// biasedLock turn to its fast path. A write that finds the fast path on has
// to look at every slot, so it should have paid off for some reads first.
const biasAfter = 256

// biasedLock is a sync.RWMutex for data that is mostly read. Every RLock of
// an RWMutex changes the same counter, so readers on different cores wait for
// that one cache line even though they do not exclude each other. While there
// are only reads, readers here mark themselves in slots that are far apart in
// memory instead, and do not touch the mutex. A write turns that off, and
// waits for the slots to empty; with writes coming often it stays off, and
// the lock is a plain RWMutex. This is the scheme of Dice and Kogan, "BRAVO:
// Biased Locking for Reader-Writer Locks" (2019).
type biasedLock struct {
	mu sync.RWMutex
	_  [128]byte // keep the lines below apart from one another

	// reads counts those that took mu since the last write.
	reads atomic.Int32
	_     [128]byte

	// biased lets readers use the slots. It is only set with mu held for
	// reading, so it never turns on during a write.
	biased atomic.Bool
	// used says that readers may be in the slots, which outlasts biased. It
	// is set before biased is, and cleared by a writer that found them empty.
	used  atomic.Bool
	slots []readerSlot
	next  atomic.Uint32
	// left wakes the writer that holds mu when a reader leaves its slot. It
	// may hold a signal nobody needed; the writer just looks once more.
	left chan struct{}
	// pool hands a goroutine the slot last used on the same processor.
	pool sync.Pool
}

// readerSlot counts readers on the fast path. The padding covers the 128-byte
// lines of Apple's cores and the pairs of lines x86 fetches together.
type readerSlot struct {
	n atomic.Int32
	_ [124]byte
}

func newBiasedLock() *biasedLock {
	l := &biasedLock{
		slots: make([]readerSlot, runtime.GOMAXPROCS(0)),
		left:  make(chan struct{}, 1),
	}
	l.pool.New = func() any {
		return &l.slots[l.next.Add(1)%uint32(len(l.slots))]
	}
	return l
}

// RLock locks for reading. The result has to be passed to RUnlock.
func (l *biasedLock) RLock() *readerSlot {
	if l.biased.Load() {
		s := l.pool.Get().(*readerSlot)
		s.n.Add(1)
		// A writer clears biased before it looks at the slots. If biased is
		// still set here, the writer will see this reader and wait for it.
		if l.biased.Load() {
			return s
		}
		l.leave(s)
	}
	l.mu.RLock()
	// Exactly one reader does this, so that it is not turned on again and
	// again under a writer that waits for mu.
	if l.reads.Add(1) == biasAfter {
		l.used.Store(true)
		l.biased.Store(true)
	}
	return nil
}

func (l *biasedLock) RUnlock(s *readerSlot) {
	if s == nil {
		l.mu.RUnlock()
		return
	}
	l.leave(s)
}

// leave takes a reader out of its slot, and wakes the writer that may be
// waiting for it. Such a writer cleared biased before it saw the slot in use,
// so a reader it waits for always finds biased cleared here.
func (l *biasedLock) leave(s *readerSlot) {
	s.n.Add(-1)
	if !l.biased.Load() {
		select {
		case l.left <- struct{}{}:
		default: // it is already due to look again
		}
	}
	l.pool.Put(s)
}

func (l *biasedLock) Lock() {
	// Before waiting for mu, so that new readers queue up behind this write.
	// Otherwise they would keep running past it, and on a busy machine keep
	// the readers that hold mu from getting a processor to finish on.
	if l.biased.Load() {
		l.biased.Store(false)
	}
	l.mu.Lock()
	if l.reads.Load() != 0 {
		l.reads.Store(0)
	}
	if !l.used.Load() {
		return
	}
	l.biased.Store(false) // a reader may have set it since
	for i := range l.slots {
		// Sleep rather than poll: with every processor busy reading, a
		// goroutine that yields goes to the back of the queue each time.
		for l.slots[i].n.Load() != 0 {
			<-l.left
		}
	}
	l.used.Store(false)
}

func (l *biasedLock) Unlock() { l.mu.Unlock() }
