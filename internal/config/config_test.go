package config

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/shaunlee/simpleconf/internal/cluster"
	"github.com/shaunlee/simpleconf/internal/tlsconf/tlstest"
)

func load(t *testing.T, yml string) *Config {
	t.Helper()
	dir := t.TempDir()
	if yml != "" {
		os.Mkdir(filepath.Join(dir, "configs"), 0o755)
		os.WriteFile(filepath.Join(dir, "configs", "config.yml"), []byte(yml), 0o644)
	}
	t.Chdir(dir)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestDefaultsWithoutFile(t *testing.T) {
	c := load(t, "")
	if c.Listen != ":23456" || c.DBDir != "/data" || !c.Raft.Forward || c.TCPListen != "" {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestKeyPrecedence(t *testing.T) {
	c := load(t, "db_dir: flat\ndb:\n  dir: nested\ntcp_listen: :1\ntcp:\n  listen: :2\npeers_listen: :3\npeers:\n  listen: :4\n")
	if c.DBDir != "flat" || c.TCPListen != ":1" || c.PeerListen != ":4" {
		t.Fatalf("got db=%q tcp=%q peers=%q", c.DBDir, c.TCPListen, c.PeerListen)
	}
}

func TestEnvOverridesFile(t *testing.T) {
	t.Setenv("DB_DIR", "fromenv")
	c := load(t, "db:\n  dir: nested\n")
	if c.DBDir != "fromenv" {
		t.Fatalf("got %q", c.DBDir)
	}
}

func TestRaftPeers(t *testing.T) {
	c := load(t, "raft:\n  peers:\n    - \"n1, 127.0.0.1:1, 127.0.0.1:2\"\n    - n2,127.0.0.1:3\n    - bad\n")
	want := []cluster.Peer{
		{ID: "n1", RaftAddr: "127.0.0.1:1", HTTPAddr: "127.0.0.1:2"},
		{ID: "n2", RaftAddr: "127.0.0.1:3"}, // the HTTP address is optional
	}
	if !reflect.DeepEqual(c.Raft.Peers, want) {
		t.Fatalf("got %+v want %+v", c.Raft.Peers, want)
	}
}

func TestRaftFsync(t *testing.T) {
	if c := load(t, ""); c.Raft.Fsync != "" {
		t.Fatalf("default raft.fsync = %q, want empty (always)", c.Raft.Fsync)
	}
	if c := load(t, "raft:\n  fsync: everysec\n"); c.Raft.Fsync != "everysec" {
		t.Fatalf("raft.fsync = %q", c.Raft.Fsync)
	}
}

func TestBackups(t *testing.T) {
	if c := load(t, ""); c.Backups != 3 {
		t.Fatalf("default db.backups = %d want 3", c.Backups)
	}
	if c := load(t, "db:\n  backups: -1\n"); c.Backups != -1 {
		t.Fatalf("db.backups = %d want -1", c.Backups)
	}
}

func loadErr(t *testing.T, yml string) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "configs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "configs", "config.yml"), []byte(yml), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	_, err := Load()
	return err
}

func TestAuthTokens(t *testing.T) {
	c := load(t, `
auth:
  token: root
  tokens:
    - name: App
      token: MixedCase
      read: [App.Name]
      write:
        - app.flags
    - {token: 12345, read: ["*"]}
`)
	if !c.Auth.Lookup("root").CanWrite("") {
		t.Fatal("auth.token should have full access")
	}
	g := c.Auth.Lookup("MixedCase")
	if g == nil || !g.CanRead("App.Name") || g.CanRead("app.name") || !g.CanWrite("app.flags.x") {
		t.Fatalf("grant = %+v", g)
	}
	if g := c.Auth.Lookup("12345"); g == nil || !g.CanRead("") || g.CanWrite("x") {
		t.Fatalf("numeric token: %+v", g)
	}

	if c := load(t, "listen: :1\n"); c.Auth != nil || c.TLS != nil || c.NodeTLSServer != nil {
		t.Fatal("security should be off by default")
	}
	t.Setenv("AUTH_TOKEN", "fromenv")
	if c := load(t, "auth:\n  token: file\n"); c.Auth.Lookup("fromenv") == nil || c.Auth.Lookup("file") != nil {
		t.Fatal("AUTH_TOKEN should override auth.token")
	}
}

// A mistake in a security section must stop the server, not leave it open.
func TestSecurityMistakesAreErrors(t *testing.T) {
	for yml, want := range map[string]string{
		"auth:\n":              "no tokens",
		"auth: {token: ''}\n":  "no tokens",
		"auth: {tokens: []}\n": "no tokens",
		"auth: {tokn: x}\n":    "unknown key",
		"auth: {tokens: [{token: x, raed: [a]}]}\n":   "raed",
		"auth: {tokens: [{token: x}]}\n":              "neither read nor write",
		"tls: {cert: a.pem}\n":                        "tls.key is required",
		"tls:\n":                                      "tls.cert is required",
		"tls: {cert: a.pem, key: b.pem}\n":            "a.pem",
		"tls: {cert: a.pem, key: b.pem, ca: c.pem}\n": "unknown key",
		"node_tls: {cert: a.pem, key: b.pem}\n":       "node_tls.ca is required",
	} {
		if err := loadErr(t, yml); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", yml, err, want)
		}
	}
}

func TestTLSFiles(t *testing.T) {
	ca := tlstest.NewCA(t)
	cert, key := ca.Issue(t, t.TempDir(), "localhost")
	c := load(t, fmt.Sprintf("tls: {cert: %q, key: %q}\nnode_tls: {cert: %q, key: %q, ca: %q}\n", cert, key, cert, key, ca.File))
	if c.TLS == nil || c.NodeTLSServer == nil || c.NodeTLSClient == nil || c.Raft.NodeTLSServer != c.NodeTLSServer || c.Raft.NodeTLSClient != c.NodeTLSClient {
		t.Fatalf("TLS settings missing: %+v", c)
	}
}

func TestUnknownSectionIsWarnedAbout(t *testing.T) {
	var buf strings.Builder
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	load(t, "listen: :1\nauht: {token: x}\nDB: {dir: /x}\n")
	if got := buf.String(); strings.Count(got, "warning") != 1 || !strings.Contains(got, `"auht"`) {
		t.Fatalf("log = %q", got)
	}
}
