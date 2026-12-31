package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A config of a version that had shares still loads, and saving it drops them.
func TestSharesOfOlderVersionsAreDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "servers.yaml")
	t.Setenv("HOMEBASE_CONFIG", path)
	old := `proxy:
  port: 80
  domain: localhost
  share_port: 8780
server:
  host: root@example.com
  mac_id: vlads-mac-1a2b3c
  domain: example.com
  dev_domain: dev.example.com
tunnel:
  name: old
  id: x
  domain: example.com
servers:
  web:
    dir: /tmp/web
    command: npm run dev
    port: 4000
    share:
      token: s3cret
`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Remote == nil || c.Remote.Host != "root@example.com" || c.Remote.Domain != "example.com" || c.Servers["web"].Port != 4000 {
		t.Fatalf("got %+v / %+v", c.Remote, c.Servers["web"])
	}
	if _, err := Update(func(*Config) error { return nil }); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	for _, gone := range []string{"share", "s3cret", "mac_id", "dev_domain", "tunnel"} {
		if strings.Contains(string(b), gone) {
			t.Errorf("%q is still in the saved config:\n%s", gone, b)
		}
	}
}

// Commands that run at the same time must not lose each other's servers or
// give out a port twice.
func TestUpdateConcurrently(t *testing.T) {
	t.Setenv("HOMEBASE_CONFIG", filepath.Join(t.TempDir(), "new", "servers.yaml"))
	const n = 20
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			_, err := Update(func(c *Config) error {
				c.Servers[fmt.Sprintf("app%d", i)] = &Server{Dir: "/x", Port: c.FreePort()}
				return nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	ports := map[int]bool{}
	for _, s := range c.Servers {
		ports[s.Port] = true
	}
	if len(c.Servers) != n || len(ports) != n {
		t.Errorf("%d servers on %d ports, want %d on as many", len(c.Servers), len(ports), n)
	}
	if fi, _ := os.Stat(Path()); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
}

func TestUpdateFailsWithoutSaving(t *testing.T) {
	t.Setenv("HOMEBASE_CONFIG", filepath.Join(t.TempDir(), "servers.yaml"))
	no := errors.New("no")
	if _, err := Update(func(c *Config) error { c.Servers["a"] = &Server{}; return no }); err != no {
		t.Errorf("got %v", err)
	}
	if c, _ := Load(); len(c.Servers) != 0 {
		t.Errorf("saved %v", c.Servers)
	}
}
