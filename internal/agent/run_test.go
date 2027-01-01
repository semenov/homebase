package agent

import (
	"os"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

func TestRunLock(t *testing.T) {
	useState(t)
	defer func(d time.Duration) { runWait = d }(runWait)
	runWait = 0
	save(t, &proto.App{Name: "web"})
	one, err := enterRuns("web")
	if err != nil {
		t.Fatal(err)
	}
	two, err := enterRuns("web") // commands don't keep each other out
	if err != nil {
		t.Fatal(err)
	}
	one()
	if _, err := holdRuns("web"); code(err) != proto.CodeLocked {
		t.Fatalf("held while a command runs: %v", err)
	}
	two()
	release, err := holdRuns("web")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runCreate("web", "abcdef", "", false, []string{"ls"}); code(err) != proto.CodeLocked {
		t.Fatalf("started while the data is moved: %v", err)
	}
	release()
}

func TestRunRefuses(t *testing.T) {
	useState(t)
	save(t, &proto.App{Name: "web"}) // never deployed
	for name, c := range map[string]struct {
		args []string
		code string
	}{
		"no command":  {[]string{"create", "--app", "web", "--id", "abcdef"}, proto.CodeUsage},
		"no release":  {[]string{"create", "--app", "web", "--id", "abcdef", "--", "ls"}, proto.CodeNotFound},
		"unknown app": {[]string{"create", "--app", "nope", "--id", "abcdef", "--", "ls"}, proto.CodeNotFound},
		"memory":      {[]string{"create", "--app", "web", "--id", "abcdef", "--memory", "lots", "--", "ls"}, proto.CodeUsage},
		"id":          {[]string{"finish", "--app", "web", "--id", "../x"}, proto.CodeUsage},
		"app":         {[]string{"finish", "--app", "../x", "--id", "abcdef"}, proto.CodeConfig},
		"operation":   {[]string{"", "--app", "web", "--id", "abcdef"}, proto.CodeUsage},
	} {
		if _, err := cmdRun(c.args); code(err) != c.code {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := os.Stat(appDir("nope")); err == nil {
		t.Error("it made a folder for an unknown app")
	}
}

func TestRunFlags(t *testing.T) {
	a := &proto.App{Name: "web", Memory: "64m", Ports: []string{"8443/tcp"}}
	args := runFlags(a, "", false)
	for _, no := range []string{"-t", "-p", "--memory", "--restart", "ship.release"} {
		if slices.Contains(args, no) {
			t.Errorf("%s in %q", no, args)
		}
	}
	if args = runFlags(a, "1g", true); !slices.Contains(args, "-t") || !slices.Contains(args, "1g") {
		t.Errorf("%q", args)
	}
}

func TestAbandoned(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for times, want := range map[string]bool{
		"2027-01-01T10:00:00.123456789Z 0001-01-01T00:00:00Z": true, // never started
		"2027-01-01T11:30:00Z 0001-01-01T00:00:00Z":           false,
		"2026-12-30T10:00:00Z 2027-01-01T11:59:00Z":           false, // ran for long, its end is being read
		"2026-12-30T10:00:00Z 2026-12-31T11:59:00Z":           true,
		"": false, "x y": false,
	} {
		if got := abandoned(times, now); got != want {
			t.Errorf("%q: %v", times, got)
		}
	}
}

func TestHungUp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("poll reports it only on Linux, where shipd runs")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if hungUp(int(w.Fd())) {
		t.Error("the other end is open")
	}
	r.Close()
	if !hungUp(int(w.Fd())) {
		t.Error("the other end is closed")
	}
}
