package cluster

import (
	"crypto/tls"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/raft"
	"github.com/shaunlee/simpleconf/internal/db"
	"github.com/shaunlee/simpleconf/internal/tlsconf"
	"github.com/shaunlee/simpleconf/internal/tlsconf/tlstest"
)

// startCluster starts n nodes that know each other only by Raft address:
// none has an HTTP address. The first bootstraps the cluster.
func startCluster(t testing.TB, n int) []*Manager {
	t.Helper()
	return startClusterTLS(t, n, nil, nil)
}

func startClusterTLS(t testing.TB, n int, server, client *tls.Config) []*Manager {
	t.Helper()
	ms, _ := startClusterConfigs(t, n, server, client)
	return ms
}

// startClusterConfigs also returns each node's config by its ID, to start it
// again with.
func startClusterConfigs(t testing.TB, n int, server, client *tls.Config) ([]*Manager, map[string]Config) {
	t.Helper()
	cfgs := map[string]Config{}
	addrs := make([]string, n)
	peers := make([]Peer, n)
	for i := range n {
		addrs[i] = freeAddr(t)
		peers[i] = Peer{ID: "n" + string(rune('1'+i)), RaftAddr: addrs[i]}
	}
	ms := make([]*Manager, n)
	for i := range n {
		cfg := Config{
			Enabled:   true,
			Forward:   true,
			NodeID:    peers[i].ID,
			RaftAddr:  addrs[i],
			Dir:       t.TempDir(),
			Bootstrap: i == 0,
			Peers:     peers,

			NodeTLSServer: server,
			NodeTLSClient: client,
		}
		cfgs[cfg.NodeID] = cfg
		m, err := Start(cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(m.Shutdown)
		ms[i] = m
	}
	return ms, cfgs
}

// leaderAndFollower waits until every node knows the leader.
func leaderAndFollower(t testing.TB, ms []*Manager) (leader, follower *Manager) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		leader, follower = nil, nil
		known := 0
		for _, m := range ms {
			if a, _ := m.raft.LeaderWithID(); len(a) > 0 {
				known++
			}
			if m.raft.State() == raft.Leader {
				leader = m
			} else {
				follower = m
			}
		}
		if leader != nil && follower != nil && known == len(ms) {
			return leader, follower
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no leader known to every node")
	return nil, nil
}

// A follower forwards over the leader's Raft port, so the cluster needs no
// HTTP addresses at all. Before, it answered "not leader" with no leader.
func TestForwardOverRaftPort(t *testing.T) {
	useDB(t)
	ms := startCluster(t, 3)
	leader, follower := leaderAndFollower(t, ms)

	if err := follower.apply(command{Op: "set", Key: "fwd", Value: "v"}); err != nil {
		t.Fatalf("forwarded set: %v", err)
	}
	if got := db.Get("fwd"); got != `"v"` {
		t.Fatalf("fwd = %s", got)
	}
	if err := follower.apply(command{Op: "clone", FromKey: "fwd", ToKey: "copy"}); err != nil {
		t.Fatal(err)
	}
	if err := follower.apply(command{Op: "del", Key: "fwd"}); err != nil {
		t.Fatal(err)
	}
	// The nodes share the document of this process, so one that lags can set
	// fwd again before it gets to the del.
	for deadline := time.Now().Add(5 * time.Second); db.Get("fwd") != "" || db.Get("copy") != `"v"`; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("document = %s", db.Get(""))
		}
	}

	// One connection carried all three writes.
	addr, _ := follower.raft.LeaderWithID()
	if n := len(follower.fwd.idle[string(addr)]); n != 1 {
		t.Fatalf("%d pooled connections, want 1", n)
	}

	// The leader closes the pooled connection; the next write dials again.
	leader.layer.CloseHandled()
	if err := follower.apply(command{Op: "set", Key: "again", Value: 1}); err != nil {
		t.Fatalf("set after the leader closed the connection: %v", err)
	}

	follower.forward = false
	if _, ok := AsNotLeader(follower.apply(command{Op: "del", Key: "x"})); !ok {
		t.Fatal("with forward off a follower should refuse")
	}
}

// A node that is not the leader answers a forwarded write with "not leader"
// and does not pass it on again.
func TestForwardToFollowerIsRefused(t *testing.T) {
	useDB(t)
	ms := startCluster(t, 3)
	_, follower := leaderAndFollower(t, ms)
	var other *Manager
	for _, m := range ms {
		if m != follower && m.raft.State() != raft.Leader {
			other = m
		}
	}
	err := other.forwardTCP(follower.layer.Addr().String(), []byte(`{"op":"del","key":"k"}`))
	if _, ok := AsNotLeader(err); !ok {
		t.Fatalf("forward to a follower = %v, want not leader", err)
	}
}

func TestForwardRejectsBadRequests(t *testing.T) {
	useDB(t)
	leader := startCluster(t, 1)[0]
	waitLeader(t, leader)
	addr := leader.layer.Addr().String()
	for req, want := range map[string]string{
		`{"op":"bogus"}`: "unknown op",
		`not json`:       "invalid",
	} {
		err := leader.forwardTCP(addr, []byte(req))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: error = %v, want %q", req, err, want)
		}
	}
}

// With node TLS both Raft's own connections and forwarded writes need a
// certificate. The one used names a host, while the nodes dial each other by
// IP address, as Raft does with a leader configured by host name.
func TestClusterOverTLS(t *testing.T) {
	useDB(t)
	ca := tlstest.NewCA(t)
	cert, key := ca.Issue(t, t.TempDir(), "node1")
	server, client, err := tlsconf.Node(cert, key, ca.File)
	if err != nil {
		t.Fatal(err)
	}
	ms := startClusterTLS(t, 3, server, client)
	leader, follower := leaderAndFollower(t, ms)
	if err := follower.apply(command{Op: "set", Key: "tls", Value: "v"}); err != nil {
		t.Fatal(err)
	}
	if got := db.Get("tls"); got != `"v"` {
		t.Fatalf("tls = %s", got)
	}

	addr := leader.layer.Addr().String()
	for _, conf := range []*tls.Config{nil, {InsecureSkipVerify: true}} {
		out := &Manager{layer: &muxLayer{tls: conf}}
		if err := out.forwardTCP(addr, []byte(`{"op":"del","key":"tls"}`)); err == nil {
			t.Fatal("a write without a node certificate was accepted")
		}
	}
	if got := db.Get("tls"); got != `"v"` {
		t.Fatalf("tls = %s", got)
	}
}
