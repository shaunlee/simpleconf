package main

import (
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/shaunlee/simpleconf/internal/cluster"
	"github.com/shaunlee/simpleconf/internal/config"
	"github.com/shaunlee/simpleconf/internal/db"
	"github.com/shaunlee/simpleconf/internal/httpapi"
	"github.com/shaunlee/simpleconf/internal/peers"
	"github.com/shaunlee/simpleconf/internal/tcpapi"
)

// shutdownTimeout bounds the wait for HTTP requests in progress. Without it a
// client that stopped reading a watch could keep the process from exiting.
const shutdownTimeout = 5 * time.Second

func main() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config error: %v", err)
	}

	logSecurity(cfg)

	if cfg.Raft.Enabled {
		db.DisableAOF()
	}

	policy, err := db.ParseFsyncPolicy(cfg.Fsync)
	if err != nil {
		log.Fatalf("config error: %v", err)
	}
	db.SetFsyncPolicy(policy)
	peers.SetFsyncPolicy(policy)
	db.SetBackups(cfg.Backups)

	db.Init(cfg.DBDir)
	defer db.Close(true)
	if !cfg.Raft.Enabled {
		peers.SetWALDir(filepath.Join(cfg.DBDir, "peers-wal"))
	}

	cfg.Raft.Dir = filepath.Join(cfg.DBDir, "raft")
	raftManager, err := cluster.Start(cfg.Raft)
	if err != nil {
		log.Panic(err)
	}
	cluster.SetDefault(raftManager)
	defer raftManager.Shutdown()

	if !cfg.Raft.Enabled {
		peers.SetTLS(cfg.NodeTLSServer, cfg.NodeTLSClient)
		peers.Restore(cfg.PeerAddrs)
		if len(cfg.PeerAddrs) > 0 {
			cluster.SetLocalWriteHook(peers.SyncWrite)
		}

		if len(cfg.PeerListen) > 0 {
			log.Println("peer server listening on", cfg.PeerListen)
			go peers.Listen(cfg.PeerListen, cfg.PeerAddrs)
			defer peers.Shutdown()
		}
	}

	app := httpapi.New(cfg.Auth)
	go func() {
		if err := app.Listen(cfg.Listen, fiber.ListenConfig{DisableStartupMessage: true, TLSConfig: cfg.TLS}); err != nil {
			log.Panic(err)
		}
	}()

	tcpApp := tcpapi.New()
	tcpApp.Auth, tcpApp.TLS = cfg.Auth, cfg.TLS
	if len(cfg.TCPListen) > 0 {
		log.Println("tcp server listening on", cfg.TCPListen)
		go func() {
			if err := tcpApp.Listen(cfg.TCPListen); err != nil {
				log.Panic(err)
			}
		}()
	}
	// Both at once: one after the other, their timeouts would add up to the
	// ten seconds after which docker stop kills the process.
	defer func() {
		var wg sync.WaitGroup
		wg.Go(tcpApp.Shutdown)
		if err := app.ShutdownWithTimeout(shutdownTimeout); err != nil {
			log.Printf("http shutdown: %v", err)
		}
		wg.Wait()
	}()

	log.Println("http server listening on", cfg.Listen)
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
	<-ch
}

// logSecurity says which protections are on, so that a misspelt section is
// noticed, and warns of settings that leave a way around the tokens.
func logSecurity(cfg *config.Config) {
	onOff := map[bool]string{true: "on", false: "off"}
	log.Println("auth", onOff[cfg.Auth != nil], "- tls", onOff[cfg.TLS != nil], "- node_tls", onOff[cfg.NodeTLSServer != nil])
	if cfg.Auth == nil {
		return
	}
	if cfg.TLS == nil {
		log.Println("warning: auth is on without tls; tokens cross the network in the clear")
	}
	if (cfg.Raft.Enabled || len(cfg.PeerListen) > 0) && cfg.NodeTLSServer == nil {
		log.Println("warning: auth is on without node_tls; whoever can reach the node port can read and write without a token")
	}
}
