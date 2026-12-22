package tcpapi

import (
	"net"
	"testing"

	"github.com/shaunlee/simpleconf/internal/cluster"
)

func TestNotReady(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	raftAddr := l.Addr().String()
	l.Close()
	// A node of a cluster that has no leader.
	m, err := cluster.Start(cluster.Config{Enabled: true, NodeID: "n1", RaftAddr: raftAddr, Dir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown()
	cluster.SetDefault(m)
	defer cluster.SetDefault(&cluster.Manager{})

	const refused = "-ERR not ready: this node has not caught up with the cluster yet\n"
	// A refused watch leaves the connection usable.
	if got, want := talk(t, listen(t, New()), "=a\n~a\nPING\n"), refused+refused+"+PONG\n"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
