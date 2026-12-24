package agent

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func testApp(name, domain string, port int, paths ...string) *proto.App {
	return &proto.App{Name: name, Domain: domain, Paths: paths, Current: &proto.Release{HostPort: port}}
}

func planOf(t *testing.T, apps ...*proto.App) map[string]site {
	t.Helper()
	sites, err := planSites(apps)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]site{}
	for _, s := range sites {
		m[s.file] = s
	}
	return m
}

func TestCleanPaths(t *testing.T) {
	got, err := proto.CleanPaths([]string{"/v1/*", "/pair", "/V1/*", "/", "/.well-known/x.json", "/a/"})
	if err != nil || !slices.Equal(got, []string{"/v1/*", "/pair", "/", "/.well-known/x.json", "/a/"}) {
		t.Errorf("%v %v", got, err)
	}
	for _, p := range []string{"", "*", "/*", "v1/*", "/v1*", "/*/x", "/a b", "/a//b", "//", "//*", "/a/../b", "/a/..", "/{x}", "/a?b", "/a;b", "/%61", "/a\n"} {
		if got, err := proto.CleanPaths([]string{p}); err == nil && p != "/a\n" {
			t.Errorf("%q accepted: %v", p, got)
		}
	}
}

func TestSharedSite(t *testing.T) {
	caddyVersionOnce.Do(func() {})
	defer func() { caddyMajor, caddyMinor = 0, 0 }()
	caddyMajor, caddyMinor = 2, 11
	const d = "hegemon.example.com"
	relay := testApp("hegemon", d, 20001, "/v1/*", "/pair", "/signin", "/healthz")
	web := testApp("hegemon-site", d, 20002)

	both := planOf(t, web, relay)
	if len(both) != 1 {
		t.Fatalf("a shared domain is one site: %v", both)
	}
	want := `# managed by homebase: domain hegemon.example.com, split by path (do not edit, rewritten on every deploy)
hegemon.example.com {
	route {
		@hegemon_1 path /healthz /pair /signin /v1/*
		handle @hegemon_1 {
			reverse_proxy 127.0.0.1:20001 {
				stream_close_delay 24h
			}
		}
		# everything else: hegemon-site
		handle {
			reverse_proxy 127.0.0.1:20002 {
				stream_close_delay 24h
			}
		}
	}
}
`
	if got := string(renderCaddySite(both[sharedPrefix+d])); got != want {
		t.Errorf("got:\n%s", got)
	}
	// without the site, the paths stay and the rest is not found
	alone := string(renderCaddySite(planOf(t, relay)[sharedPrefix+d]))
	if !strings.Contains(alone, "path /healthz /pair /signin /v1/*") || !strings.Contains(alone, `respond "Not found" 404`) || strings.Contains(alone, "20002") {
		t.Errorf("relay alone:\n%s", alone)
	}
	// without the relay, the site has the whole domain, in its own file
	if m := planOf(t, web); len(m) != 1 || m["hegemon-site"].shared {
		t.Errorf("site alone: %v", m)
	}
	// aliases that aren't shared stay in the app's own file
	web.Aliases = []string{"www.example.com"}
	if m := planOf(t, web, relay); len(m) != 2 || !slices.Equal(m["hegemon-site"].names, []string{"www.example.com"}) {
		t.Errorf("own alias: %v", m)
	}
}

func TestMoreSpecificPathWins(t *testing.T) {
	const d = "x.example.com"
	s := planOf(t, testApp("a", d, 1, "/v1/*", "/v1/files/readme"), testApp("b", d, 2, "/v1/files/*"), testApp("c", d, 3))[sharedPrefix+d]
	var order []string
	for _, r := range s.routes {
		order = append(order, r.app.Name+strings.Join(r.paths, ","))
	}
	if want := []string{"a/v1/files/readme", "b/v1/files/*", "a/v1/*", "c"}; !slices.Equal(order, want) {
		t.Errorf("got %v, want %v", order, want)
	}
}

func TestDomainConflicts(t *testing.T) {
	const d = "x.example.com"
	for _, c := range []struct {
		a, b *proto.App
		want string
	}{
		{testApp("a", d, 1), testApp("b", d, 2), `x.example.com is the domain of app "a"`},
		{testApp("a", d, 1, "/v1/*", "/pair"), testApp("b", d, 2, "/Pair"), `x.example.com/Pair already goes to app "a"`},
		{testApp("a", d, 1, "/v1/*"), testApp("b", d, 2, "/v1/x"), ""},
		{testApp("a", d, 1, "/v1/*"), testApp("b", d, 2), ""},
	} {
		_, err := planSites([]*proto.App{c.a, c.b})
		if c.want == "" && err != nil || c.want != "" && (err == nil || err.Error() != c.want) {
			t.Errorf("%v + %v: %v, want %q", c.a.Paths, c.b.Paths, err, c.want)
		}
	}
}

func TestRemovedAppKeepsDomain(t *testing.T) {
	gone := &proto.App{Name: "site", Domain: "x.example.com"}
	if err := domainConflict(testApp("a", "x.example.com", 1), gone, "x.example.com"); err == nil || !strings.Contains(err.Error(), "kept its data") {
		t.Errorf("%v", err)
	}
	if err := domainConflict(testApp("a", "x.example.com", 1, "/v1/*"), gone, "x.example.com"); err != nil {
		t.Error(err)
	}
}

func TestNginxSites(t *testing.T) {
	cfg := &serverConfig{HTTPListen: []string{"80", "[::]:80"}, SSLListen: []string{"443 ssl"}, SSLOptions: []string{"include /x;"}}
	// an app of its own gets exactly the file it got before domains could be shared
	own := ownSite(t, &proto.App{Name: "app", Domain: "app.example.com", Aliases: []string{"old.example.com"}}, 20001)
	for file, cert := range map[string]string{"nginx-http.conf": "", "nginx-tls.conf": "app.example.com"} {
		want, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		if got := renderSite(cfg, own, cert); string(got) != string(want) {
			t.Errorf("%s differs:\n%s", file, got)
		}
	}
	const d = "x.example.com"
	conf := string(renderSite(cfg, planOf(t, testApp("a", d, 20001, "/v1/*", "/pair.html"))[sharedPrefix+d], ""))
	for _, want := range []string{"location = /pair.html {", "location ~ ^/v1/ {", "location ^~ /.well-known/acme-challenge/", "location / {\n        return 404;"} {
		if !strings.Contains(conf, want) {
			t.Errorf("no %q in:\n%s", want, conf)
		}
	}
}

// The files follow the records: a domain moves into a shared file and back,
// and files of apps that this is not about stay as they are.
func TestSiteChanges(t *testing.T) {
	dir := t.TempDir()
	path := func(f string) string { return filepath.Join(dir, f+".conf") }
	render := func(s site) []byte {
		out := s.file
		for _, r := range s.routes {
			out += " " + r.app.Name
		}
		return []byte(out)
	}
	apply := func(gone []string, apps ...*proto.App) []string {
		t.Helper()
		sites, err := planSites(apps)
		if err != nil {
			t.Fatal(err)
		}
		ch := siteChanges(sites, gone, path, render, func(a *proto.App) bool { return a.Name != "other" })
		if err := applyFiles(ch, func() error { return nil }); err != nil {
			t.Fatal(err)
		}
		files, _ := filepath.Glob(filepath.Join(dir, "*"))
		for i, f := range files {
			b, _ := os.ReadFile(f)
			files[i] = string(b)
		}
		return files
	}
	os.WriteFile(path("other"), []byte("untouched"), 0o644)
	const d = "x.example.com"
	other, whole := testApp("other", "o.example.com", 9), testApp("relay", d, 1)
	relay, web := testApp("relay", d, 2, "/v1/*"), testApp("web", d, 3)
	shared := sharedPrefix + d
	for i, step := range []struct {
		apps []*proto.App
		gone []string
		want []string
	}{
		{[]*proto.App{other, whole}, nil, []string{"untouched", "relay relay"}},
		{[]*proto.App{other, relay}, nil, []string{shared + " relay", "untouched"}},
		{[]*proto.App{other, relay, web}, nil, []string{shared + " relay web", "untouched"}},
		{[]*proto.App{other, relay}, []string{"web"}, []string{shared + " relay", "untouched"}},
		{[]*proto.App{other, relay, web}, nil, []string{shared + " relay web", "untouched"}},
		{[]*proto.App{other, web}, []string{"relay"}, []string{"untouched", "web web"}},
		{[]*proto.App{other}, []string{"web"}, []string{"untouched"}},
	} {
		if got := apply(step.gone, step.apps...); !slices.Equal(got, step.want) {
			t.Errorf("step %d: got %q, want %q", i, got, step.want)
		}
	}
}

func TestApplyFilesRestores(t *testing.T) {
	dir := t.TempDir()
	a, b, c := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")
	os.WriteFile(a, []byte("old a"), 0o644)
	os.WriteFile(b, []byte("old b"), 0o644)
	err := applyFiles(map[string][]byte{a: []byte("new a"), b: nil, c: []byte("new c")}, func() error { return errors.New("rejected") })
	ab, _ := os.ReadFile(a)
	bb, _ := os.ReadFile(b)
	if _, cerr := os.Stat(c); err == nil || string(ab) != "old a" || string(bb) != "old b" || !os.IsNotExist(cerr) {
		t.Errorf("err %v, a %q, b %q, c %v", err, ab, bb, cerr)
	}
}
