package agent

import (
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func TestReverseProxyKeepsStreams(t *testing.T) {
	caddyVersionOnce.Do(func() {})
	defer func() { caddyMajor, caddyMinor = 0, 0 }()

	caddyMajor, caddyMinor = 2, 11
	site := string(renderCaddySite(ownSite(t, &proto.App{Name: "hangar", Domain: "hangar.example.com"}, 20003)))
	if !strings.Contains(site, "reverse_proxy 127.0.0.1:20003 {\n\t\tstream_close_delay 24h\n\t}") {
		t.Errorf("Caddy 2.11:\n%s", site)
	}
	caddyMajor, caddyMinor = 2, 6 // no stream_close_delay before 2.7
	if site := string(renderCaddySite(ownSite(t, &proto.App{Name: "x", Domain: "x.example.com"}, 1))); strings.Contains(site, "stream_close_delay") || !strings.Contains(site, "reverse_proxy 127.0.0.1:1\n") {
		t.Errorf("Caddy 2.6:\n%s", site)
	}
}

func TestCaddySiteAliases(t *testing.T) {
	caddyVersionOnce.Do(func() {})
	defer func() { caddyMajor, caddyMinor = 0, 0 }()
	caddyMajor, caddyMinor = 2, 11

	// without aliases the file is the same as before aliases existed, so
	// updating shipd rewrites no site
	want := "# managed by homebase: app relay (do not edit, rewritten on every deploy)\nrelay.example.com {\n\treverse_proxy 127.0.0.1:20001 {\n\t\tstream_close_delay 24h\n\t}\n}\n"
	if got := string(renderCaddySite(ownSite(t, &proto.App{Name: "relay", Domain: "relay.example.com"}, 20001))); got != want {
		t.Errorf("no aliases:\n%s", got)
	}
	got := string(renderCaddySite(ownSite(t, &proto.App{Name: "hegemon", Domain: "hegemon.example.com", Aliases: []string{"tower.example.com", "old.example.org"}}, 20001)))
	if !strings.Contains(got, "\nhegemon.example.com, tower.example.com, old.example.org {\n") || strings.Count(got, "reverse_proxy") != 1 {
		t.Errorf("aliases:\n%s", got)
	}
}

// ownSite is the only site of an app that shares nothing.
func ownSite(t *testing.T, a *proto.App, port int) site {
	t.Helper()
	a.Current = &proto.Release{HostPort: port}
	sites, err := planSites([]*proto.App{a})
	if err != nil || len(sites) != 1 {
		t.Fatalf("%v %v", sites, err)
	}
	return sites[0]
}
