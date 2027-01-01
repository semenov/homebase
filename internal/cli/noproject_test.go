package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/config"
)

// Commands on the server work from any folder: with -a and -s they need neither
// homebase.toml nor [deploy] in it.
func TestServerCommandsOutsideProject(t *testing.T) {
	defer func(app, server string, prod, json bool) {
		flagApp, flagServer, flagProd, jsonOut = app, server, prod, json
	}(flagApp, flagServer, flagProd, jsonOut)
	fakeServer(t, "v0.15.0")
	calls := filepath.Join(t.TempDir(), "calls")
	// shipd notes what it is asked and refuses, so every command ends there
	shipd := `#!/bin/sh
[ "$1" = version ] && { echo "shipd v0.15.0"; exit; }
echo "$SSH_TARGET: $*" >> '` + calls + `'
echo '{"ok":false,"error":{"code":"test","message":"refused"}}'
exit 1
`
	oldBinary := shipdBinary
	shipdBinary = func(string) ([]byte, error) { return []byte(shipd), nil }
	defer func() { shipdBinary = oldBinary }()
	fakeCommands(t, map[string]string{
		// the machine with the third copy can't be reached
		"ssh": `for c; do case "$c" in root@third) exit 255;; root@*) SSH_TARGET=$c; export SSH_TARGET;; esac; done; exec sh -c "$c"`,
		// nothing may get at this Mac's own launch agents
		"launchctl": "exit 1",
	})
	stdout := os.Stdout
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	os.Stdout = null
	defer func() { os.Stdout = stdout }()

	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	commands := []struct {
		args  string
		app   bool // it is about one app: -a, and shipd gets the name
		shipd bool // it asks shipd
	}{
		{args: "backup", shipd: true},
		{args: "backup --all", shipd: true},
		{args: "backup ls", shipd: true},
		{args: "backup ls someapp", shipd: true},
		{args: "backup restore someapp --yes", shipd: true},
		{args: "backup test someapp", shipd: true},
		{args: "backup key", shipd: true},
		{args: "backup offsite"},
		{args: "backup offsite on root@third:/copies"},
		{args: "backup offsite off"},
		{args: "backup offsite fetch root@third:/copies"},
		{args: "checks", shipd: true},
		{args: "server", shipd: true},
		{args: "server status", shipd: true},
		{args: "status --prod", app: true, shipd: true},
		{args: "logs --prod", app: true, shipd: true},
		{args: "logs --previous", app: true, shipd: true},
		{args: "restart --prod", app: true, shipd: true},
		{args: "open --prod", app: true, shipd: true},
		{args: "releases", app: true, shipd: true},
		{args: "rollback", app: true, shipd: true},
		{args: "rename other", app: true, shipd: true},
		{args: "destroy --yes", app: true, shipd: true},
		{args: "run --prod -- true", app: true, shipd: true},
		{args: "env --prod", app: true, shipd: true},
		{args: "env set A=1 --prod", app: true, shipd: true},
		{args: "env unset A --prod", app: true, shipd: true},
		{args: "alias", app: true, shipd: true},
		{args: "alias add a.example.com", app: true, shipd: true},
		{args: "alias rm a.example.com", app: true, shipd: true},
		{args: "db add", app: true, shipd: true},
		{args: "db info", app: true, shipd: true},
		{args: "db backup", app: true, shipd: true},
		{args: "db restore " + file + " --yes", app: true, shipd: true},
		{args: "job", app: true, shipd: true},
		{args: "job run daily", app: true, shipd: true},
		{args: "job logs daily", app: true, shipd: true},
		{args: "job stop daily", app: true, shipd: true},
		{args: "volume", app: true, shipd: true},
		{args: "volume ls /data", app: true, shipd: true},
		{args: "volume push " + file + " /data/file", app: true, shipd: true},
		{args: "volume pull /data/file " + file + ".new", app: true, shipd: true},
	}
	for _, folder := range []struct {
		name  string
		files map[string]string
	}{
		{"no project", nil},
		{"no deploy", map[string]string{"homebase.toml": "name = \"dev\"\n"}},
	} {
		for _, from := range []string{"-s", "nowhere"} {
			for _, c := range commands {
				t.Run(folder.name+"/"+from+"/"+strings.ReplaceAll(c.args, file, "FILE"), func(t *testing.T) {
					home := t.TempDir()
					t.Setenv("HOME", home)
					t.Setenv("XDG_CONFIG_HOME", home)
					t.Setenv("HOMEBASE_CONFIG", filepath.Join(home, "homebase", "servers.yaml"))
					t.Setenv("HOMEBASE_BACKUPS", filepath.Join(home, "backups"))
					t.Setenv("HOMEBASE_SERVER", "")
					t.Setenv("SHIP_SERVER", "")
					t.Chdir(writeTree(t, folder.files))
					os.Remove(calls)

					args := []string{"--json"}
					if from == "-s" {
						args = append(args, "-s", "root@test")
					}
					if c.app {
						args = append(args, "-a", "someapp")
					}
					root := newRoot()
					root.SetArgs(append(args, strings.Fields(c.args)...))
					err := root.Execute()

					var e *Error
					noServer := errors.As(err, &e) && e.Message == "no server yet"
					if noServer != (from == "nowhere") {
						t.Fatalf("got %v", err)
					}
					b, _ := os.ReadFile(calls)
					if asked := strings.HasPrefix(string(b), "root@test: "); asked != (c.shipd && from != "nowhere") {
						t.Errorf("shipd got %q; error %v", b, err)
					} else if asked && c.app && !strings.Contains(string(b), "someapp") {
						t.Errorf("shipd doesn't get the app: %q", b)
					}
				})
			}
		}
	}
}

func TestResolveServer(t *testing.T) {
	defer func(s string) { flagServer = s }(flagServer)
	cfg := &config.Config{Remote: &config.Remote{Host: "added"}}
	for _, c := range []struct {
		flag, homebase, ship string
		cfg                  *config.Config
		d                    *config.Deploy
		want                 string
	}{
		{"flag", "homebase", "ship", cfg, &config.Deploy{Server: "project"}, "flag"},
		{"", "homebase", "ship", cfg, &config.Deploy{Server: "project"}, "project"},
		{"flag", "homebase", "ship", cfg, nil, "flag"},
		{"", "homebase", "ship", cfg, nil, "homebase"},
		{"", "", "ship", cfg, nil, "ship"},
		{"", "", "", cfg, nil, "added"},
		{"", "", "", &config.Config{}, nil, ""},
	} {
		flagServer = c.flag
		t.Setenv("HOMEBASE_SERVER", c.homebase)
		t.Setenv("SHIP_SERVER", c.ship)
		got, err := resolveServer(c.cfg, c.d)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("want %q, got %q, %v", c.want, got, err)
		}
	}
}
