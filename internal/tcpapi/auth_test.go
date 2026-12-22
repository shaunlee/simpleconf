package tcpapi

import (
	"bufio"
	"crypto/tls"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/shaunlee/simpleconf/internal/auth"
	"github.com/shaunlee/simpleconf/internal/db"
	"github.com/shaunlee/simpleconf/internal/tlsconf"
	"github.com/shaunlee/simpleconf/internal/tlsconf/tlstest"
)

func authServer(t *testing.T) *Server {
	t.Helper()
	if err := db.Replace(`{"app":{"name":"x"},"secret":"s"}`); err != nil {
		t.Fatal(err)
	}
	a, err := auth.New("root", []auth.Token{{Token: "app", Read: []string{"app"}, Write: []string{"app.flags"}}})
	if err != nil {
		t.Fatal(err)
	}
	s := New()
	s.Auth = a
	return s
}

func listen(t *testing.T, s *Server) string {
	t.Helper()
	go func() { _ = s.Listen("127.0.0.1:0") }()
	t.Cleanup(s.Shutdown)
	for range 500 {
		s.mu.Lock()
		l := s.listener
		s.mu.Unlock()
		if l != nil {
			return l.Addr().String()
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the server did not start")
	return ""
}

func dial(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	return c
}

// talk sends input, closes that side, and returns all that came back.
func talk(t *testing.T, addr, input string) string {
	t.Helper()
	c := dial(t, addr)
	_, _ = io.WriteString(c, input)
	_ = c.(*net.TCPConn).CloseWrite()
	b, _ := io.ReadAll(c)
	return string(b)
}

func TestAuth(t *testing.T) {
	addr := listen(t, authServer(t))
	const denied = "-ERR permission denied\n"
	for _, c := range []struct{ in, want string }{
		{"PING\n=secret\n", "+PONG\n-ERR authentication required\n"},
		{"+secret\nAUTH root\n=secret\n", "-ERR authentication required\n"},
		{"AUTH wrong\n=secret\n", "-ERR invalid token\n"},
		{"AUTH\n", "-ERR invalid token\n"},
		{"AUTH app\n=app.name\n=secret\n=\n=s*\n", "+OK\n$3\n\"x\"\n" + denied + denied + denied},
		// A refused set still takes its value line.
		{"auth app\n+secret\n=app.name\n=app.name\n", "+OK\n" + denied + "$3\n\"x\"\n"},
		{"AUTH app\n+app.flags.a\n1\n-app.flags.a\n<app.name\n>app.flags.b\n", "+OK\n+OK\n+OK\n+OK\n"},
		{"AUTH app\n-app\n<secret\n>app.flags.b\n<app.name\n>secret\n*\n~secret\n~\n", "+OK\n" + strings.Repeat(denied, 6)},
		{"AUTH app\nAUTH root\n=secret\n*\n", "+OK\n+OK\n$3\n\"s\"\n+OK\n"},
		{"AUTH app\nAUTH wrong\n=app.name\n", "+OK\n-ERR invalid token\n"},
	} {
		if got := talk(t, addr, c.in); got != c.want {
			t.Errorf("%q:\n got %q\nwant %q", c.in, got, c.want)
		}
	}
	if got := db.Get("secret"); got != `"s"` {
		t.Fatalf("secret = %s", got)
	}
}

func TestAuthOff(t *testing.T) {
	if got, want := talk(t, listen(t, New()), "AUTH x\nPING\nabc\n"), "-ERR authentication is not enabled\n+PONG\n-ERR unknown command\n"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

// Before it authenticates, a client can neither send a long line nor stay.
func TestUnauthenticatedLimits(t *testing.T) {
	orig := authTimeout
	authTimeout = 300 * time.Millisecond
	defer func() { authTimeout = orig }()
	s := authServer(t)
	addr := listen(t, s)

	c := dial(t, addr)
	if _, err := io.WriteString(c, strings.Repeat("x", 5000)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, _ = io.ReadAll(c)
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("a long line was held for %v", d)
	}

	c = dial(t, addr)
	if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
		t.Errorf("silent client: %q, %v", b, err)
	}

	// The limit ends with AUTH.
	c = dial(t, addr)
	r := bufio.NewReader(c)
	_, _ = io.WriteString(c, "AUTH app\n")
	readLine(t, r)
	time.Sleep(2 * authTimeout)
	_, _ = io.WriteString(c, "PING\n")
	if got := readLine(t, r); got != "+PONG\n" {
		t.Errorf("after idling: %q", got)
	}
	s.Shutdown()
}

func TestWatchOverTLS(t *testing.T) {
	ca := tlstest.NewCA(t)
	conf, err := tlsconf.Client(ca.Issue(t, t.TempDir(), "localhost"))
	if err != nil {
		t.Fatal(err)
	}
	s := authServer(t)
	s.TLS = conf
	addr := listen(t, s)

	c := tls.Client(dial(t, addr), &tls.Config{RootCAs: ca.Pool(), ServerName: "localhost"})
	r := bufio.NewReader(c)
	value := func(want string) {
		t.Helper()
		if got := readLine(t, r) + readLine(t, r); got != want {
			t.Fatalf("got %q want %q", got, want)
		}
	}
	if _, err := io.WriteString(c, "AUTH app\n~app.*\n~app.name\n"); err != nil {
		t.Fatal(err)
	}
	value("+OK\n-ERR " + db.ErrWatchQuery.Error() + "\n")
	value("$3\n\"x\"\n")
	_ = db.Set("app.name", "yy")
	value("$4\n\"yy\"\n")
	_ = db.Del("app.name")
	value("$0\n\n")

	// Shutdown ends the watch.
	s.Shutdown()
	if _, err := r.ReadByte(); err != io.EOF {
		t.Fatalf("after shutdown: %v", err)
	}
}

// A watch ends when the client closes, even if nothing ever changes.
func TestWatchEndsWithClient(t *testing.T) {
	s := authServer(t)
	s.Auth = nil
	c := dial(t, listen(t, s))
	r := bufio.NewReader(c)
	_, _ = io.WriteString(c, "~app.name\n")
	readLine(t, r)
	readLine(t, r)
	c.Close()
	s.mu.Lock()
	s.listener.Close() // so that nothing is added to wg
	s.mu.Unlock()
	ended := make(chan struct{})
	go func() { s.wg.Wait(); close(ended) }()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch outlived its client")
	}
}
