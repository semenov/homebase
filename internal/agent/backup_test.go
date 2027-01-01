package agent

import (
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

func TestCleanBackupPaths(t *testing.T) {
	a := &proto.App{Name: "x", Volumes: []string{"/data", "/media"}}
	got, err := cleanBackupPaths(a, []string{"/media/", "/data/b", "/data/a/c", "/data/a", "/data/ab"})
	if want := []string{"/data/a", "/data/ab", "/data/b", "/media"}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, %v", got, err)
	}
	for _, bad := range []string{"/etc", "data", "/data/../etc", "/database"} {
		if _, err := cleanBackupPaths(a, []string{bad}); err == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// A copy of a database in use has what is still in the write-ahead log.
func TestCopySQLite(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "a [b]%20?#.db"), filepath.Join(dir, "copy.db")
	db, err := sql.Open("sqlite", sqliteURI(src, "_pragma=journal_mode(wal)"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("create table t(a); insert into t values (1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(src + "-wal"); err != nil || fi.Size() == 0 {
		t.Fatalf("no write-ahead log: %v", err)
	}
	if err := copySQLite(src, dst); err != nil {
		t.Fatal(err)
	}
	if err := checkSQLite(dst, false); err != nil {
		t.Fatal(err)
	}
	c, err := sql.Open("sqlite", sqliteURI(dst, "mode=ro&immutable=1"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var n int
	if err := c.QueryRow("select count(*) from t").Scan(&n); err != nil || n != 3 {
		t.Errorf("%d rows, %v", n, err)
	}
}

func TestScan(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sub/x.db", sqliteMagic+strings.Repeat("x", 1000))
	write("sub/x.db-wal", "wal")
	write("sub/notes-wal", "not a write-ahead log")
	write("plain", "p")
	write(uploadDir+"/1.part", "half")
	s := scan{dbs: map[string]bool{}}
	if err := s.walk(dir); err != nil {
		t.Fatal(err)
	}
	if s.files != 3 || !reflect.DeepEqual(s.dbs, map[string]bool{filepath.Join(dir, "sub/x.db"): true}) {
		t.Errorf("%d files, databases %v", s.files, s.dbs)
	}
	skipped := strings.Join(s.skip, "\n")
	if !strings.Contains(skipped, "x.db-wal") || !strings.Contains(skipped, uploadDir) || strings.Contains(skipped, "notes-wal") {
		t.Errorf("skipped %s", skipped)
	}
}

func TestBackupWarnings(t *testing.T) {
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	ago := func(h int) *time.Time { t := now.Add(-time.Duration(h) * time.Hour); return &t }
	a := &proto.App{Name: "x", Volumes: []string{"/data"}, BackupPaths: []string{"/data"}}
	copies := func(h int) map[string]proto.BackupCopied {
		return map[string]proto.BackupCopied{"mac": {Newest: map[string]time.Time{"x": *ago(h)}}}
	}
	for name, c := range map[string]struct {
		st   backupState
		want string
	}{
		"fine":              {backupState{EnabledAt: *ago(900), RanAt: *ago(8), Apps: map[string]*appBackups{"x": {Last: ago(8)}}, Copies: copies(8)}, ""},
		"new app":           {backupState{EnabledAt: *ago(900), RanAt: *ago(8)}, ""},
		"old backup":        {backupState{EnabledAt: *ago(900), RanAt: *ago(8), Apps: map[string]*appBackups{"x": {Last: ago(73)}}, Copies: copies(73)}, "3 days old"},
		"old copy":          {backupState{EnabledAt: *ago(900), RanAt: *ago(8), Apps: map[string]*appBackups{"x": {Last: ago(8)}}, Copies: copies(100)}, "copy on mac is from 4 days ago"},
		"never copied":      {backupState{EnabledAt: *ago(900), RanAt: *ago(8), Apps: map[string]*appBackups{"x": {Last: ago(8)}}}, "only on the server"},
		"timer is dead":     {backupState{EnabledAt: *ago(900), RanAt: *ago(99)}, "has not finished for 4 days"},
		"failed last night": {backupState{EnabledAt: *ago(900), RanAt: *ago(8), Apps: map[string]*appBackups{"x": {Last: ago(32), Error: "boom"}}, Copies: copies(32)}, "failed: boom"},
	} {
		got := strings.Join(c.st.status(a, now).Warnings, " | ")
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
	// a third copy doesn't pass for the Mac's, and is missed when it gets old
	st3 := func(h int) *proto.BackupStatus {
		c := copies(32)
		c["far"] = proto.BackupCopied{Offsite: true, Newest: map[string]time.Time{"x": *ago(h)}}
		st := backupState{EnabledAt: *ago(900), RanAt: *ago(8), Apps: map[string]*appBackups{"x": {Last: ago(8)}}, Copies: c}
		return st.status(a, now)
	}
	if s := st3(8); s.CopiedTo != "mac" || s.OffsiteOn != "far" || !s.Offsite.Equal(*ago(8)) || len(s.Warnings) != 0 {
		t.Errorf("third copy: %+v", s)
	}
	if s := st3(100); len(s.Warnings) != 1 || !strings.Contains(s.Warnings[0], "offsite copy on far is from 4 days ago") {
		t.Errorf("old third copy: %q", s.Warnings)
	}
	b := *a
	b.BackupPaths = nil
	st := backupState{EnabledAt: *ago(1), RanAt: *ago(1)}
	if w := st.status(&b, now).Warnings; len(w) != 1 || !strings.Contains(w[0], `backup = ["/data"]`) {
		t.Errorf("undecided: %q", w)
	}
}
