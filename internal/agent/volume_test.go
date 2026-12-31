package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

func TestVolumeFor(t *testing.T) {
	a := &proto.App{Name: "x", Volumes: []string{"/data", "/data/big", "/var/lib/x"}}
	for _, c := range [][3]string{
		{"/data", "/data", "."}, {"/data/", "/data", "."}, {"/data/a/b.db", "/data", "a/b.db"},
		{"/data/big/f", "/data/big", "f"}, {"/data/bigger", "/data", "bigger"}, {"/data/a/../b", "/data", "b"},
	} {
		v, rel, err := volumeFor(a, c[0])
		if err != nil || v != c[1] || rel != c[2] {
			t.Errorf("%s: %s %s %v", c[0], v, rel, err)
		}
	}
	for _, p := range []string{"data/x", "/etc/passwd", "/data/../etc/passwd", "/database", "/data/" + uploadDir, "/data/" + uploadDir + "/x", ""} {
		if v, rel, err := volumeFor(a, p); err == nil {
			t.Errorf("%q accepted as %s %s", p, v, rel)
		}
	}
}

func TestReadPlanRejectsEscapes(t *testing.T) {
	for _, s := range []string{`{"files":[{"rel":"../x"}]}`, `{"files":[{"rel":"/etc/x"}]}`, `{"files":[{"rel":"a/../../x"}]}`,
		`{"dest":"../x","files":[]}`, `{"dest":"a/b","files":[]}`, `{"files":[{"rel":"a","size":-1}]}`} {
		if _, err := readPlan(strings.NewReader(s)); err == nil {
			t.Errorf("accepted %s", s)
		}
	}
	if _, err := readPlan(strings.NewReader(`{"dest":"f.db","files":[{"rel":""},{"rel":"a/b"}]}`)); err != nil {
		t.Error(err)
	}
}

// The app controls its volume and shipd is root: a symlink in the volume must
// not lead it to the server's own files.
func TestSymlinksStayInTheVolume(t *testing.T) {
	outside, inside := t.TempDir(), t.TempDir()
	os.Symlink(outside, filepath.Join(inside, "link"))
	root, err := os.OpenRoot(inside)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := mkdirs(root, "link/sub", os.Getuid(), os.Getgid()); err == nil {
		t.Error("created a folder through the symlink")
	}
	os.WriteFile(filepath.Join(inside, "part"), []byte("x"), 0o600)
	if err := root.Rename("part", "link/f"); err == nil {
		t.Error("moved a file through the symlink")
	}
	if e, _ := os.ReadDir(outside); len(e) > 0 {
		t.Errorf("outside the volume: %v", e)
	}
	if err := mkdirs(root, "a/b", os.Getuid(), os.Getgid()); err != nil {
		t.Error(err)
	}
}

func TestPartIDFollowsTheFile(t *testing.T) {
	f := proto.PushFile{Size: 5, Mtime: time.Unix(100, 1)}
	g := f
	g.Mtime = time.Unix(100, 2)
	same := f
	if partID("a", f) != partID("a", same) || partID("a", f) == partID("b", f) || partID("a", f) == partID("a", g) {
		t.Error("a changed file must not continue an old upload")
	}
}
