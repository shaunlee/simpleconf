package cluster

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shaunlee/simpleconf/internal/db"
)

// A restarted node must say it is not ready, rather than that a stored key
// has no value, until the log is in the document again.
func TestNotReadyUntilLogIsApplied(t *testing.T) {
	useDB(t)
	dir := t.TempDir()
	m := startSingle(t, dir)
	waitLeader(t, m)
	useDefault(t, m)
	const n = 300
	for i := range n {
		if err := ApplySet(fmt.Sprintf("k%d", i), i); err != nil {
			t.Fatal(err)
		}
	}
	m.Shutdown()

	db.Close()
	db.Init(t.TempDir()) // an empty document, as in a new process
	m = startSingle(t, dir)
	defer m.Shutdown()
	SetDefault(m)
	if err := CheckReady(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("right after the start: got %v, want ErrNotReady", err)
	}
	for deadline := time.Now().Add(10 * time.Second); CheckReady() != nil; {
		if time.Now().After(deadline) {
			t.Fatal("never became ready")
		}
	}
	if got, want := db.Get(fmt.Sprintf("k%d", n-1)), fmt.Sprint(n-1); got != want {
		t.Fatalf("ready, but the last write reads %q, want %q", got, want)
	}
}

func TestReadyWithoutRaft(t *testing.T) {
	useDefault(t, &Manager{})
	if err := CheckReady(); err != nil {
		t.Fatal(err)
	}
}

func TestNoteCommitted(t *testing.T) {
	type req = raft.AppendEntriesRequest
	log := func(index, term uint64) *raft.Log { return &raft.Log{Index: index, Term: term} }
	cases := map[string]struct {
		reqs []*req
		want uint64
	}{
		"new leader does not know what is committed": {
			[]*req{{Term: 3, PrevLogEntry: 9, PrevLogTerm: 2, Entries: []*raft.Log{log(10, 3)}, LeaderCommitIndex: 4}}, 0},
		"its own entry is committed": {
			[]*req{{Term: 3, PrevLogEntry: 9, PrevLogTerm: 2, Entries: []*raft.Log{log(10, 3)}, LeaderCommitIndex: 4},
				{Term: 3, PrevLogEntry: 10, PrevLogTerm: 3, LeaderCommitIndex: 10}}, 10},
		"this node is far behind a busy leader": {
			[]*req{{Term: 3, PrevLogEntry: 50, PrevLogTerm: 3, Entries: []*raft.Log{log(51, 3)}, LeaderCommitIndex: 900}}, 900},
		"entries of an earlier term say nothing yet": {
			[]*req{{Term: 3, PrevLogEntry: 5, PrevLogTerm: 1, Entries: []*raft.Log{log(6, 2)}, LeaderCommitIndex: 900}}, 0},
		"a later term starts over": {
			[]*req{{Term: 3, PrevLogEntry: 10, PrevLogTerm: 3, LeaderCommitIndex: 4},
				{Term: 4, PrevLogEntry: 12, PrevLogTerm: 3, LeaderCommitIndex: 11}}, 0},
		"an old leader is ignored": {
			[]*req{{Term: 4, PrevLogEntry: 12, PrevLogTerm: 3, LeaderCommitIndex: 11},
				{Term: 3, PrevLogEntry: 10, PrevLogTerm: 3, LeaderCommitIndex: 10}}, 0},
	}
	for name, c := range cases {
		o := &observedTransport{}
		for _, r := range c.reqs {
			o.note(r)
		}
		if got := o.committed.Load(); got != c.want {
			t.Errorf("%s: committed = %d, want %d", name, got, c.want)
		}
	}
}
