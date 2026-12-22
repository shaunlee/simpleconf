package peers

import (
	"crypto/tls"
	"net"
	"testing"

	"github.com/shaunlee/simpleconf/internal/db"
	"github.com/shaunlee/simpleconf/internal/tlsconf"
	"github.com/shaunlee/simpleconf/internal/tlsconf/tlstest"
)

func TestPeersOverTLS(t *testing.T) {
	resetSyncState(t)
	useDB(t)
	fastRetry(t)
	ca := tlstest.NewCA(t)
	cert, key := ca.Issue(t, t.TempDir(), "node1")
	server, client, err := tlsconf.Node(cert, key, ca.File)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { _ = serve(tls.NewListener(ln, server)) }()
	addr := ln.Addr().String()

	// Neither plain TCP nor TLS without a certificate gets the document.
	for _, conf := range []*tls.Config{nil, {InsecureSkipVerify: true}} {
		SetTLS(nil, conf)
		if doc, err := fetchDocument(addr); err == nil {
			t.Fatalf("an unauthenticated node read %q", doc)
		}
	}

	SetTLS(nil, client)
	w := workerFor(addr)
	if _, err := w.enqueue(syncOp{Method: "PUT", Path: "/db/k", Body: []byte("1")}); err != nil {
		t.Fatal(err)
	}
	drained(t, w)
	if doc, err := fetchDocument(addr); err != nil || doc != `{"k":1}` || db.Get("k") != "1" {
		t.Fatalf("document %q, %v", doc, err)
	}
	SetTLS(nil, nil)
}
