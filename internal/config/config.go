// Package config loads the service configuration from configs/config.yml and
// the environment.
package config

import (
	"crypto/tls"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"

	"github.com/go-viper/mapstructure/v2"
	"github.com/shaunlee/simpleconf/internal/auth"
	"github.com/shaunlee/simpleconf/internal/cluster"
	"github.com/shaunlee/simpleconf/internal/tlsconf"
	"github.com/spf13/viper"
	"gopkg.in/yaml.v3"
)

type Config struct {
	Listen    string
	TCPListen string
	DBDir     string
	Fsync     string
	Backups   int

	Auth *auth.Auth // nil when authentication is off

	// Nil when the ports use plain TCP. TLS is for the client ports, HTTP
	// and TCP; the others are for the Raft and peers ports.
	TLS                          *tls.Config
	NodeTLSServer, NodeTLSClient *tls.Config

	Raft cluster.Config

	PeerAddrs  []string
	PeerListen string
}

// Load reads configs/config.yml when present; a missing file is not an error.
// Every key can be overridden from the environment. db_dir and tcp_listen take
// precedence over db.dir and tcp.listen; peers.listen over peers_listen.
func Load() (*Config, error) {
	v := viper.New()
	v.SetConfigName("config")
	v.AddConfigPath("configs")
	v.SetConfigType("yaml")
	v.SetDefault("listen", ":23456")
	v.SetDefault("raft.forward", true)
	v.SetDefault("db.backups", 3)
	v.AutomaticEnv()
	if err := v.ReadInConfig(); err != nil {
		if _, ok := err.(viper.ConfigFileNotFoundError); !ok {
			return nil, err
		}
	}

	c := &Config{
		Listen:    v.GetString("listen"),
		TCPListen: first(v.GetString("tcp_listen"), v.GetString("tcp.listen")),
		DBDir:     first(v.GetString("db_dir"), v.GetString("db.dir"), "/data"),
		Fsync:     v.GetString("db.fsync"),
		Backups:   v.GetInt("db.backups"),
		Raft: cluster.Config{
			Enabled:   v.GetBool("raft.enabled"),
			Forward:   v.GetBool("raft.forward"),
			NodeID:    v.GetString("raft.node_id"),
			RaftAddr:  v.GetString("raft.listen"),
			HTTPAddr:  v.GetString("raft.http_addr"),
			Bootstrap: v.GetBool("raft.bootstrap"),
			Peers:     parseRaftPeers(v.GetStringSlice("raft.peers")),
			Fsync:     v.GetString("raft.fsync"),
		},
		PeerAddrs:  v.GetStringSlice("peers.addresses"),
		PeerListen: first(v.GetString("peers.listen"), v.GetString("peers_listen")),
	}
	if err := loadSecurity(v, c); err != nil {
		return nil, err
	}
	return c, nil
}

// loadSecurity reads auth, tls and node_tls. A section that is present but
// incomplete or misspelt is an error: ignoring it would leave the server open
// while its config says otherwise.
func loadSecurity(v *viper.Viper, c *Config) error {
	present, err := topLevelKeys(v.ConfigFileUsed())
	if err != nil {
		return err
	}
	for k := range present {
		if !slices.Contains(topLevel, k) {
			log.Printf("warning: config: unknown setting %q is ignored", k)
		}
	}
	hasAuth, err := section(v, present, "auth", "token", "tokens")
	if err != nil {
		return err
	}
	full := first(v.GetString("auth_token"), v.GetString("auth.token"))
	if hasAuth || full != "" {
		var tokens []auth.Token
		strict := func(dc *mapstructure.DecoderConfig) { dc.ErrorUnused = true }
		if err := v.UnmarshalKey("auth.tokens", &tokens, strict); err != nil {
			return fmt.Errorf("auth.tokens: %w", err)
		}
		if c.Auth, err = auth.New(full, tokens); err != nil {
			return err
		}
	}

	hasTLS, err := section(v, present, "tls", "cert", "key")
	if err != nil {
		return err
	}
	if hasTLS {
		if err := required(v, "tls.cert", "tls.key"); err != nil {
			return err
		}
		if c.TLS, err = tlsconf.Client(v.GetString("tls.cert"), v.GetString("tls.key")); err != nil {
			return fmt.Errorf("tls: %w", err)
		}
	}

	hasNode, err := section(v, present, "node_tls", "cert", "key", "ca")
	if err != nil {
		return err
	}
	if hasNode {
		if err := required(v, "node_tls.cert", "node_tls.key", "node_tls.ca"); err != nil {
			return err
		}
		c.NodeTLSServer, c.NodeTLSClient, err = tlsconf.Node(
			v.GetString("node_tls.cert"), v.GetString("node_tls.key"), v.GetString("node_tls.ca"))
		if err != nil {
			return fmt.Errorf("node_tls: %w", err)
		}
		c.Raft.NodeTLSServer, c.Raft.NodeTLSClient = c.NodeTLSServer, c.NodeTLSClient
	}
	return nil
}

// topLevel lists every setting Load reads at the top of the file.
var topLevel = []string{
	"listen", "db", "db_dir", "tcp", "tcp_listen", "raft", "peers", "peers_listen",
	"auth", "auth_token", "tls", "node_tls",
}

// topLevelKeys returns the sections of the config file, in lower case. viper
// leaves out one that is empty, which must not pass for one that is absent.
func topLevelKeys(file string) (map[string]bool, error) {
	keys := map[string]bool{}
	if file == "" {
		return keys, nil
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	for k := range doc {
		keys[strings.ToLower(k)] = true
	}
	return keys, nil
}

// section reports whether the file has the section name, and fails if it has
// a key other than those known.
func section(v *viper.Viper, present map[string]bool, name string, known ...string) (bool, error) {
	if !present[name] {
		return false, nil
	}
	for k := range v.GetStringMap(name) {
		if !slices.Contains(known, k) {
			return false, fmt.Errorf("%s: unknown key %q", name, k)
		}
	}
	return true, nil
}

func required(v *viper.Viper, keys ...string) error {
	for _, k := range keys {
		if v.GetString(k) == "" {
			return fmt.Errorf("%s is required", k)
		}
	}
	return nil
}

func first(vals ...string) string {
	for _, v := range vals {
		if len(v) > 0 {
			return v
		}
	}
	return ""
}

func parseRaftPeers(raw []string) []cluster.Peer {
	peers := make([]cluster.Peer, 0, len(raw))
	for _, row := range raw {
		row = strings.TrimSpace(row)
		if len(row) == 0 {
			continue
		}
		// The HTTP address is only told to clients as the leader's; writes
		// are forwarded over the Raft port.
		parts := strings.Split(row, ",")
		if len(parts) < 2 {
			log.Printf("ignored invalid raft peer row %q, expected id,raft_addr[,http_addr]", row)
			continue
		}
		p := cluster.Peer{
			ID:       strings.TrimSpace(parts[0]),
			RaftAddr: strings.TrimSpace(parts[1]),
		}
		if len(parts) > 2 {
			p.HTTPAddr = strings.TrimSpace(parts[2])
		}
		peers = append(peers, p)
	}
	return peers
}
