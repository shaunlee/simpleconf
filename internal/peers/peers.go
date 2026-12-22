package peers

import (
	"errors"
	"log"
	"net"
	"sync"
	"time"
)

var (
	peers   []string
	peersMu sync.RWMutex
)

// Listen serves the peers protocol on the peers port.
func Listen(addr string, peerAddrs []string) {
	Configure(peerAddrs)

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Panic(err)
	}
	if err := serve(ln); err != nil {
		log.Panic(err)
	}
}

// serve answers connections on ln until it is closed.
func serve(ln net.Listener) error {
	for {
		c, err := ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return nil
		}
		if err != nil {
			// Out of file descriptors, say. The peers keep their queues and
			// retry, so wait for it to pass rather than stop the node.
			log.Printf("peers: accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go func() {
			defer c.Close()
			serveTCP(c)
		}()
	}
}

func Configure(peerAddrs []string) {
	copied := append([]string(nil), peerAddrs...)

	peersMu.Lock()
	peers = copied
	peersMu.Unlock()

	ensureWorkers(copied)
}

func peerAddresses() []string {
	peersMu.RLock()
	defer peersMu.RUnlock()
	return append([]string(nil), peers...)
}
