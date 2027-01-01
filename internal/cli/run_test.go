package cli

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/proto"
)

func TestRunNeedsProd(t *testing.T) {
	defer func(p bool) { flagProd = p }(flagProd)
	// it must not get as far as looking for a server
	t.Setenv("HOMEBASE_CONFIG", "/nonexistent/x")
	fakeCommands(t, map[string]string{"ssh": "echo ssh was called >&2; exit 1"})
	for _, c := range []struct {
		args []string
		code string
		hint string
	}{
		{[]string{"run"}, CodeUsage, ""},
		{[]string{"run", "--prod"}, CodeUsage, ""},
		{[]string{"run", "npm", "run", "dev"}, proto.CodeConfirm, "homebase run --prod -- npm run dev"},
		// after the program everything is the program's, --prod too
		{[]string{"run", "x y", "--prod"}, proto.CodeConfirm, "homebase run --prod -- 'x y' --prod"},
	} {
		flagProd = false
		root := newRoot()
		root.SetArgs(c.args)
		var e *Error
		if err := root.Execute(); !errors.As(err, &e) || e.Code != c.code || !strings.Contains(e.Hint, c.hint) {
			t.Errorf("%q: %#v", c.args, err)
		}
	}
}

func TestRunArgs(t *testing.T) {
	c := runCmd()
	c.RunE = nil
	for _, in := range [][]string{{"--memory", "1g", "node", "-e", "1", "--", "-a"}, {"--memory", "1g", "--", "node", "-e", "1", "--", "-a"}} {
		if err := c.ParseFlags(in); err != nil {
			t.Fatal(err)
		}
		if got := c.Flags().Args(); !slices.Equal(got, []string{"node", "-e", "1", "--", "-a"}) {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestRunError(t *testing.T) {
	for _, c := range []struct {
		name        string
		res         proto.RunResult
		ssh         int
		interrupted bool
		code        string
		exit        int
	}{
		{name: "ok", res: proto.RunResult{State: proto.RunOK}},
		{name: "failed", res: proto.RunResult{State: proto.RunFailed, ExitCode: 3}, ssh: 3, code: proto.CodeRun, exit: 3},
		{name: "its own 255", res: proto.RunResult{State: proto.RunFailed, ExitCode: 255}, ssh: 255, code: proto.CodeRun, exit: 255},
		{name: "no such program", res: proto.RunResult{State: proto.RunFailed, ExitCode: 127}, ssh: 127, code: proto.CodeRun, exit: 127},
		{name: "memory", res: proto.RunResult{State: proto.RunOOM, ExitCode: 137}, ssh: 137, code: proto.CodeRun, exit: 137},
		{name: "ctrl-c", res: proto.RunResult{State: proto.RunStopped, ExitCode: 143}, ssh: 255, interrupted: true, code: proto.CodeRun, exit: 130},
		{name: "connection lost, still running", res: proto.RunResult{State: proto.RunStopped, ExitCode: 143}, ssh: 255, code: proto.CodeSSH},
		{name: "connection lost, stopped", res: proto.RunResult{State: proto.RunFailed, ExitCode: 143}, ssh: 255, code: proto.CodeSSH},
		{name: "connection lost, removed", res: proto.RunResult{State: proto.RunInterrupted}, ssh: 255, code: proto.CodeSSH},
		{name: "destroyed", res: proto.RunResult{State: proto.RunInterrupted}, ssh: 137, code: proto.CodeRun},
	} {
		e := runError(c.res, c.ssh, c.interrupted)
		if e == nil {
			e = &Error{}
		}
		if e.Code != c.code || e.ExitCode != c.exit {
			t.Errorf("%s: %+v", c.name, e)
		}
	}
}

func TestLastBytes(t *testing.T) {
	var l lastBytes
	l.Write([]byte("abc"))
	if l.String() != "abc" || l.cut {
		t.Error("short output")
	}
	for range 5 {
		l.Write(bytes.Repeat([]byte("x"), maxCaptured))
	}
	l.Write([]byte("end"))
	if s := l.String(); len(s) != maxCaptured || !strings.HasSuffix(s, "xend") || !l.cut {
		t.Errorf("%d bytes, cut: %v", len(s), l.cut)
	}
}
