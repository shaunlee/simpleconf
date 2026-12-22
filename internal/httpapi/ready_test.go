package httpapi

import (
	"net"
	"net/http"
	"testing"

	"github.com/shaunlee/simpleconf/internal/auth"
	"github.com/shaunlee/simpleconf/internal/cluster"
	"github.com/shaunlee/simpleconf/internal/db"
)

// neverReady makes this a node of a cluster that has no leader.
func neverReady(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	m, err := cluster.Start(cluster.Config{Enabled: true, NodeID: "n1", RaftAddr: addr, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	cluster.SetDefault(m)
	t.Cleanup(func() {
		cluster.SetDefault(&cluster.Manager{})
		m.Shutdown()
	})
}

func TestNotReady(t *testing.T) {
	db.Init(t.TempDir())
	defer db.Close()
	app := New(nil)
	if status, _, body := call(t, app, http.MethodGet, "/ready", ""); status != http.StatusOK || body != `{"ready":true}` {
		t.Fatalf("without Raft: GET /ready = %d %s", status, body)
	}

	neverReady(t)
	const want = `{"error":"not ready: this node has not caught up with the cluster yet"}`
	for _, path := range []string{"/ready", "/db", "/db/a", "/watch", "/watch/a"} {
		if status, _, body := call(t, app, http.MethodGet, path, ""); status != http.StatusServiceUnavailable || body != want {
			t.Errorf("GET %s = %d %s", path, status, body)
		}
	}
	if status, _, _ := call(t, app, http.MethodGet, "/", ""); status != http.StatusOK {
		t.Errorf("GET / = %d; the process is up", status)
	}

	a, err := auth.New("root", nil)
	if err != nil {
		t.Fatal(err)
	}
	app = New(a)
	if status, _, _ := call(t, app, http.MethodGet, "/ready", ""); status != http.StatusServiceUnavailable {
		t.Errorf("GET /ready without a token = %d, want 503", status)
	}
	if status, _, _ := call(t, app, http.MethodGet, "/db", ""); status != http.StatusUnauthorized {
		t.Errorf("GET /db without a token = %d, want 401", status)
	}
}
