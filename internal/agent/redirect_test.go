package agent

import (
	"slices"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func TestSetRedirects(t *testing.T) {
	a := &proto.App{Name: "web", Domain: "example.com", Aliases: []string{"api.example.com", "www.example.com"}}
	if got := setRedirects(a, []string{"WWW.example.com.", "example.com", "unknown.com"}, true); !slices.Equal(got, []string{"www.example.com"}) {
		t.Errorf("changed %v", got)
	}
	if !redirects(a, "www.example.com") || redirects(a, "api.example.com") || redirects(a, "example.com") {
		t.Errorf("redirects: %v", a.Redirects)
	}
	if got := setRedirects(a, []string{"www.example.com"}, true); got != nil {
		t.Errorf("nothing to change, but %v", got)
	}
	if got := setRedirects(a, []string{"www.example.com"}, false); len(got) != 1 || len(a.Redirects) != 0 {
		t.Errorf("back to an alias: %v %v", got, a.Redirects)
	}
}

// What homebase.toml lists decides; a domain it doesn't mention stays what it is.
func TestRedirectSettings(t *testing.T) {
	useState(t)
	cfg := &serverConfig{Proxy: proxyCaddy}
	a := testApp("web", "example.com", 1)
	a.Aliases, a.Redirects = []string{"kept.com", "api.com"}, []string{"kept.com", "api.com"}
	s := settings{aliases: stringList{"api.com", "old.com"}, redirects: stringList{"www.example.com"}}
	if _, err := s.apply(cfg, a); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(a.Aliases, []string{"kept.com", "api.com", "old.com", "www.example.com"}) || !slices.Equal(a.Redirects, []string{"kept.com", "www.example.com"}) {
		t.Errorf("aliases %v, redirects %v", a.Aliases, a.Redirects)
	}
	// a redirect that becomes the domain, or is removed, leaves nothing behind
	if _, err := (&settings{domain: "www.example.com"}).apply(cfg, a); err != nil {
		t.Fatal(err)
	}
	a.Aliases = slices.DeleteFunc(a.Aliases, func(d string) bool { return d == "kept.com" })
	save(t, a)
	if a, _ = loadApp("web"); len(a.Redirects) != 0 {
		t.Errorf("left over: %v", a.Redirects)
	}
	if _, err := (&settings{public: "false", redirects: stringList{"x.com"}}).apply(cfg, a); code(err) != proto.CodeConfig {
		t.Errorf("a private app with a redirect: %v", err)
	}
	// other apps can't take the domain of a redirect
	a = testApp("web", "example.com", 1)
	a.Aliases, a.Redirects = []string{"old.com"}, []string{"old.com"}
	save(t, a)
	if err := checkDomainFree(testApp("other", "old.com", 2), "old.com"); err == nil {
		t.Error("the domain of a redirect was free")
	}
}

func TestCaddyRedirect(t *testing.T) {
	caddyVersionOnce.Do(func() {})
	defer func() { caddyMajor, caddyMinor = 0, 0 }()
	caddyMajor, caddyMinor = 2, 11
	web := testApp("web", "example.com", 20001)
	web.Aliases, web.Redirects, web.PasswordHash = []string{"api.example.com", "www.example.com"}, []string{"www.example.com"}, "hash"
	sites := planOf(t, web)
	if len(sites) != 2 || !slices.Equal(sites["web"].names, []string{"example.com", "api.example.com"}) {
		t.Fatalf("%+v", sites)
	}
	want := `# managed by homebase: domain www.example.com, a redirect (do not edit, rewritten on every deploy)
www.example.com {
	route {
		# everything else: web
		handle {
			redir https://example.com{uri} permanent
		}
	}
}
`
	if got := string(renderCaddySite(sites[sharedPrefix+"www.example.com"])); got != want {
		t.Errorf("got:\n%s", got)
	}

	// an old domain can go on serving the app that clients connect to, while
	// the website on it redirects
	relay, site := testApp("relay", "new.com", 1, "/v1/*"), testApp("site", "new.com", 2)
	relay.Aliases, site.Aliases, site.Redirects = []string{"old.com"}, []string{"old.com"}, []string{"old.com"}
	old := planOf(t, relay, site)[sharedPrefix+"old.com"]
	got := string(renderCaddySite(old))
	if !strings.Contains(got, "reverse_proxy 127.0.0.1:1 ") || !strings.Contains(got, "redir https://new.com{uri}") || strings.Contains(got, "127.0.0.1:2 ") || old.redirect() {
		t.Errorf("got:\n%s", got)
	}
}

func TestNginxRedirect(t *testing.T) {
	cfg := &serverConfig{HTTPListen: []string{"80"}, SSLListen: []string{"443 ssl"}}
	web := testApp("web", "example.com", 20001)
	web.Aliases, web.Redirects = []string{"www.example.com"}, []string{"www.example.com"}
	got := string(renderSite(cfg, planOf(t, web)[sharedPrefix+"www.example.com"], ""))
	if !strings.Contains(got, "location / {\n        return 301 http://example.com$request_uri;\n    }") || strings.Contains(got, "proxy_pass") || !strings.Contains(got, "acme-challenge") {
		t.Errorf("got:\n%s", got)
	}
}

func TestChecksOfRedirect(t *testing.T) {
	web := testApp("web", "example.com", 20001)
	web.HealthPath, web.Aliases, web.Redirects = "/up", []string{"www.example.com"}, []string{"www.example.com"}
	got := checksOf(t, &serverConfig{Proxy: proxyCaddy}, web)["web"]
	if len(got) != 2 || got[1].Target != "https://www.example.com/up" || !got[1].Alias {
		t.Errorf("%+v", got)
	}
	// the redirect alone says nothing about the app
	api := testApp("api", "example.com", 2, "/up")
	api.HealthPath = "/"
	if got = checksOf(t, &serverConfig{Proxy: proxyCaddy}, web, api)["web"]; len(got) != 2 || got[1].Target != "http://127.0.0.1:20001/up" {
		t.Errorf("%+v", got)
	}
}
