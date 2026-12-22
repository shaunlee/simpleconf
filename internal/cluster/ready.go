package cluster

import (
	"errors"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
)

// ErrNotReady is returned for a read made before this node has loaded its
// data. Without it a key that is stored looks as if it had been deleted.
var ErrNotReady = errors.New("not ready: this node has not caught up with the cluster yet")

// readyPoll is how often a starting node checks whether it has caught up.
const readyPoll = 5 * time.Millisecond

// CheckReady returns ErrNotReady until the document holds every write that
// was committed when this node, having started, first heard from a leader or
// became one. After a restart Raft restores the last snapshot at once, but
// applies the log only when a leader says how much of it is committed.
//
// Once ready, a node stays ready: one that is cut off later keeps answering
// from what it has. Without Raft the document is loaded before the ports open.
func CheckReady() error {
	if m := getDefault(); m.enabled && !m.ready.Load() {
		return ErrNotReady
	}
	return nil
}

// awaitReady sets m.ready once this node has caught up.
func (m *Manager) awaitReady(r *raft.Raft, f *fsm, t *observedTransport) {
	tick := time.NewTicker(readyPoll)
	defer tick.Stop()
	for {
		select {
		case <-m.stop:
			return
		case <-tick.C:
		}
		if r.State() == raft.Leader {
			// Done once everything before it is in the document.
			if r.Barrier(applyTimeout).Error() == nil {
				m.ready.Store(true)
				return
			}
			continue
		}
		if target := t.committed.Load(); target > 0 && hasApplied(r, m.store, f, target) {
			m.ready.Store(true)
			return
		}
	}
}

// hasApplied reports whether the document holds every write up to index.
func hasApplied(r *raft.Raft, store raft.LogStore, f *fsm, index uint64) bool {
	// Applied, to Raft, means handed to the fsm, which may be behind. It
	// does tell that the log up to index is the leader's.
	if r.AppliedIndex() < index {
		return false
	}
	// Set only after a snapshot is restored, or taken from the document.
	snapshot, _ := strconv.ParseUint(r.Stats()["last_snapshot_index"], 10, 64)
	done := max(f.applied.Load(), snapshot)
	// The fsm does not see the entries Raft adds for itself, so look for the
	// last one it does.
	for ; index > done; index-- {
		var l raft.Log
		if err := store.GetLog(index, &l); err != nil {
			return false // replaced by a snapshot just now; look again
		}
		if l.Type == raft.LogCommand {
			return false
		}
	}
	return true
}

// observedTransport notes, from the entries a leader sends, up to where the
// log is committed. Raft itself only tells how much of what this node has is
// committed, which does not show that it is behind.
type observedTransport struct {
	*raft.NetworkTransport
	rpcs chan raft.RPC

	// committed is the leader's commit index when first known, or 0.
	committed atomic.Uint64
	// first is the lowest index seen to be of term.
	term, first uint64
}

// observe wraps t. term is the last one this node knows of, so that a leader
// deposed before then is not believed.
func observe(t *raft.NetworkTransport, term uint64, stop <-chan struct{}) *observedTransport {
	o := &observedTransport{NetworkTransport: t, rpcs: make(chan raft.RPC), term: term}
	go func() {
		for {
			select {
			case <-stop:
				return
			case rpc := <-t.Consumer():
				if req, ok := rpc.Command.(*raft.AppendEntriesRequest); ok && o.committed.Load() == 0 {
					o.note(req)
				}
				select {
				case o.rpcs <- rpc:
				case <-stop:
					return
				}
			}
		}
	}()
	return o
}

func (o *observedTransport) Consumer() <-chan raft.RPC { return o.rpcs }

// note records the leader's commit index once it can be trusted. A new leader
// does not know how much was committed before it, and learns it by committing
// an entry of its own term.
func (o *observedTransport) note(req *raft.AppendEntriesRequest) {
	if req.Term < o.term {
		return
	}
	if req.Term > o.term {
		o.term, o.first = req.Term, 0
	}
	see := func(index, term uint64) {
		if term == req.Term && (o.first == 0 || index < o.first) {
			o.first = index
		}
	}
	see(req.PrevLogEntry, req.PrevLogTerm)
	for _, l := range req.Entries {
		see(l.Index, l.Term)
	}
	if o.first > 0 && req.LeaderCommitIndex >= o.first {
		o.committed.Store(req.LeaderCommitIndex)
	}
}
