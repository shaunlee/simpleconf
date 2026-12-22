package peers

import (
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSyncUpdatePersistsWALWhenPeerUnavailable(t *testing.T) {
	resetSyncState(t)
	addr := "http://127.0.0.1:1"
	Configure([]string{addr})

	SyncUpdate("bench.offline", true)

	walPath := walPathForAddr(addr)
	if !waitFor(t, func() bool {
		b, err := os.ReadFile(walPath)
		return err == nil && len(strings.TrimSpace(string(b))) > 0
	}) {
		b, _ := os.ReadFile(walPath)
		t.Fatalf("expected wal file to contain pending ops, got: %q", string(b))
	}
}

func resetSyncState(t *testing.T) {
	t.Helper()
	SetWALDir(t.TempDir())
	atomic.StoreInt64(&walCheckpointEvery, 512)

	workersMu.Lock()
	workers = map[string]*workerState{}
	workersMu.Unlock()

	peersMu.Lock()
	peers = nil
	peersMu.Unlock()
}

func TestWALAppendAndCheckpoint(t *testing.T) {
	resetSyncState(t)
	atomic.StoreInt64(&walCheckpointEvery, 2)

	addr := "http://example-peer"
	w := &workerState{
		addr:    addr,
		ch:      make(chan struct{}, 1),
		walPath: walPathForAddr(addr),
	}
	if err := w.loadWAL(); err != nil {
		t.Fatalf("loadWAL failed: %v", err)
	}

	if _, err := w.enqueue(syncOp{Method: http.MethodPut, Path: "/db/a", Body: []byte("1")}); err != nil {
		t.Fatalf("enqueue #1 failed: %v", err)
	}
	if _, err := w.enqueue(syncOp{Method: http.MethodDelete, Path: "/db/b"}); err != nil {
		t.Fatalf("enqueue #2 failed: %v", err)
	}

	before, err := os.ReadFile(w.walPath)
	if err != nil {
		t.Fatalf("read wal before ack failed: %v", err)
	}
	s := string(before)
	if !strings.Contains(s, "E ") {
		t.Fatalf("wal should contain enqueue records before checkpoint, got %q", s)
	}

	if err := w.ack(); err != nil {
		t.Fatalf("ack failed: %v", err)
	}

	after, err := os.ReadFile(w.walPath)
	if err != nil {
		t.Fatalf("read wal after checkpoint failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(after)), "\n")
	if len(lines) != 1 {
		t.Fatalf("checkpoint should compact wal to one pending record, got %d lines: %q", len(lines), string(after))
	}
	if !strings.HasPrefix(lines[0], "E ") {
		t.Fatalf("checkpointed record should be enqueue record, got %q", lines[0])
	}
	if strings.Contains(string(after), "\nA\n") || strings.HasPrefix(strings.TrimSpace(string(after)), "A") {
		t.Fatalf("checkpointed wal should not contain ack markers, got %q", string(after))
	}
}

func waitFor(t *testing.T, fn func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fn()
}
