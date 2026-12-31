package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

func TestGitSource(t *testing.T) {
	repo := t.TempDir()
	dir := filepath.Join(repo, "app")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(repo))
	if s := gitSource(dir); s != nil {
		t.Errorf("without a repository: %+v", s)
	}
	git := func(args ...string) {
		t.Helper()
		args = append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	write := func(path string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(path), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	if s := gitSource(dir); s != nil {
		t.Errorf("without a commit: %+v", s)
	}
	write("app/a")
	git("add", ".")
	git("commit", "-q", "-m", "Say \"hi\" to 'all'")
	s := gitSource(dir)
	if s == nil || len(s.Commit) != 40 || s.Subject != `Say "hi" to 'all'` || s.Dirty {
		t.Fatalf("%+v", s)
	}
	write("other") // not in the project's folder
	if s := gitSource(dir); s.Dirty {
		t.Error("changes elsewhere in the repository count")
	}
	write("app/b")
	if s := gitSource(dir); !s.Dirty || sourceText(s) != s.Commit[:7]+" + uncommitted changes" {
		t.Errorf("%+v", s)
	}
}

func TestReleaseLines(t *testing.T) {
	var b strings.Builder
	at := time.Now().Add(-2 * time.Hour)
	src := &proto.Source{Commit: "1234567890", Subject: "Fix it"}
	releaseLines(&UI{w: &b}, &proto.ReleaseList{App: "web", Releases: []proto.ReleaseInfo{
		{Release: proto.Release{ID: "4", Image: "A", DeployedAt: at, Kind: "rollback", RollbackOf: "2", By: "Ann on Mac", Source: src}, Current: true, HasLog: true},
		{Release: proto.Release{ID: "3", Image: "B", DeployedAt: at, Kind: "deploy"}, CanRollBack: true, HasLog: true},
		{Release: proto.Release{ID: "2", Image: "A", DeployedAt: at}},
		{Release: proto.Release{ID: "1", Image: "C", DeployedAt: at}},
	}}, "server")
	for _, want := range []string{"● 4  rolled back to 2 2h ago by Ann on Mac\n      1234567 Fix it\n", "○ 3  deployed 2h ago\n    ○ 2  deployed 2h ago\n    ○ 1  deployed 2h ago\n      its image is gone",
		"homebase rollback 3", "--release 3"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("no %q in\n%s", want, b.String())
		}
	}
}
