package proxy

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestSharedNeedsToken(t *testing.T) {
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("app"))
	}))
	defer app.Close()
	u, _ := url.Parse(app.URL)
	port, _ := strconv.Atoi(u.Port())

	cfgPath := filepath.Join(t.TempDir(), "servers.yaml")
	t.Setenv("HOMEBASE_CONFIG", cfgPath)
	// "old" has the public: true of older versions and no token
	cfg := "servers:\n" +
		"  web:\n    port: " + strconv.Itoa(port) + "\n    share:\n      token: s3cret\n" +
		"  old:\n    port: " + strconv.Itoa(port) + "\n    share:\n      public: true\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	p := &Proxy{}

	for _, tc := range []struct {
		name, host, path, header string
		want                     int
	}{
		{"no token", "web.dev.example.com", "/", "", http.StatusUnauthorized},
		{"wrong token", "web.dev.example.com", "/", "nope", http.StatusUnauthorized},
		{"header", "web.dev.example.com", "/", "s3cret", http.StatusOK},
		{"link sets cookie", "web.dev.example.com", "/?homebase_token=s3cret", "", http.StatusFound},
		{"old public share", "old.dev.example.com", "/", "", http.StatusUnauthorized},
		{"old public share, empty header", "old.dev.example.com", "/?homebase_token=", "", http.StatusUnauthorized},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host = tc.host
		if tc.header != "" {
			r.Header.Set(tokenHeader, tc.header)
		}
		w := httptest.NewRecorder()
		p.serveShared(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, w.Code, tc.want)
		}
	}
}
