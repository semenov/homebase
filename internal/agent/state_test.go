package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

// useState gives a test its own folder for shipd's records.
func useState(t *testing.T) {
	old := stateDir
	setStateDir(t.TempDir())
	t.Cleanup(func() { setStateDir(old) })
}

func save(t *testing.T, a *proto.App) {
	t.Helper()
	if err := saveApp(a); err != nil {
		t.Fatal(err)
	}
}

func code(err error) string {
	var pe *proto.Error
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

func TestStateDir(t *testing.T) {
	// where the servers that are in use have it
	for got, want := range map[string]string{
		appsDir: "/var/lib/ship/apps", serverFile: "/var/lib/ship/server.json",
		pgAdminFile: "/var/lib/ship/postgres.json", backupsDir: "/var/lib/ship/backups",
		backupRepoDir: "/var/lib/ship/backup/repo", backupKeyFile: "/var/lib/ship/backup/key",
		backupStage: "/var/lib/ship/backup/stage", backupStateFile: "/var/lib/ship/backup/state.json",
		envPath("a"): "/var/lib/ship/apps/a/env", dbFile("a"): "/var/lib/ship/apps/a/db.json",
	} {
		if got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}

func TestLockApp(t *testing.T) {
	useState(t)
	if _, _, err := takeApp("nope"); code(err) != proto.CodeNotFound {
		t.Fatalf("an unknown app: %v", err)
	}
	if _, err := os.Stat(appDir("nope")); err == nil {
		t.Error("taking an unknown app made a folder for it")
	}
	save(t, &proto.App{Name: "web", Memory: "1g"})
	a, unlock, err := takeApp("web")
	if err != nil || a.Memory != "1g" {
		t.Fatal(a, err)
	}
	if _, _, err := takeApp("web"); code(err) != proto.CodeLocked {
		t.Errorf("a second operation: %v", err)
	}
	unlock()
	unlock2, err := lockApp("web")
	if err != nil {
		t.Fatal(err)
	}
	unlock() // must not release the other one's lock
	if _, err := lockApp("web"); code(err) != proto.CodeLocked {
		t.Errorf("the lock was lost: %v", err)
	}
	unlock2()
}

// Destroy and rename delete the lock's folder while others wait for it.
func TestLockDeletedFile(t *testing.T) {
	useState(t)
	path := appLock("web")
	unlock, err := lockFile(path, waitTurn)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan func())
	go func() {
		u, err := lockFile(path, waitTurn)
		if err != nil {
			t.Error(err)
		}
		got <- u
	}()
	time.Sleep(50 * time.Millisecond)
	os.RemoveAll(appDir("web"))
	unlock()
	defer (<-got)()
	if _, err := lockFile(path, tryOnly); err != errLocked {
		t.Errorf("two have the lock at once: %v", err)
	}
}

func TestJobRunning(t *testing.T) {
	useState(t)
	if jobRunning("web", "sync") {
		t.Error("a job that never ran is running")
	}
	unlock, ok := lockJob("web", "sync")
	if !ok || !jobRunning("web", "sync") {
		t.Fatal("not running")
	}
	unlock()
	var wrong atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				if jobRunning("web", "sync") {
					wrong.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := wrong.Load(); n > 0 {
		t.Errorf("those who looked at the same time took each other for the job %d times", n)
	}
}

func TestLoadOrNew(t *testing.T) {
	useState(t)
	a, isNew, err := loadOrNew("web")
	if err != nil || !isNew || a.Name != "web" || a.HealthPath != "/" {
		t.Fatal(a, isNew, err)
	}
	save(t, &proto.App{Name: "web", Memory: "1g"})
	if a, isNew, err = loadOrNew("web"); err != nil || isNew || a.Memory != "1g" {
		t.Fatal(a, isNew, err)
	}
	save(t, &proto.App{Name: "shop", VolumePrefix: "store"})
	if _, _, err = loadOrNew("store"); code(err) != proto.CodeConfig {
		t.Errorf("the name of another app's data: %v", err)
	}
	// a damaged record is not a new app
	broken := filepath.Join(appDir("web"), "app.json")
	os.WriteFile(broken, []byte("{"), 0o600)
	if _, _, err = loadOrNew("web"); err == nil {
		t.Error("a damaged record was taken for a new app")
	}
	if _, err := volumeApp("web", []string{"/data"}); err == nil {
		t.Error("an upload went on with a damaged record")
	}
	if b, _ := os.ReadFile(broken); string(b) != "{" {
		t.Errorf("the record was replaced: %s", b)
	}
	if apps, err := listApps(); err != nil || len(apps) != 1 {
		t.Errorf("listApps: %v %v", apps, err)
	}
	if _, err := readApps(); err == nil {
		t.Error("readApps left out a damaged record")
	}
	if apps, err := readApps("web"); err != nil || len(apps) != 1 {
		t.Errorf("readApps without it: %v %v", apps, err)
	}
}

func TestVolumeApp(t *testing.T) {
	useState(t)
	if _, err := volumeApp("web", nil); code(err) != proto.CodeConfig {
		t.Errorf("a new app without volumes: %v", err)
	}
	if _, err := volumeApp("web", []string{"/data"}); err != nil {
		t.Fatal(err)
	}
	a, err := loadApp("web")
	if err != nil || !a.Seeded || !reflect.DeepEqual(a.Volumes, []string{"/data"}) {
		t.Fatal(a, err)
	}
	a.Seeded, a.Current = false, &proto.Release{ID: "1"}
	save(t, a)
	if a, err = volumeApp("web", []string{"/data", "/more/"}); err != nil || a.Seeded || a.Current == nil || len(a.Volumes) != 2 {
		t.Errorf("%+v %v", a, err)
	}
}

func TestEnv(t *testing.T) {
	useState(t)
	if _, err := cmdEnv([]string{"list", "--app", "web"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(appDir("web")); err == nil {
		t.Error("looking at the env made a folder")
	}
	for _, bad := range []string{"A", "=1", "A B=1", "A=1\n2", "A=" + strings.Repeat("x", 64<<10)} {
		if _, err := changeEnv("web", []string{bad}, nil); code(err) != proto.CodeUsage {
			t.Errorf("%q: %v", bad, err)
		}
	}
	// changes at the same time, also next to a deploy, which has the app's lock
	unlock, _ := lockApp("web")
	defer unlock()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			if _, err := changeEnv("web", []string{fmt.Sprintf("K%d=%d=x", i, i)}, nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	env, order, err := readEnv(envPath("web"))
	if err != nil || len(env) != 40 || len(order) != 40 || env["K7"] != "7=x" {
		t.Fatalf("%d of 40 are left: %v %v", len(env), env, err)
	}
	if _, err := changeEnv("web", []string{"K7=new", "Z="}, order[1:]); err != nil {
		t.Fatal(err)
	}
	if _, err = changeEnv("web", []string{"B=2", "A=1", "B=3"}, []string{order[0], "Z", "nope"}); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(envPath("web"))
	if string(b) != "B=3\nA=1\n" {
		t.Errorf("%q", b)
	}
	res, err := cmdEnv([]string{"list", "--app", "web"})
	if want := (map[string]any{"app": "web", "env": map[string]string{"A": "***", "B": "***"}}); err != nil || !reflect.DeepEqual(res, want) {
		t.Errorf("%v %v", res, err)
	}
	if fi, _ := os.Stat(envPath("web")); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v", fi.Mode())
	}
	if _, err := changeEnv("web", []string{"MY KEY=secret"}, nil); err == nil || strings.Contains(err.Error(), "secret") {
		t.Errorf("%v", err)
	}
}

func TestMissingEnv(t *testing.T) {
	useState(t)
	// an app that was never deployed has none, and asking makes no folder
	if got, err := missingEnv("new", []string{"A", "B"}); err != nil || !reflect.DeepEqual(got, []string{"A", "B"}) {
		t.Errorf("%v %v", got, err)
	}
	if _, err := os.Stat(appDir("new")); err == nil {
		t.Error("looking at the env made a folder")
	}
	changeEnv("web", []string{"A=1", "EMPTY="}, nil)
	if got, err := missingEnv("web", []string{"C", "A", "EMPTY"}); err != nil || !reflect.DeepEqual(got, []string{"C", "EMPTY"}) {
		t.Errorf("%v %v", got, err)
	}
	if got, err := missingEnv("web", []string{"A"}); err != nil || got == nil || len(got) != 0 {
		t.Errorf("%v %v", got, err)
	}
}

func TestEnvFromStdin(t *testing.T) {
	useState(t)
	in := filepath.Join(t.TempDir(), "in")
	os.WriteFile(in, []byte("A=it's $HOME = \"x\"\x00B=\xff"), 0o600)
	f, _ := os.Open(in)
	defer f.Close()
	old := os.Stdin
	os.Stdin = f
	defer func() { os.Stdin = old }()
	if _, err := cmdEnv([]string{"set", "--app", "web", "--stdin"}); err != nil {
		t.Fatal(err)
	}
	env, _, _ := readEnv(envPath("web"))
	if want := (map[string]string{"A": "it's $HOME = \"x\"", "B": "\xff"}); !reflect.DeepEqual(env, want) {
		t.Errorf("%q", env)
	}
}

func TestInstallEnv(t *testing.T) {
	useState(t)
	u := &unpacked{stage: t.TempDir()}
	saved := "A=old\nDATABASE_URL=backup\nB=2\n"
	os.WriteFile(filepath.Join(u.stage, "env"), []byte(saved), 0o600)
	env := func() map[string]string { m, _, _ := readEnv(filepath.Join(u.stage, "env")); return m }
	if err := u.installEnv("new", env(), true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(envPath("new")); string(b) != saved {
		t.Errorf("%q", b)
	}
	changeEnv("web", []string{"DATABASE_URL=now", "A=new", "C=3"}, nil)
	if err := u.installEnv("web", env(), false); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(envPath("web")); string(b) != "A=old\nDATABASE_URL=now\nB=2\n" {
		t.Errorf("%q", b)
	}
}

func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "f")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			if err := writeFileAtomic(p, []byte(strings.Repeat(string(rune('a'+i)), 5000)), 0o644); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	b, _ := os.ReadFile(p)
	if len(b) != 5000 || strings.Trim(string(b), string(b[:1])) != "" {
		t.Error("two writers mixed their contents")
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", fi.Mode())
	}
	if e, _ := os.ReadDir(dir); len(e) != 1 {
		t.Errorf("left something behind: %v", e)
	}
	if err := writeFileAtomic(filepath.Join(dir, "no", "f"), nil, 0o600); err == nil {
		t.Error("wrote into a folder that is not there")
	}
}

func TestAppByID(t *testing.T) {
	useState(t)
	save(t, &proto.App{Name: "shop", VolumePrefix: "store"}) // renamed during the run
	save(t, &proto.App{Name: "web", Memory: "2g"})
	if a := appByID("store"); a == nil || a.Name != "shop" {
		t.Errorf("%+v", a)
	}
	if a := appByID("web"); a == nil || a.Memory != "2g" {
		t.Errorf("%+v", a)
	}
	if a := appByID("gone"); a != nil {
		t.Errorf("%+v", a)
	}
}

func TestBackupState(t *testing.T) {
	useState(t)
	if backupsEnabled() {
		t.Error("enabled")
	}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			updateBackupState(func(st *backupState) { st.app(&proto.App{Name: fmt.Sprint("a", i)}).Bytes = 1 })
		})
	}
	wg.Wait()
	if n := len(readBackupState().Apps); n != 20 {
		t.Errorf("%d of 20 changes are left", n)
	}
	unlock, err := lockBackups()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockBackups(); code(err) != proto.CodeLocked {
		t.Errorf("%v", err)
	}
	unlock()
}

func TestSettings(t *testing.T) {
	useState(t)
	cfg := &serverConfig{BaseDomain: "example.com"}
	a := &proto.App{Name: "web", HealthPath: "/"}
	s := settings{health: "/up", memory: "256M", stopFirst: "true", paths: `["/api/*"]`, backup: `["/data/db"]`,
		volumes: stringList{"/data"}, aliases: stringList{"WWW.example.com."}}
	if w, err := s.apply(cfg, a); err != nil || len(w) != 0 {
		t.Fatal(w, err)
	}
	want := proto.App{Name: "web", Domain: "web.example.com", Aliases: []string{"www.example.com"}, Paths: []string{"/api/*"},
		HealthPath: "/up", Memory: "256m", StopFirst: true, Volumes: []string{"/data"}, BackupPaths: []string{"/data/db"}}
	if !reflect.DeepEqual(*a, want) {
		t.Errorf("got  %+v\nwant %+v", *a, want)
	}
	// what isn't given stays
	if _, err := new(settings).apply(cfg, a); err != nil || !reflect.DeepEqual(*a, want) {
		t.Errorf("%+v %v", *a, err)
	}
	// "none", false and empty lists take it away
	a.Current = &proto.Release{}
	w, err := (&settings{memory: "none", stopFirst: "false", paths: "[]", backup: "[]", domain: "www.example.com"}).apply(cfg, a)
	if err != nil || a.Memory != "" || a.StopFirst || len(a.Paths) != 0 || a.BackupPaths == nil || len(a.BackupPaths) != 0 ||
		a.Domain != "www.example.com" || len(a.Aliases) != 0 || len(w) != 1 || !strings.Contains(w[0], "/data/db is no longer") {
		t.Errorf("%+v %v %v", *a, w, err)
	}
	if w, err = (&settings{public: "false", backup: "null"}).apply(cfg, a); err != nil || !a.Private || a.Domain != "" || a.BackupPaths != nil || len(w) != 1 {
		t.Errorf("%+v %v %v", *a, w, err)
	}
	for _, bad := range []settings{{memory: "1m"}, {memory: "much"}, {paths: "{"}, {ports: "1"}, {jobs: "x"}, {backup: "{}"},
		{domain: "x.example.com"}, {health: "tcp:x"}, {volumes: stringList{"data"}}, {backup: `["/etc"]`}} {
		b := *a
		if _, err := bad.apply(cfg, &b); code(err) == "" {
			t.Errorf("%+v was accepted: %v", bad, err)
		}
	}
	// a domain another app has
	save(t, &proto.App{Name: "other", Domain: "taken.example.com", Current: &proto.Release{}})
	if _, err := (&settings{domain: "taken.example.com"}).apply(cfg, &proto.App{Name: "new"}); code(err) != proto.CodeConfig {
		t.Errorf("%v", err)
	}
}

func TestParallel(t *testing.T) {
	var now, most atomic.Int32
	seen := make([]int, 50)
	parallel(len(seen), func(i int) {
		if n := now.Add(1); n > most.Load() {
			most.Store(n)
		}
		time.Sleep(time.Millisecond)
		seen[i]++
		now.Add(-1)
	})
	if slices.Contains(seen, 0) || most.Load() > 8 {
		t.Errorf("at most %d at once, %v", most.Load(), seen)
	}
	parallel(0, func(int) { t.Error("called") })
}

// fakeCommands puts shell scripts in front of the real programs.
func fakeCommands(t *testing.T, scripts map[string]string) {
	dir := t.TempDir()
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func TestVolumeAndDatabaseSizes(t *testing.T) {
	fakeCommands(t, map[string]string{
		"docker": `case "$*" in
*inspect*) echo "ship-web-data /disk/web"; echo "ship-shop-data /disk/shop dir"; echo "no such volume" >&2; exit 1;;
*psql*) cat >/dev/null; echo "web|100"; echo "shop|7";;
esac`,
		// a file was deleted while du counted
		"du": `printf '%s\t%s\n' "${#2}" "$2"; exit 1`,
	})
	if got, want := volumeSizes([]string{"ship-web-data", "ship-shop-data", "ship-gone-data"}),
		(map[string]int64{"ship-web-data": 9, "ship-shop-data": 14, "ship-gone-data": 0}); !reflect.DeepEqual(got, want) {
		t.Errorf("%v", got)
	}
	if got := databaseSizes([]string{"web", "shop"}); got["web"] != 100 || got["shop"] != 7 {
		t.Errorf("%v", got)
	}
	if _, err := mountpoint("ship-gone-data"); err == nil {
		t.Error("a volume that is not there has a folder")
	}
}

func TestInstallTimer(t *testing.T) {
	old := systemdDir
	systemdDir = t.TempDir()
	defer func() { systemdDir = old }()
	log := filepath.Join(t.TempDir(), "log")
	fakeCommands(t, map[string]string{"systemctl": "echo $1 >> " + log})
	calls := func() string {
		b, _ := os.ReadFile(log)
		os.Remove(log)
		return strings.Join(strings.Fields(string(b)), " ")
	}
	if err := installTimer("x", "service", "timer"); err != nil {
		t.Fatal(err)
	}
	if got := calls(); got != "is-active daemon-reload enable" {
		t.Error(got)
	}
	installTimer("x", "service", "timer")
	if got := calls(); got != "is-active" {
		t.Error("nothing changed, but", got)
	}
	installTimer("x", "service", "timer2")
	if got := calls(); got != "is-active daemon-reload enable" {
		t.Error(got)
	}
	if b, _ := os.ReadFile(filepath.Join(systemdDir, "x.timer")); string(b) != "timer2" {
		t.Errorf("%s", b)
	}
}
