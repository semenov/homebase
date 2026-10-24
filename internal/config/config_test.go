package config

import (
	"os"
	"path/filepath"
	"strings"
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
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	for _, gone := range []string{"share", "s3cret", "mac_id", "dev_domain", "tunnel"} {
		if strings.Contains(string(b), gone) {
			t.Errorf("%q is still in the saved config:\n%s", gone, b)
		}
	}
}
