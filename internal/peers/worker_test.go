package peers

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shaunlee/simpleconf/internal/cluster"
	"github.com/shaunlee/simpleconf/internal/db"
	"github.com/shaunlee/simpleconf/internal/wire"
)

func eventually(t *testing.T, within time.Duration, fn func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fn()
}

// recorder is a peer that logs each op it is sent instead of applying it.
// fail, given the op's key and how many times it has been sent, picks the
// error to answer with.
type recorder struct {
	mu   sync.Mutex
	reqs []string
	fail func(key string, n int) error
}

// startRecorder serves r on the peers port and returns its address.
func startRecorder(t *testing.T, r *recorder) string {
	t.Helper()
	swapApplyOp(t, func(o op) error {
		s := string(o.kind)
		for _, part := range []string{o.key, o.to, string(o.raw)} {
			if part != "" {
				s += " " + part
			}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		r.reqs = append(r.reqs, s)
		n := 0
		for _, q := range r.reqs {
			if q == s {
				n++
			}
		}
		if r.fail != nil {
			return r.fail(o.key, n)
		}
		return nil
	})
	return startPeer(t)
}

func (r *recorder) requests() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.reqs...)
}

func (r *recorder) count(req string) int {
	n := 0
	for _, s := range r.requests() {
		if s == req {
			n++
		}
	}
	return n
}

// documentPeer answers hello and then every request with doc.
func documentPeer(t *testing.T, doc string, asked *atomic.Bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			asked.Store(true)
			w := bufio.NewWriter(c)
			_, _ = w.WriteString(hello)
			_ = wire.WriteFrame(w, []byte(doc))
			_ = w.Flush()
			_, _ = io.CopyN(io.Discard, c, int64(len(hello)+1))
			_ = c.Close()
		}
	}()
	return ln.Addr().String()
}

func TestRestore(t *testing.T) {
	resetSyncState(t)
	useDB(t)

	Restore(nil)

	var badAsked, goodAsked atomic.Bool
	bad := documentPeer(t, "not json", &badAsked)
	good := documentPeer(t, `{"k":"v"}`, &goodAsked)

	Restore([]string{"http://127.0.0.1:1", bad, good})
	if got := db.Get("k"); got != `"v"` {
		t.Fatalf("restored k = %q", got)
	}
	if !badAsked.Load() {
		t.Fatal("the peers should be tried in order")
	}
}

// A node that has data keeps it: the peer it would copy from may be a new,
// empty node, or lack writes still queued here.
func TestRestoreKeepsExistingData(t *testing.T) {
	resetSyncState(t)
	useDB(t)
	if err := db.SetRaw("mine", []byte("1")); err != nil {
		t.Fatal(err)
	}
	var asked atomic.Bool
	Restore([]string{documentPeer(t, `{}`, &asked)})
	if got := db.Get(""); got != `{"mine":1}` {
		t.Fatalf("document = %s, want it kept", got)
	}
	if asked.Load() {
		t.Fatal("a node with data should not fetch the peer's document")
	}
}

func TestSyncWrites(t *testing.T) {
	resetSyncState(t)
	rec := &recorder{}
	Configure([]string{startRecorder(t, rec)})

	SyncUpdate("flag", true)
	SyncWrite(cluster.Write{Op: "set", Key: "n", Raw: []byte(`{"big":9007199254740993}`)})
	SyncWrite(cluster.Write{Op: "del", Key: "old"})
	SyncWrite(cluster.Write{Op: "clone", FromKey: "a", ToKey: "b"})
	SyncWrite(cluster.Write{Op: "vacuum"}) // not replicated
	SyncVacuum()

	want := []string{"s flag true", `s n {"big":9007199254740993}`, "d old", "c a b", "v"}
	if !eventually(t, 2*time.Second, func() bool { return len(rec.requests()) >= len(want) }) {
		t.Fatalf("peer got %q want %q", rec.requests(), want)
	}
	if got := rec.requests(); !reflect.DeepEqual(got, want) {
		t.Fatalf("peer got %q want %q", got, want)
	}
}

// fastRetry shrinks the backoff so retry tests run in milliseconds.
func fastRetry(t *testing.T) {
	t.Helper()
	base, limit := retryBase.Load(), retryCap.Load()
	retryBase.Store(int64(time.Millisecond))
	retryCap.Store(int64(5 * time.Millisecond))
	t.Cleanup(func() {
		retryBase.Store(base)
		retryCap.Store(limit)
	})
}

func TestSyncKeepsRetryingRefusingPeer(t *testing.T) {
	resetSyncState(t)
	fastRetry(t)
	// Refuse well past warnAfter, then recover.
	rec := &recorder{fail: func(key string, n int) error {
		if key == "flaky" && n <= 3*warnAfter {
			return db.ErrWritesRefused
		}
		return nil
	}}
	Configure([]string{startRecorder(t, rec)})

	SyncDelete("flaky")
	SyncVacuum()

	if !eventually(t, 5*time.Second, func() bool { return rec.count("v") == 1 }) {
		t.Fatalf("queue did not drain: peer got %d requests", len(rec.requests()))
	}
	if got, want := rec.count("d flaky"), 3*warnAfter+1; got != want {
		t.Fatalf("attempts at the failing op = %d want %d", got, want)
	}
}

func TestSyncDropsRejectedOp(t *testing.T) {
	resetSyncState(t)
	fastRetry(t)
	rec := &recorder{fail: func(key string, n int) error {
		if key == "bad" {
			return errors.New("invalid path")
		}
		return nil
	}}
	Configure([]string{startRecorder(t, rec)})

	SyncDelete("bad")
	SyncVacuum()

	if !eventually(t, 2*time.Second, func() bool { return rec.count("v") == 1 }) {
		t.Fatalf("queue blocked behind a rejected op: %q", rec.requests())
	}
	if got := rec.count("d bad"); got != 1 {
		t.Fatalf("a rejected op was sent %d times, want once", got)
	}
}

func TestSyncUpdateUnencodable(t *testing.T) {
	resetSyncState(t)
	addr := "http://127.0.0.1:1"
	Configure([]string{addr})

	SyncUpdate("k", make(chan int))
	if _, pending := workerFor(addr).peek(); pending {
		t.Fatal("an unencodable value should not be queued")
	}
}

func newTestWorker(t *testing.T, addr string) *workerState {
	t.Helper()
	return &workerState{addr: addr, ch: make(chan struct{}, 1), walPath: walPathForAddr(addr)}
}

func TestDispatchUnwritableWAL(t *testing.T) {
	resetSyncState(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	SetWALDir(filepath.Join(file, "wal"))

	addr := "http://127.0.0.1:1"
	Configure([]string{addr})
	SyncDelete("k") // logs the WAL error rather than panicking
	if _, err := os.Stat(walPathForAddr(addr)); err == nil {
		t.Fatal("WAL file should not exist under a regular file")
	}
}

func walLine(t *testing.T, op syncOp) string {
	t.Helper()
	b, err := json.Marshal(op)
	if err != nil {
		t.Fatal(err)
	}
	return "E " + string(b) + "\n"
}

func TestLoadWALReplay(t *testing.T) {
	resetSyncState(t)
	op1 := syncOp{Method: http.MethodPut, Path: "/db/1", Body: []byte("1"), ContentType: "application/json"}
	op2 := syncOp{Method: http.MethodDelete, Path: "/db/2"}
	op3 := syncOp{Method: http.MethodPost, Path: "/vacuum"}
	wal := "A\n" + walLine(t, op1) + "\nA\n" + walLine(t, op2) + walLine(t, op3) + "A\n"

	w := newTestWorker(t, "http://replay")
	if err := os.WriteFile(w.walPath, []byte(wal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.loadWAL(); err != nil {
		t.Fatal(err)
	}
	if len(w.pending) != 1 || w.pending[0].Path != op3.Path {
		t.Fatalf("pending = %+v, want only %s", w.pending, op3.Path)
	}
	if w.writes != 6 {
		t.Fatalf("writes = %d want 6", w.writes)
	}

	// Past the checkpoint threshold, loading rewrites the WAL to the pending ops.
	atomic.StoreInt64(&walCheckpointEvery, 3)
	w = newTestWorker(t, "http://replay")
	if err := w.loadWAL(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(w.walPath)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(b), walLine(t, op3); got != want {
		t.Fatalf("checkpointed WAL = %q want %q", got, want)
	}
}

func TestLoadWALErrors(t *testing.T) {
	cases := map[string]string{
		"unknown record": "X\n",
		"corrupt op":     "E {\n",
	}
	for name, wal := range cases {
		resetSyncState(t)
		w := newTestWorker(t, "http://bad")
		if err := os.WriteFile(w.walPath, []byte(wal), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := w.loadWAL(); err == nil {
			t.Fatalf("%s: loadWAL should fail", name)
		}
	}

	resetSyncState(t)
	w := newTestWorker(t, "http://dir")
	if err := os.Mkdir(w.walPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := w.loadWAL(); err == nil {
		t.Fatal("a directory in place of the WAL should fail")
	}
}

func TestBackoff(t *testing.T) {
	cases := map[int]time.Duration{
		-1: 100 * time.Millisecond,
		0:  100 * time.Millisecond,
		1:  200 * time.Millisecond,
		3:  800 * time.Millisecond,
		4:  1500 * time.Millisecond,
		10: 1500 * time.Millisecond,
	}
	for attempt, want := range cases {
		if got := backoff(attempt); got != want {
			t.Fatalf("backoff(%d) = %v want %v", attempt, got, want)
		}
	}
}

func TestSetWALDirIgnoresEmpty(t *testing.T) {
	resetSyncState(t)
	dir := currentWALDir()
	SetWALDir("")
	if got := currentWALDir(); got != dir {
		t.Fatalf("WAL dir = %q want %q", got, dir)
	}
}
