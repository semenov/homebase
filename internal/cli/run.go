package cli

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"unsafe"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/proto"
)

func runCmd() *cobra.Command {
	var memory string
	c := &cobra.Command{
		Use:   "run --prod [--memory 1g] [--] PROGRAM [ARG...]",
		Short: "Run a program once on the server, with the deployed app's image, env and data",
		Long: `Runs a program once on the server, in a new container beside the running app: the image
of the current release, the app's env with its secrets, its volumes, Postgres and private
apps. The app itself goes on untouched. The program works with the REAL DATA, and nothing
undoes what it does, so this needs --prod; "homebase backup" before it is a good idea.

  homebase run --prod -- node scripts/fix-users.js --dry-run
  homebase run --prod -- sh -c 'ls -la "$DATA_DIR" | head'
  homebase run --prod -- python - < report.py > report.csv
  homebase run --prod sh                     a shell, in a terminal

PROGRAM is started as it is, without a shell and without the image's ENTRYPOINT; for
pipes, $VARIABLES or several commands use sh -c '...'. Options of homebase come before
PROGRAM, everything after it belongs to the program. Its input and output are those of
this command, and homebase ends with its exit code.

It is stopped when this command ends (Ctrl-C, a closed terminal) or the connection drops:
SIGTERM, 30 seconds later SIGKILL. What should run for hours on its own is better a job,
see "homebase job --help".`,
		Args: cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runOnce(args, memory) },
	}
	c.Flags().BoolVar(&flagProd, "prod", false, "required: run it on the server, with the deployed app's data")
	c.Flags().StringVar(&memory, "memory", "", `memory limit like "1g" (default: none; the app's own doesn't apply)`)
	c.Flags().SetInterspersed(false)
	return c
}

// maxCaptured is how much of a program's output goes into --json.
const maxCaptured = 4 << 20

type runReport struct {
	App       string   `json:"app"`
	Release   string   `json:"release"`
	Command   []string `json:"command"`
	ExitCode  int      `json:"exit_code"`
	Stdout    string   `json:"stdout"`
	Stderr    string   `json:"stderr"`
	Truncated bool     `json:"truncated,omitempty"` // the beginning is missing
}

func runOnce(command []string, memory string) error {
	if len(command) == 0 || command[0] == "" {
		return errf(CodeUsage, "homebase run --prod -- PROGRAM [ARG...]; see `homebase run --help`", "no command given")
	}
	if !flagProd {
		return errf(proto.CodeConfirm, "if that is what you want: homebase run --prod -- "+shellJoin(command),
			"this runs a program on the server, with the real data of the deployed app")
	}
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	tty := !jsonOut && isTerminal(os.Stdin) && isTerminal(os.Stdout)
	b := make([]byte, 6)
	rand.Read(b)
	id := hex.EncodeToString(b)
	create := []string{"run", "create", "--app", app, "--id", id, "--memory", memory}
	if tty {
		create = append(create, "--tty")
	}
	var start proto.RunStart
	if err := r.Agent(nil, &start, append(append(create, "--"), command...)...); err != nil {
		return err
	}
	step("Running %s beside %s on %s (release %s)", command[0], app, r.Target, start.Release)

	// Ctrl-C ends ssh too; homebase stays to see the program stopped
	stop := make(chan os.Signal, 2)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(stop)
	cmd := r.command(r.shipd("run", "attach", "--app", app, "--id", id))
	if tty {
		cmd = exec.Command("ssh", sshArgs(r.Target, "-t", r.shipd("run", "attach", "--app", app, "--id", id))...)
	}
	var stdout, stderr lastBytes
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if jsonOut {
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
	}
	interrupted := false
	err = cmd.Start()
	if err == nil {
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err = <-done:
		case <-stop:
			interrupted = true
			cmd.Process.Signal(syscall.SIGTERM)
			err = <-done
		}
	}
	select {
	case <-stop: // ssh got the same Ctrl-C and was faster
		interrupted = true
	default:
	}
	if interrupted {
		step("Stopping it on the server")
	}

	var res proto.RunResult
	if ferr := r.Agent(nil, &res, "run", "finish", "--app", app, "--id", id); ferr != nil {
		e := errf(proto.CodeSSH, "see what it has done before you run it again", "the connection was lost, so it is not known how the command ended; the server stops it if it still runs")
		e.Logs = ferr.Error()
		return e
	}
	logs := lastLines(strings.TrimSpace(strings.TrimRight(stderr.String(), "\n")+"\n"+stdout.String()), 40) // empty without --json
	if e := runError(res, sshExit(err), interrupted); e != nil {
		e.Logs = logs
		return e
	}
	if jsonOut {
		rep := runReport{App: app, Release: start.Release, Command: command, Stdout: stdout.String(), Stderr: stderr.String()}
		rep.Truncated = stdout.cut || stderr.cut
		emit(rep, nil)
	}
	return nil
}

// runError says what went wrong with a program, if anything did. ssh is the exit
// code of the connection it ran over: the program's, or 255 if the connection
// broke.
func runError(res proto.RunResult, ssh int, interrupted bool) *Error {
	const undo = "what it did until then stays done"
	switch {
	case interrupted:
		e := errf(proto.CodeRun, undo, "interrupted, the command is stopped")
		e.ExitCode = 130
		return e
	case res.State == proto.RunStopped, res.State == proto.RunInterrupted && ssh == 255, ssh == 255 && res.ExitCode != 255:
		return errf(proto.CodeSSH, undo+"; check it before you run the command again", "the connection ended before the command did, so the server stopped it")
	case res.State == proto.RunInterrupted:
		return errf(proto.CodeRun, "", "the command did not start, or its container was removed while it ran")
	case res.State == proto.RunOK:
		return nil
	}
	e := errf(proto.CodeRun, "", "the command ended with exit code %d", res.ExitCode)
	e.ExitCode = res.ExitCode
	switch {
	case res.State == proto.RunOOM:
		e.Message = "the command ran out of memory"
		e.Hint = "--memory sets its limit; without one, the server's memory is the limit"
	case res.ExitCode == 126 || res.ExitCode == 127:
		e.Hint = "if the image has no such program: it is started without a shell, so pass its arguments separately, or use sh -c '...'"
	}
	return e
}

// sshExit is the exit code of a command, 255 if it had none.
func sshExit(err error) int {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		return ee.ExitCode()
	}
	return 255
}

// isTerminal is stricter than ModeCharDevice, which /dev/null has, too.
func isTerminal(f *os.File) bool {
	var ws struct{ rows, cols, x, y uint16 }
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), uintptr(syscall.TIOCGWINSZ), uintptr(unsafe.Pointer(&ws)))
	return err == 0
}

// lastBytes keeps the end of what is written to it.
type lastBytes struct {
	b   []byte
	cut bool
}

func (l *lastBytes) Write(p []byte) (int, error) {
	l.b = append(l.b, p...)
	if len(l.b) > 2*maxCaptured {
		l.b = append([]byte(nil), l.b[len(l.b)-maxCaptured:]...)
		l.cut = true
	}
	return len(p), nil
}

func (l *lastBytes) String() string {
	if len(l.b) > maxCaptured {
		l.b, l.cut = l.b[len(l.b)-maxCaptured:], true
	}
	return string(l.b)
}
