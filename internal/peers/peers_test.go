package peers

import (
	"testing"

	"github.com/shaunlee/simpleconf/internal/db"
)

func useDB(t *testing.T) {
	t.Helper()
	db.Init(t.TempDir())
	t.Cleanup(func() { db.Close() })
	// Init loads into the document left by an earlier test.
	if err := db.Replace("{}"); err != nil {
		t.Fatal(err)
	}
}
