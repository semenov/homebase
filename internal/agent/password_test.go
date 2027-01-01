package agent

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"github.com/semenov/homebase/internal/proto"
)

func TestHashPassword(t *testing.T) {
	useState(t)
	caddy, nginx := &serverConfig{Proxy: proxyCaddy}, &serverConfig{Proxy: proxyNginx}
	a := testApp("draft", "draft.example.com", 20001)
	if err := hashPassword(caddy, a); code(err) != proto.CodeEnvMissing || a.PasswordHash != "" {
		t.Fatalf("no password: %v, %q", err, a.PasswordHash)
	}
	set := func(pw string) {
		t.Helper()
		if _, err := changeEnv("draft", []string{proto.PasswordEnv + "=" + pw}, nil); err != nil {
			t.Fatal(err)
		}
	}
	hash := func(cfg *serverConfig) string {
		t.Helper()
		if err := hashPassword(cfg, a); err != nil {
			t.Fatal(err)
		}
		return a.PasswordHash
	}
	set("s3cret: ü")
	first := hash(caddy)
	if bcrypt.CompareHashAndPassword([]byte(first), []byte("s3cret: ü")) != nil {
		t.Errorf("%q is not its hash", first)
	}
	if hash(caddy) != first {
		t.Error("the same password got another hash: every restart would change the proxy's config")
	}
	if cost, _ := bcrypt.Cost([]byte(hash(nginx))); cost != bcrypt.MinCost {
		t.Errorf("cost %d for nginx, which hashes for every request", cost)
	}
	set("other")
	if bcrypt.CompareHashAndPassword([]byte(hash(caddy)), []byte("other")) != nil {
		t.Error("a new password is not used")
	}

	// a closed site must neither open by accident nor get stuck
	save(t, a)
	for name, change := range map[string]func() error{
		"unset": func() error { _, err := changeEnv("draft", nil, []string{proto.PasswordEnv}); return err },
		"empty": func() error { _, err := changeEnv("draft", []string{proto.PasswordEnv + "="}, nil); return err },
		"long": func() error {
			_, err := changeEnv("draft", []string{proto.PasswordEnv + "=" + strings.Repeat("x", 73)}, nil)
			return err
		},
	} {
		if err := change(); err == nil || strings.Contains(err.Error(), "xxx") {
			t.Errorf("%s: %v", name, err)
		}
	}
	a.PasswordHash = ""
	save(t, a)
	if _, err := changeEnv("draft", nil, []string{proto.PasswordEnv}); err != nil {
		t.Errorf("the site is open: %v", err)
	}
}

func TestPasswordSetting(t *testing.T) {
	useState(t)
	cfg := &serverConfig{Proxy: proxyCaddy, BaseDomain: "example.com"}
	a := testApp("draft", "draft.example.com", 20001)
	a.PasswordHash = "hash"
	if _, err := (&settings{}).apply(cfg, a); err != nil || a.PasswordHash != "hash" {
		t.Errorf("nothing said about it: %v %q", err, a.PasswordHash)
	}
	if _, err := (&settings{password: "true", public: "false"}).apply(cfg, a); code(err) != proto.CodeConfig {
		t.Errorf("private with a password: %v", err)
	}
	a = testApp("draft", "draft.example.com", 20001)
	a.PasswordHash = "hash"
	if _, err := (&settings{password: "false"}).apply(cfg, a); err != nil || a.PasswordHash != "" {
		t.Errorf("removed: %v %q", err, a.PasswordHash)
	}
}

func TestStatusHidesPasswordHash(t *testing.T) {
	useState(t)
	a := testApp("draft", "draft.example.com", 20001)
	a.Current, a.PasswordHash = nil, "hash"
	if st := appStatus(a, nil); !st.Password || st.PasswordHash != "" || a.PasswordHash != "hash" {
		t.Errorf("%+v", st)
	}
}

func TestCaddyPassword(t *testing.T) {
	caddyVersionOnce.Do(func() {})
	defer func() { caddyMajor, caddyMinor = 0, 0 }()
	caddyMajor, caddyMinor = 2, 11
	a := &proto.App{Name: "draft", Domain: "draft.example.com", PasswordHash: "$2a$10$hash"}
	want := `draft.example.com {
	basic_auth {
		guest $2a$10$hash
	}
	reverse_proxy 127.0.0.1:20001 {
		stream_close_delay 24h
		header_up -Authorization
	}
}
`
	if got := string(renderCaddySite(ownSite(t, a, 20001))); !strings.HasSuffix(got, want) {
		t.Errorf("got:\n%s", got)
	}
	caddyMajor, caddyMinor = 2, 6
	if got := string(renderCaddySite(ownSite(t, a, 20001))); !strings.Contains(got, "\tbasicauth {") || !strings.Contains(got, "20001 {\n\t\theader_up -Authorization\n\t}") {
		t.Errorf("Caddy 2.6:\n%s", got)
	}
	// on a shared domain only this app's paths are closed
	caddyMajor, caddyMinor = 2, 11
	const d = "x.example.com"
	api, site := testApp("api", d, 1, "/v1/*"), testApp("site", d, 2)
	site.PasswordHash = "$2a$10$hash"
	got := string(renderCaddySite(planOf(t, api, site)[sharedPrefix+d]))
	before, after, _ := strings.Cut(got, "# everything else: site")
	if strings.Contains(before, "basic_auth") || !strings.Contains(after, "basic_auth {\n\t\t\t\tguest $2a$10$hash") {
		t.Errorf("shared:\n%s", got)
	}
}

func TestNginxPassword(t *testing.T) {
	cfg := &serverConfig{HTTPListen: []string{"80"}, SSLListen: []string{"443 ssl"}}
	const d = "x.example.com"
	api, site := testApp("api", d, 1, "/v1/*"), testApp("site", d, 2)
	site.PasswordHash = "$2a$04$hash"
	sites := planOf(t, api, site)
	got := string(renderSite(cfg, sites[sharedPrefix+d], ""))
	api1, rest, _ := strings.Cut(got, "location / {")
	if strings.Contains(api1, "auth_basic") || !strings.Contains(rest, "auth_basic_user_file /etc/nginx/homebase-passwords/site;") || !strings.Contains(rest, `proxy_set_header Authorization "";`) {
		t.Errorf("got:\n%s", got)
	}

	nginxPasswords = t.TempDir()
	defer func() { nginxPasswords = "/etc/nginx/homebase-passwords" }()
	apply := func(names ...string) {
		t.Helper()
		changes := map[string][]byte{}
		list, err := planSites([]*proto.App{api, site})
		if err == nil {
			err = passwordChanges(changes, list, names)
		}
		if err == nil {
			err = applyFiles(changes, func() error { return nil })
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	apply("api", "site")
	if b, _ := os.ReadFile(passwordFile("site")); string(b) != "guest:$2a$04$hash\n" {
		t.Errorf("password file: %q", b)
	}
	site.PasswordHash = ""
	apply("api")
	if _, err := os.Stat(passwordFile("site")); err != nil {
		t.Error("another app's deploy removed the file")
	}
	apply("site")
	if files, _ := os.ReadDir(nginxPasswords); len(files) != 0 {
		t.Errorf("left over: %v", files)
	}
}

// A closed site answers 401 even when the app is down.
func TestChecksOfClosedSite(t *testing.T) {
	a := testApp("draft", "draft.example.com", 20001)
	a.HealthPath, a.PasswordHash, a.Aliases = "/up", "hash", []string{"old.example.com"}
	got := checksOf(t, &serverConfig{Proxy: proxyCaddy}, a)["draft"]
	if len(got) != 3 || got[0].Target != "https://draft.example.com/up" || got[2].Target != "http://127.0.0.1:20001/up" || got[2].From != proto.FromServer || got[2].Alias {
		t.Errorf("%+v", got)
	}
}
