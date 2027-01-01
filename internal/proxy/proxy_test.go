package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/config"
)

// The page of a server that doesn't answer is read away from the project's
// folder, so its commands must name the server with -a.
func TestNotRespondingPage(t *testing.T) {
	ln, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close() // nothing listens there now

	t.Setenv("HOMEBASE_CONFIG", filepath.Join(t.TempDir(), "servers.yaml"))
	if _, err := config.Update(func(c *config.Config) error {
		c.Servers["web"] = &config.Server{Dir: "/x", Command: "true", Port: port}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	r := httptest.NewRequest("GET", "http://web.localhost/", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	w := httptest.NewRecorder()
	(&Proxy{}).ServeHTTP(w, r)

	if w.Code != http.StatusBadGateway {
		t.Errorf("status %d, want 502", w.Code)
	}
	for _, line := range []string{"Start it:  homebase restart -a web\n", "Logs:      homebase logs -a web\n"} {
		if !strings.Contains(w.Body.String(), line) {
			t.Errorf("no %q in:\n%s", line, w.Body)
		}
	}
}
