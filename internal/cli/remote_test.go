package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/version"
)

// fakeCommands puts shell scripts in front of $PATH.
func fakeCommands(t *testing.T, scripts map[string]string) {
	t.Helper()
	dir := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestLoadImage(t *testing.T) {
	const endless = "exec cat /dev/zero"
	got := filepath.Join(t.TempDir(), "image")
	for _, c := range []struct {
		name, docker, ssh string
		code, message     string
	}{
		{"ok", "echo the image", "gzip -dc > " + got, "", ""},
		{"the connection drops", endless, "head -c 1000 >/dev/null; echo gone >&2; exit 255", proto.CodeSSH, "ssh connection failed"},
		{"no room on the server", endless, "head -c 1000 >/dev/null; echo no space left >&2; exit 1", proto.CodeUpload, "docker load on the server failed"},
		{"no such image", "echo no such image >&2; exit 1", "gzip -dc >/dev/null; exit 1", proto.CodeUpload, "docker save failed"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeCommands(t, map[string]string{"docker": c.docker, "ssh": c.ssh})
			done := make(chan error, 1)
			go func() { done <- (&Remote{Target: "test"}).LoadImage("x") }()
			var err error
			select {
			case err = <-done:
			case <-time.After(20 * time.Second):
				t.Fatal("it hangs")
			}
			if c.code == "" {
				if b, _ := os.ReadFile(got); err != nil || string(b) != "the image\n" {
					t.Fatalf("got %q, %v", b, err)
				}
				return
			}
			var e *proto.Error
			if !errors.As(err, &e) || e.Code != c.code || !strings.Contains(e.Message, c.message) || e.Logs == "" {
				t.Fatalf("got %#v", err)
			}
		})
	}
}

// fakeServer makes ssh run commands here, with shipd in a folder of the test.
func fakeServer(t *testing.T, own string) {
	t.Helper()
	oldPath, oldVersion := agentPath, version.Version
	agentPath, version.Version = filepath.Join(t.TempDir(), "shipd"), own
	t.Cleanup(func() { agentPath, version.Version = oldPath, oldVersion })
	fakeCommands(t, map[string]string{
		"ssh":       `for c; do :; done; exec sh -c "$c"`,
		"sudo":      `shift; exec "$@"`,
		"uname":     "echo x86_64",
		"sha256sum": `[ -f "$1" ] && shasum -a 256 "$1"`,
	})
}

func shipdSaying(s string) string { return "#!/bin/sh\necho '" + s + "'\n" }

func TestConnectKeepsNewerShipd(t *testing.T) {
	for _, c := range []struct {
		name, own, installed string // installed: what the server's shipd says; "-": there is none
		refused              bool
	}{
		{"none yet", "v0.15.0", "-", false},
		{"from before versions", "v0.15.0", "shipd", false},
		{"older", "v0.15.0", "shipd v0.14.9", false},
		{"other build of the same version", "v0.15.0", "shipd v0.15.0-dirty", false},
		{"newer", "v0.15.0", "shipd v0.16.0", true},
		{"newer, not released", "v0.15.0", "shipd v0.15.0-2-gce083ea", true},
		{"broken", "v0.15.0", "", false},
		{"own version unknown", "dev", "shipd v0.15.0", true},
		{"both unknown", "dev", "shipd ce083ea", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeServer(t, c.own)
			before := shipdSaying(c.installed)
			if c.installed != "-" {
				if err := os.WriteFile(agentPath, []byte(before), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			own := shipdSaying("shipd " + c.own + " mine")
			_, err := connect("test", func(string) ([]byte, error) { return []byte(own), nil })
			want := own
			if c.refused {
				want = before
				var e *proto.Error
				if !errors.As(err, &e) || e.Code != proto.CodeOutdated || e.Hint == "" {
					t.Fatalf("got %#v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if b, _ := os.ReadFile(agentPath); string(b) != want {
				t.Fatalf("the server has %q", b)
			}
			if left, _ := filepath.Glob(agentPath + ".new.*"); len(left) > 0 {
				t.Fatalf("left behind: %v", left)
			}
		})
	}
}

// Another Mac installs its shipd while this one uploads.
func TestInstallShipdLooksAgain(t *testing.T) {
	for _, c := range []struct {
		other   string
		refused bool
	}{{"shipd v0.16.0", true}, {"shipd v0.14.9", false}} {
		fakeServer(t, "v0.15.0")
		if err := os.WriteFile(agentPath, []byte(shipdSaying(c.other)), 0o755); err != nil {
			t.Fatal(err)
		}
		err := (&Remote{Target: "test"}).installShipd([]byte("mine"), "shipd")
		var e *proto.Error
		if refused := errors.As(err, &e) && e.Code == proto.CodeOutdated; refused != c.refused || !refused && err != nil {
			t.Fatalf("%s: got %v", c.other, err)
		}
		want := "mine"
		if c.refused {
			want = shipdSaying(c.other)
		}
		if b, _ := os.ReadFile(agentPath); string(b) != want {
			t.Fatalf("%s: the server has %q", c.other, b)
		}
	}
}
