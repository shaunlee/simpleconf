package httpapi

import (
	"bufio"
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
	"github.com/shaunlee/simpleconf/internal/db"
	"github.com/shaunlee/simpleconf/internal/tlsconf"
	"github.com/shaunlee/simpleconf/internal/tlsconf/tlstest"
)

// serveApp runs app on a real port; app.Test cannot stream.
func serveApp(t *testing.T, app *fiber.App, conf *tls.Config) string {
	t.Helper()
	addr := make(chan net.Addr, 1)
	go func() {
		_ = app.Listen("127.0.0.1:0", fiber.ListenConfig{
			DisableStartupMessage: true,
			TLSConfig:             conf,
			ListenerAddrFunc:      func(a net.Addr) { addr <- a },
		})
	}()
	t.Cleanup(func() { _ = app.ShutdownWithTimeout(time.Second) })
	select {
	case a := <-addr:
		return a.String()
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not start")
		return ""
	}
}

// event reads up to the blank line that ends an event.
func event(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var sb strings.Builder
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("reading an event: %v (got %q)", err, sb.String())
		}
		if l == "\n" {
			return sb.String()
		}
		sb.WriteString(l)
	}
}

func openWatch(t *testing.T, c *http.Client, url string) (*bufio.Reader, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Authorization", "Bearer app")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != 200 || ct != "text/event-stream" {
		t.Fatalf("%d %s", resp.StatusCode, ct)
	}
	return bufio.NewReader(resp.Body), cancel
}

func TestWatchStream(t *testing.T) {
	orig := heartbeatEvery
	heartbeatEvery = 200 * time.Millisecond
	defer func() { heartbeatEvery = orig }()
	if err := db.Replace(`{"app":{"name":"x"}}`); err != nil {
		t.Fatal(err)
	}
	ca := tlstest.NewCA(t)
	conf, err := tlsconf.Client(ca.Issue(t, t.TempDir(), "localhost"))
	if err != nil {
		t.Fatal(err)
	}
	app := New(testAuth(t))
	addr := serveApp(t, app, conf)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: ca.Pool(), ServerName: "localhost"}}}
	r, _ := openWatch(t, client, "https://"+addr+"/watch/app.name")

	want := func(want string) {
		t.Helper()
		for {
			got := event(t, r)
			if got == ":\n" {
				continue
			}
			if got != want {
				t.Fatalf("event %q want %q", got, want)
			}
			return
		}
	}
	want("data: \"x\"\n")
	if got := event(t, r); got != ":\n" {
		t.Fatalf("idle watch sent %q, want a heartbeat", got)
	}
	_ = db.Set("app.name", "y")
	want("data: \"y\"\n")
	_ = db.Del("app")
	want("event: missing\ndata:\n")
	_ = db.Replace("{\"app\":{\"name\":\"z\"}}")
	want("data: \"z\"\n")

	// An open watch must not hold up Shutdown.
	start := time.Now()
	if err := app.ShutdownWithTimeout(5 * time.Second); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
}

func TestWriteEventKeepsLinesApart(t *testing.T) {
	var sb strings.Builder
	bw := bufio.NewWriter(&sb)
	writeEvent(bw, "{\r\n\"a\":1\n}")
	bw.Flush()
	if got, want := sb.String(), "data: {\ndata: \"a\":1\ndata: }\n\n"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestWatchRefusesQueries(t *testing.T) {
	resp, err := New(nil).Test(httptest.NewRequest("GET", "/watch/a*", nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
