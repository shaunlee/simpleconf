package tlsconf

import (
	"crypto/tls"
	"net"
	"os"
	"testing"
	"time"

	"github.com/shaunlee/simpleconf/internal/tlsconf/tlstest"
)

// handshake connects client to server and exchanges a byte each way. In TLS
// 1.3 a client only learns that its certificate was refused when it reads.
func handshake(t *testing.T, server, client *tls.Config) (*tls.ConnectionState, error) {
	t.Helper()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", server)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b := make([]byte, 1)
		if _, err := c.Read(b); err == nil {
			_, _ = c.Write(b)
		}
	}()
	c, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", ln.Addr().String(), client)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	if _, err := c.Write([]byte("x")); err != nil {
		return nil, err
	}
	if _, err := c.Read(make([]byte, 1)); err != nil {
		return nil, err
	}
	st := c.ConnectionState()
	return &st, nil
}

func TestNode(t *testing.T) {
	ca, other := tlstest.NewCA(t), tlstest.NewCA(t)
	cert, key := ca.Issue(t, t.TempDir(), "node1")
	server, client, err := Node(cert, key, ca.File)
	if err != nil {
		t.Fatal(err)
	}
	// The test dials 127.0.0.1, which the certificate does not name.
	if _, err := handshake(t, server, client); err != nil {
		t.Fatalf("nodes of one CA: %v", err)
	}

	ocert, okey := other.Issue(t, t.TempDir(), "node1")
	oserver, oclient, err := Node(ocert, okey, other.File)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handshake(t, oserver, client); err == nil {
		t.Fatal("a client must refuse a server from another CA")
	}
	// Trusts our server, but is not trusted by it.
	oclient.VerifyConnection = nil
	if _, err := handshake(t, server, oclient); err == nil {
		t.Fatal("a server must refuse a client from another CA")
	}
	if _, err := handshake(t, server, &tls.Config{InsecureSkipVerify: true}); err == nil {
		t.Fatal("a server must refuse a client without a certificate")
	}
}

func TestClientReloadsCertificate(t *testing.T) {
	ca := tlstest.NewCA(t)
	dir := t.TempDir()
	cert, key := ca.Issue(t, dir, "one")
	server, err := Client(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	served := func() string {
		t.Helper()
		st, err := handshake(t, server, &tls.Config{InsecureSkipVerify: true})
		if err != nil {
			t.Fatal(err)
		}
		return st.PeerCertificates[0].Subject.CommonName
	}
	touch := func(d time.Duration) {
		t.Helper()
		for _, f := range []string{cert, key} {
			if err := os.Chtimes(f, time.Time{}, time.Now().Add(d)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := served(); got != "one" {
		t.Fatalf("served %q", got)
	}

	// Half replaced: the key does not match yet.
	oldKey, _ := os.ReadFile(key)
	ca.Issue(t, dir, "two")
	newKey, _ := os.ReadFile(key)
	if err := os.WriteFile(key, oldKey, 0o600); err != nil {
		t.Fatal(err)
	}
	touch(time.Minute)
	if got := served(); got != "one" {
		t.Fatalf("served %q while the files did not match", got)
	}
	if err := os.WriteFile(key, newKey, 0o600); err != nil {
		t.Fatal(err)
	}
	touch(2 * time.Minute)
	if got := served(); got != "two" {
		t.Fatalf("served %q after the certificate was replaced", got)
	}
	// Gone altogether.
	if err := os.Remove(cert); err != nil {
		t.Fatal(err)
	}
	if got := served(); got != "two" {
		t.Fatalf("served %q", got)
	}
}

func TestLoadErrors(t *testing.T) {
	ca := tlstest.NewCA(t)
	cert, key := ca.Issue(t, t.TempDir(), "n")
	if _, err := Client("missing.pem", key); err == nil {
		t.Fatal("missing certificate")
	}
	if _, err := Client(cert, cert); err == nil {
		t.Fatal("a certificate is not a key")
	}
	if _, _, err := Node(cert, key, "missing.pem"); err == nil {
		t.Fatal("missing CA")
	}
	if _, _, err := Node(cert, key, key); err == nil {
		t.Fatal("a key is not a CA")
	}
}
