package httpapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shaunlee/simpleconf/internal/auth"
	"github.com/shaunlee/simpleconf/internal/db"
)

func testAuth(t *testing.T) *auth.Auth {
	t.Helper()
	a, err := auth.New("root", []auth.Token{{Token: "app", Read: []string{"app"}, Write: []string{"app.flags"}}})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAuth(t *testing.T) {
	if err := db.Replace(`{"app":{"name":"x"},"secret":"s"}`); err != nil {
		t.Fatal(err)
	}
	app := New(testAuth(t))
	for _, c := range []struct {
		method, path, header string
		status               int
	}{
		{"GET", "/", "", 200},
		{"GET", "/db", "", 401},
		{"GET", "/db/app", "", 401},
		{"PUT", "/db/app", "", 401},
		{"DELETE", "/db/app", "", 401},
		{"POST", "/clone/app/b", "", 401},
		{"POST", "/vacuum", "", 401},
		{"GET", "/watch", "", 401},
		{"GET", "/watch/app", "", 401},
		{"HEAD", "/db/app", "", 401},
		{"GET", "/db/app", "Bearer wrong", 401},
		{"GET", "/db/app", "Bearer", 401},
		{"GET", "/db/app", "Basic app", 401},
		{"GET", "/db/app", "app", 401},

		{"GET", "/db/app", "Bearer app", 200},
		{"GET", "/db/app.name", "bearer app", 200},
		{"GET", "/db", "Bearer app", 403},
		{"GET", "/db/", "Bearer app", 403},
		{"GET", "/db/secret", "Bearer app", 403},
		{"GET", "/db/s*", "Bearer app", 403},
		{"GET", "/watch", "Bearer app", 403},
		{"GET", "/watch/secret", "Bearer app", 403},
		{"PUT", "/db/app.name", "Bearer app", 403},
		{"PUT", "/db/app.flags.x", "Bearer app", 202},
		{"DELETE", "/db/app.flags.x", "Bearer app", 202},
		{"DELETE", "/db/app", "Bearer app", 403},
		{"POST", "/clone/app.name/app.flags.n", "Bearer app", 202},
		{"POST", "/clone/secret/app.flags.n", "Bearer app", 403},
		{"POST", "/clone/app.name/secret", "Bearer app", 403},
		{"POST", "/vacuum", "Bearer app", 403},

		{"GET", "/db", "Bearer root", 200},
		{"PUT", "/db/secret", "Bearer root", 202},
		{"POST", "/vacuum", "Bearer root", 202},
	} {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader("1"))
		if c.header != "" {
			req.Header.Set("Authorization", c.header)
		}
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.status {
			t.Errorf("%s %s with %q: %d want %d", c.method, c.path, c.header, resp.StatusCode, c.status)
		}
		if (resp.StatusCode == http.StatusUnauthorized) != (resp.Header.Get("WWW-Authenticate") != "") {
			t.Errorf("%s %s: WWW-Authenticate = %q", c.method, c.path, resp.Header.Get("WWW-Authenticate"))
		}
	}
}
