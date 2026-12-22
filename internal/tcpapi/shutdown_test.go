package tcpapi

import (
	"bufio"
	"io"
	"testing"
	"time"

	"github.com/shaunlee/simpleconf/internal/db"
)

// Once Shutdown returns the db is closed, so a client that was connected and
// idle must not have one more write accepted.
func TestShutdownTakesNoMoreWrites(t *testing.T) {
	if err := db.Replace("{}"); err != nil {
		t.Fatal(err)
	}
	s := New()
	addr := listen(t, s)
	idle, half := dial(t, addr), dial(t, addr)
	_, _ = io.WriteString(idle, "PING\n")
	readLine(t, bufio.NewReader(idle))
	_, _ = io.WriteString(half, "PING\n+late\n")
	readLine(t, bufio.NewReader(half))

	start := time.Now()
	s.Shutdown()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Shutdown took %v with only idle clients", d)
	}
	_, _ = io.WriteString(idle, "+late\n1\n")
	_, _ = io.WriteString(half, "1\n")
	if b, _ := io.ReadAll(idle); len(b) != 0 {
		t.Errorf("idle client got %q after Shutdown", b)
	}
	if b, _ := io.ReadAll(half); len(b) != 0 {
		t.Errorf("client in the middle of a set got %q after Shutdown", b)
	}
	if got := db.Get("late"); got != "" {
		t.Fatalf("a write was accepted after Shutdown: %s", got)
	}
}
