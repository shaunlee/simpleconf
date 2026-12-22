package db

import (
	"errors"
	"testing"
)

// A request that outlives the wait for it at shutdown finds the db closed.
// Nothing would write its record, so it must not be told the write is stored.
func TestWritesAfterCloseAreRefused(t *testing.T) {
	dir := t.TempDir()
	Init(dir)
	t.Cleanup(func() { Init(t.TempDir()); Close() })
	if err := Replace(`{"a":1}`); err != nil {
		t.Fatal(err)
	}
	Close(true)

	for name, write := range map[string]func() error{
		"Set":    func() error { return Set("b", 2) },
		"SetRaw": func() error { return SetRaw("b", []byte("2")) },
		"Del":    func() error { return Del("a") },
		"Clone":  func() error { return Clone("a", "b") },
	} {
		if err := write(); !errors.Is(err, ErrWritesRefused) {
			t.Errorf("%s after Close: got %v, want ErrWritesRefused", name, err)
		}
	}
	if got := Get(""); got != `{"a":1}` {
		t.Errorf("document changed after Close: %s", got)
	}

	Init(dir)
	if err := Set("b", 2); err != nil {
		t.Errorf("Set after opening again: %v", err)
	}
}
