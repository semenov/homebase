package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/proto"
)

func TestRenameInProject(t *testing.T) {
	t.Setenv("HOMEBASE_CONFIG", filepath.Join(t.TempDir(), "servers.yaml"))
	write := func(content string) string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, config.ProjectFile), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	res := &proto.RenameResult{App: "hegemon", RenamedFrom: "tower", Domain: "hegemon.example.com", Aliases: []string{"tower.example.com"}}

	cases := []struct{ name, toml, wantName, wantDeployName, wantDomain string }{
		{"top-level name", "name = \"tower\"\n[deploy]\n  server = \"root@x\"\n  volumes = [\"/data\"]\n", "hegemon", "", ""},
		{"[deploy] name", "name = \"relay\"\n[deploy]\n  name = \"tower\"\n  server = \"root@x\"\n", "relay", "hegemon", ""},
		{"pinned domain", "name = \"tower\"\n[deploy]\n  domain = \"tower.example.com\"\n", "hegemon", "", "hegemon.example.com"},
	}
	for _, c := range cases {
		dir := write(c.toml)
		cfg, _ := config.Load()
		proj, _ := config.LoadProject(dir)
		file, _, err := renameInProject(cfg, proj, dir, "tower", res)
		if err != nil || file == "" {
			t.Fatalf("%s: file %q, err %v", c.name, file, err)
		}
		p, _ := config.LoadProject(dir)
		if p.Name != c.wantName || p.Deploy.Name != c.wantDeployName || p.Deploy.Domain != c.wantDomain ||
			!slices.Equal(p.Deploy.Aliases, []string{"tower.example.com"}) {
			t.Errorf("%s: got name %q, deploy %+v", c.name, p.Name, *p.Deploy)
		}
		if b, _ := os.ReadFile(file); !strings.Contains(string(b), `aliases = ["tower.example.com"]`) {
			t.Errorf("%s: file lacks the aliases:\n%s", c.name, b)
		}
	}

	// another app's project is left alone
	dir := write("name = \"other\"\n[deploy]\n  server = \"root@x\"\n")
	cfg, _ := config.Load()
	proj, _ := config.LoadProject(dir)
	if file, _, _ := renameInProject(cfg, proj, dir, "tower", res); file != "" {
		t.Errorf("changed another project's file")
	}
}
