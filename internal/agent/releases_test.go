package agent

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func rel(id, image, kind string) *proto.Release {
	return &proto.Release{ID: id, Image: image, Kind: kind}
}

func ids(list []*proto.Release) string {
	var s []string
	for _, r := range list {
		s = append(s, r.ID)
	}
	return strings.Join(s, " ")
}

func TestSetCurrent(t *testing.T) {
	a := &proto.App{Name: "web"}
	put := func(id, image, kind, history, previous string) {
		t.Helper()
		setCurrent(a, rel(id, image, kind))
		if got := ids(a.History); got != history || a.Current.ID != id {
			t.Errorf("after %s: history %q, want %q", id, got, history)
		}
		got := ""
		if a.Previous != nil {
			got = a.Previous.ID
		}
		if got != previous {
			t.Errorf("after %s: previous %q, want %q", id, got, previous)
		}
	}
	put("1", "A", "deploy", "", "")
	put("2", "A", "restart", "1", "")
	put("3", "B", "deploy", "2 1", "2")
	put("4", "A", "rollback", "3 2 1", "3")
	put("5", "B", "rollback", "4 3 2 1", "4") // a plain rollback goes to and fro
	put("6", "C", "deploy", "5 4 3 2 1", "5")
	put("7", "D", "deploy", "6 5 4 3 2 1", "6")
	put("8", "E", "deploy", "7 6 5 4 3 2 1", "7")
	put("9", "F", "deploy", "8 7 6 5", "8") // A is the sixth version
	for i := 10; i < 30; i++ {
		setCurrent(a, rel(fmt.Sprint(i), "F", "restart"))
	}
	if got := ids(a.History); got != "28 27 26 25 9 8 7 6 5" || a.Previous.ID != "8" {
		t.Errorf("after many restarts: %q, previous %s", got, a.Previous.ID)
	}
}

func TestTrimReleasesDropsRestartsOfDroppedVersions(t *testing.T) {
	var all []*proto.Release
	for i := range 6 {
		image := fmt.Sprint("v", i)
		all = append(all, rel(image+"r", image, "restart"), rel(image, image, "deploy"))
	}
	if got := ids(trimReleases(all)); got != "v0r v0 v1r v1 v2r v2 v3r v3 v4r v4" {
		t.Error(got)
	}
}

func TestReleasesOfOldRecord(t *testing.T) {
	var a proto.App
	old := `{"name":"web","current":{"id":"2","image":"B"},"previous":{"id":"1","image":"A"}}`
	if err := json.Unmarshal([]byte(old), &a); err != nil {
		t.Fatal(err)
	}
	if got := ids(allReleases(&a)); got != "2 1" {
		t.Error(got)
	}
	setCurrent(&a, rel("3", "B", "restart"))
	if got := ids(allReleases(&a)); got != "3 2 1" || a.Previous.ID != "1" {
		t.Error(got)
	}
	if !listsImage(&a, "A") || listsImage(&a, "C") {
		t.Error("listsImage")
	}
	if _, err := findRelease(&a, "9"); code(err) != proto.CodeNoRelease {
		t.Error(err)
	}
	if _, err := rollbackTarget(&a, "2"); code(err) != proto.CodeUsage { // the same version
		t.Error(err)
	}
	clearReleases(&a)
	if len(allReleases(&a)) != 0 {
		t.Error("not empty")
	}
	if _, err := rollbackTarget(&a, ""); code(err) != proto.CodeNoPrevious {
		t.Error(err)
	}
}

func TestReleaseRecord(t *testing.T) {
	r := proto.Release{ID: "1"}
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "commit") {
		t.Errorf("a release without a commit: %s", b)
	}
	r.Source = &proto.Source{Commit: "abc", Dirty: true}
	b, _ = json.Marshal(r)
	var back proto.Release
	if err := json.Unmarshal(b, &back); err != nil || back.Source == nil || *back.Source != *r.Source {
		t.Errorf("%s: %+v %v", b, back.Source, err)
	}
}

func TestPrintReleaseLog(t *testing.T) {
	useState(t)
	r := rel("1", "A", "deploy")
	if err := printReleaseLog(&bytes.Buffer{}, "web", r, 5); code(err) != proto.CodeNotFound {
		t.Fatalf("no log: %v", err)
	}
	if err := os.MkdirAll(releasesDir("web"), 0o700); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	long := strings.Repeat("x", 100_000)
	fmt.Fprintf(gz, "1\n2\n3\n%s\n5", long)
	gz.Close()
	if err := os.WriteFile(releaseLog("web", "1"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	for n, want := range map[int]string{0: "", 1: "5", 2: long + "\n5", 3: "3\n" + long + "\n5",
		5: "1\n2\n3\n" + long + "\n5", 99: "1\n2\n3\n" + long + "\n5", -1: "1\n2\n3\n" + long + "\n5"} {
		var got bytes.Buffer
		if err := printReleaseLog(&got, "web", r, n); err != nil || got.String() != want {
			t.Errorf("-n %d: %d bytes, want %d; %v", n, got.Len(), len(want), err)
		}
	}
}
