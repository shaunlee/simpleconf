// Package tlsconf builds the TLS settings for the client ports and for the
// connections between nodes.
package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"os"
	"sync"
	"time"
)

// Client returns the settings for the ports clients connect to. The key
// exchange is left to Go's defaults, which prefer a post-quantum hybrid and
// still accept clients that lack it.
func Client(certFile, keyFile string) (*tls.Config, error) {
	c, err := newKeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return c.get(), nil },
	}, nil
}

// nodeKeyExchange is the only key exchange between nodes: X25519 combined
// with ML-KEM, so that recorded traffic stays unreadable unless both are
// broken. Every version with node_tls supports it.
var nodeKeyExchange = []tls.CurveID{tls.X25519MLKEM768}

// Node returns the settings for a port other nodes connect to, and for
// connecting to theirs. Both sides must present a certificate signed by the
// CA in caFile.
//
// Host names are not checked. Raft names the leader by its resolved IP, which
// a certificate for a host name does not cover, and any holder of a
// certificate from the CA is a node anyway. So the CA must be one that signs
// nothing but nodes.
func Node(certFile, keyFile, caFile string) (server, client *tls.Config, err error) {
	c, err := newKeyPair(certFile, keyFile)
	if err != nil {
		return nil, nil, err
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, nil, fmt.Errorf("no certificate found in %s", caFile)
	}
	server = &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: nodeKeyExchange,
		GetCertificate:   func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return c.get(), nil },
		ClientAuth:       tls.RequireAndVerifyClientCert,
		ClientCAs:        pool,
	}
	client = &tls.Config{
		MinVersion:           tls.VersionTLS13,
		CurvePreferences:     nodeKeyExchange,
		GetClientCertificate: func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return c.get(), nil },
		// Skips only the built-in check, which insists on a host name.
		// VerifyConnection does the rest of it, on every connection.
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("the node presented no certificate")
			}
			opts := x509.VerifyOptions{Roots: pool, Intermediates: x509.NewCertPool()}
			for _, ic := range cs.PeerCertificates[1:] {
				opts.Intermediates.AddCert(ic)
			}
			_, err := cs.PeerCertificates[0].Verify(opts)
			return err
		},
	}
	return server, client, nil
}

// keyPair is a certificate that is read again when its files change, so that
// renewing it does not take a restart.
type keyPair struct {
	certFile, keyFile string

	mu              sync.Mutex
	cert            *tls.Certificate
	certMod, keyMod time.Time // of the files cert came from
	badCert, badKey time.Time // of the last files that did not load
}

func newKeyPair(certFile, keyFile string) (*keyPair, error) {
	k := &keyPair{certFile: certFile, keyFile: keyFile}
	cm, km, err := k.modTimes()
	if err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", certFile, err)
	}
	k.cert, k.certMod, k.keyMod = &cert, cm, km
	return k, nil
}

func (k *keyPair) modTimes() (cert, key time.Time, err error) {
	ci, err := os.Stat(k.certFile)
	if err != nil {
		return cert, key, err
	}
	ki, err := os.Stat(k.keyFile)
	if err != nil {
		return cert, key, err
	}
	return ci.ModTime(), ki.ModTime(), nil
}

// get returns the current certificate. If the files changed but do not load,
// as between the two being replaced, it stays with the one it has.
func (k *keyPair) get() *tls.Certificate {
	k.mu.Lock()
	defer k.mu.Unlock()
	cm, km, err := k.modTimes()
	if err != nil || cm.Equal(k.certMod) && km.Equal(k.keyMod) || cm.Equal(k.badCert) && km.Equal(k.badKey) {
		return k.cert
	}
	cert, err := tls.LoadX509KeyPair(k.certFile, k.keyFile)
	if err != nil {
		log.Printf("tls: keeping the old certificate: %s: %v", k.certFile, err)
		k.badCert, k.badKey = cm, km
		return k.cert
	}
	log.Printf("tls: loaded a new certificate from %s", k.certFile)
	k.cert, k.certMod, k.keyMod = &cert, cm, km
	return k.cert
}
