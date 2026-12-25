package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/detect"
	"github.com/semenov/homebase/internal/proto"
)

func TestServerShowsPostgres(t *testing.T) {
	var b strings.Builder
	u := &UI{w: &b}
	o := &serverOverview{Host: "srv", Server: proto.ServerInfo{
		Arch: "amd64", Proxy: "caddy", Docker: "29", MemTotal: 8 << 30, MemAvailable: 6 << 30,
		DiskTotal: 80 << 30, DiskFree: 60 << 30,
		Postgres: &proto.Resources{MemBytes: 49 << 20},
	}}
	serverLines(u, "srv", o)
	out := b.String()
	for _, want := range []string{"Postgres", "49.0 MB", "ship-postgres"} {
		if !strings.Contains(out, want) {
			t.Errorf("server output lacks %q:\n%s", want, out)
		}
	}
}

func TestMemStr(t *testing.T) {
	r := &proto.Resources{MemBytes: 90 << 20, MemLimitBytes: 256 << 20}
	if got, want := memStr(r), "90.0 MB/256.0 MB"; got != want {
		t.Errorf("memStr with limit = %q, want %q", got, want)
	}
	r.MemLimitBytes = 0
	if got, want := memStr(r), "90.0 MB"; got != want {
		t.Errorf("memStr without limit = %q, want %q", got, want)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"deploy":          "deploy",
		"ship/app:1":      "ship/app:1",
		"":                "''",
		"K=a b":           "'K=a b'",
		"it's":            `'it'"'"'s'`,
		"$(rm -rf /)":     "'$(rm -rf /)'",
		"GREETING=привет": "'GREETING=привет'",
	} {
		if got := shellQuote(in); got != want {
			t.Errorf("shellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestNameFromDir(t *testing.T) {
	for in, want := range map[string]string{
		"/x/My App":   "my-app",
		"/x/api_v2":   "api-v2",
		"/x/hello.io": "hello-io",
	} {
		if got, err := nameFromDir(in); err != nil || got != want {
			t.Errorf("nameFromDir(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := nameFromDir("/x/Проект"); err == nil {
		t.Error("a name without latin letters or digits should fail")
	}
}

func TestEject(t *testing.T) {
	t.Setenv("HOMEBASE_CONFIG", filepath.Join(t.TempDir(), "servers.yaml"))
	dir := writeTree(t, map[string]string{"index.html": "<h1>"})
	jsonOut = true
	defer func() { jsonOut = false }()
	c := ejectCmd()
	c.SetArgs([]string{dir})
	c.SetOut(os.Stderr)
	if err := c.Execute(); err != nil {
		t.Fatal(err)
	}
	df, _ := os.ReadFile(filepath.Join(dir, "Dockerfile"))
	ig, _ := os.ReadFile(filepath.Join(dir, ".dockerignore"))
	if !strings.Contains(string(df), "nginx:alpine") || string(ig) != detect.StaticIgnore {
		t.Fatalf("Dockerfile:\n%s\n.dockerignore:\n%s", df, ig)
	}
	plan, _ := detect.Build(dir, "", "")
	if plan.Stack != "dockerfile" || plan.Port != 80 {
		t.Errorf("after eject: %s:%d", plan.Stack, plan.Port)
	}
	if err := c.Execute(); err == nil {
		t.Error("second eject should refuse (nothing to eject)")
	}
}
