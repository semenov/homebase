package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestShipTomlMoves(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ShipFile), []byte("name = \"api\"\nserver = \"root@x\"\nvolumes = [\"/data\"]\nport = 3000\n"), 0o644)
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || !p.FromShip || p.Name != "api" || p.Deploy.Server != "root@x" || p.Deploy.Port != 3000 || p.Port != 0 {
		t.Fatalf("got %+v / %+v", p, p.Deploy)
	}
	if FindProjectDir(filepath.Join(dir)) != dir {
		t.Error("ship.toml should mark a project")
	}
	p.Start = "npm run dev"
	if err := p.Save(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ShipFile)); !os.IsNotExist(err) {
		t.Error("ship.toml should be gone")
	}
	b, _ := os.ReadFile(filepath.Join(dir, ProjectFile))
	if !strings.Contains(string(b), "[deploy]") || !strings.Contains(string(b), `server = "root@x"`) {
		t.Fatalf("homebase.toml:\n%s", b)
	}
	p, _ = LoadProject(dir)
	if p.FromShip || p.Deploy.Volumes[0] != "/data" || p.Start != "npm run dev" {
		t.Fatalf("reloaded: %+v", p)
	}
}

func TestShipNameDiffers(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ProjectFile), []byte("name = \"web\"\n"), 0o644)
	os.WriteFile(filepath.Join(dir, ShipFile), []byte("name = \"web-prod\"\n"), 0o644)
	p, _ := LoadProject(dir)
	if p.Name != "web" || p.Deploy.Name != "web-prod" {
		t.Fatalf("got %+v / %+v", p, p.Deploy)
	}
}

func TestEmptyDeployIsDropped(t *testing.T) {
	dir := t.TempDir()
	p := &Project{Name: "x", Deploy: &Deploy{}}
	p.Save(dir)
	b, _ := os.ReadFile(filepath.Join(dir, ProjectFile))
	if strings.Contains(string(b), "[deploy]") {
		t.Fatalf("homebase.toml:\n%s", b)
	}
}

func TestJobsAndPublic(t *testing.T) {
	dir := t.TempDir()
	src := "name = \"films\"\n\n[deploy]\npublic = false\nvolumes = [\"/data\"]\n\n[[deploy.jobs]]\nname = \"daily\"\nschedule = \"0 5 * * *\"\n" +
		"timezone = \"Europe/Belgrade\"\ncommand = \"filmdb daily\"\nmemory = \"4g\"\ntimeout = \"4h\"\n"
	os.WriteFile(filepath.Join(dir, ProjectFile), []byte(src), 0o644)
	for range 2 { // as written by hand, and as saved by homebase
		p, err := LoadProject(dir)
		if err != nil {
			t.Fatal(err)
		}
		d := p.Deploy
		if d.Public == nil || *d.Public || len(d.Jobs) != 1 || d.Jobs[0].Command != "filmdb daily" || d.Jobs[0].Timezone != "Europe/Belgrade" ||
			d.Jobs[0].Memory != "4g" || d.Jobs[0].Timeout != "4h" {
			t.Fatalf("got %+v", d)
		}
		if err := p.Save(dir); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(dir, ProjectFile), []byte("[deploy]\nserver = \"root@x\"\n"), 0o644)
	p, _ := LoadProject(dir)
	if p.Deploy.Public != nil {
		t.Error("no `public` must stay undecided")
	}
	p.Save(dir)
	if b, _ := os.ReadFile(filepath.Join(dir, ProjectFile)); strings.Contains(string(b), "public") || strings.Contains(string(b), "jobs") {
		t.Errorf("homebase.toml:\n%s", b)
	}
}

// backup = [] (nothing) must not turn into no line (not decided).
func TestBackupRoundTrip(t *testing.T) {
	for _, want := range []*[]string{nil, {}, {"/data"}} {
		dir := t.TempDir()
		if err := (&Project{Name: "x", Deploy: &Deploy{Port: 1, Backup: want}}).Save(dir); err != nil {
			t.Fatal(err)
		}
		p, err := LoadProject(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := p.Deploy.Backup
		if (got == nil) != (want == nil) || got != nil && len(*got) != len(*want) {
			t.Errorf("wrote %v, read %v", want, got)
		}
	}
}

func TestPorts(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ProjectFile), []byte("name = \"x\"\n[deploy]\nports = [\"3478/udp\"]\nstop_first = true\n"), 0o644)
	p, err := LoadProject(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Save(dir); err != nil {
		t.Fatal(err)
	}
	if p, _ = LoadProject(dir); p.Deploy == nil || len(p.Deploy.Ports) != 1 || !p.Deploy.StopFirst {
		t.Fatalf("after saving: %+v", p.Deploy)
	}
	p = &Project{Name: "x", Deploy: &Deploy{Memory: "1g"}}
	p.Save(dir)
	if b, _ := os.ReadFile(filepath.Join(dir, ProjectFile)); strings.Contains(string(b), "ports") || strings.Contains(string(b), "stop_first") {
		t.Fatalf("settings nobody set were written:\n%s", b)
	}
}

// Every setting counts: one that empty() misses would vanish from
// homebase.toml when the file is saved.
func TestDeployEmpty(t *testing.T) {
	if d := (&Deploy{Volumes: []string{}, Ports: []string{}}); !d.empty() {
		t.Error("empty lists are not nothing")
	}
	typ := reflect.TypeFor[Deploy]()
	for i := range typ.NumField() {
		var d Deploy
		f := reflect.ValueOf(&d).Elem().Field(i)
		switch f.Kind() {
		case reflect.String:
			f.SetString("x")
		case reflect.Int:
			f.SetInt(1)
		case reflect.Bool:
			f.SetBool(true)
		case reflect.Slice:
			f.Set(reflect.MakeSlice(f.Type(), 1, 1))
		case reflect.Pointer:
			f.Set(reflect.New(f.Type().Elem())) // public = false
		default:
			t.Fatalf("%s: a new kind of setting, %s", typ.Field(i).Name, f.Kind())
		}
		if d.empty() {
			t.Errorf("%s is set, but it's empty", typ.Field(i).Name)
		}
	}
}

func TestSettingsWithoutProject(t *testing.T) {
	if d := (*Project)(nil).Settings(); d == nil || !d.empty() {
		t.Errorf("got %+v", d)
	}
}

func TestPassword(t *testing.T) {
	dir := t.TempDir()
	write := func(line string) (*Project, error) {
		os.WriteFile(filepath.Join(dir, ProjectFile), []byte("name = \"x\"\n[deploy]\nport = 1\n"+line+"\n"), 0o644)
		return LoadProject(dir)
	}
	p, err := write("password = true")
	if err != nil || !p.Deploy.Password {
		t.Fatalf("%v %+v", err, p)
	}
	p.Save(dir)
	if b, _ := os.ReadFile(filepath.Join(dir, ProjectFile)); !strings.Contains(string(b), "password = true") {
		t.Errorf("homebase.toml:\n%s", b)
	}
	if p, err = write(""); err != nil || p.Deploy.Password {
		t.Errorf("no line: %v", err)
	}
	p.Save(dir)
	if b, _ := os.ReadFile(filepath.Join(dir, ProjectFile)); strings.Contains(string(b), "password") {
		t.Errorf("homebase.toml:\n%s", b)
	}
	// the mistake to expect: it must say where the password goes, and not print it
	if _, err = write(`password = "hunter2"`); err == nil || !strings.Contains(err.Error(), "homebase env set SITE_PASSWORD --prod") || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("a password in the file: %v", err)
	}
}

func TestSetAliases(t *testing.T) {
	d := Deploy{Aliases: []string{"gone.com"}}
	all := []string{"a.com", "b.com"}
	d.SetAliases(all, []string{"b.com"})
	if !reflect.DeepEqual(d.Aliases, []string{"a.com"}) || !reflect.DeepEqual(d.Redirects, []string{"b.com"}) || all[1] != "b.com" {
		t.Errorf("%+v, %v", d, all)
	}
}
