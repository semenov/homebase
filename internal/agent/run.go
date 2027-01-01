package agent

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/semenov/homebase/internal/proto"
)

// A one-off command runs in a container of its own beside the app, in three
// steps, so that the program has stdin, stdout and stderr for itself:
// `shipd run create` checks everything and makes the container, `run attach`
// runs it, `run finish` tells how it ended and removes it. Unlike a job it
// belongs to the connection: when that ends, the command is stopped, rather
// than go on changing data with nobody watching.
const runLabel = "ship.run"

var (
	runIDRe = regexp.MustCompile(`^[a-z0-9]{6,32}$`)
	runWait = 2 * time.Second // for somebody who only looks at the lock
)

func runContainer(app, id string) string { return "ship-" + app + "-run-" + id }
func runsLock(app string) string         { return filepath.Join(appDir(app), "runs.lock") }

// enterRuns is held by every running one-off command, many at once. It fails
// while holdRuns is held.
func enterRuns(app string) (func(), error) { return lockRuns(app, tryRead) }

// holdRuns keeps one-off commands from starting, for somebody who moves the
// app's data. It fails while one runs.
func holdRuns(app string) (func(), error) {
	unlock, err := lockRuns(app, tryOnly)
	if err == errLocked {
		err = proto.Errf(proto.CodeLocked, "wait for it, or stop it with Ctrl-C where it was started", "a command of `homebase run` is running and may be using the app's data")
	}
	return unlock, err
}

func lockRuns(app string, how int) (func(), error) {
	for deadline := time.Now().Add(runWait); ; time.Sleep(50 * time.Millisecond) {
		unlock, err := lockFile(runsLock(app), how)
		if err != errLocked || time.Now().After(deadline) {
			return unlock, err
		}
	}
}

// run: shipd run create --app X --id ID [--memory M] [--tty] -- PROGRAM [ARG...]
//
//	shipd run finish --app X --id ID
func cmdRun(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: run create|attach|finish --app NAME --id ID")
	}
	fs := newFlags("run " + args[0])
	app := fs.String("app", "", "")
	id := fs.String("id", "", "chosen by the caller")
	memory := fs.String("memory", "", "")
	tty := fs.Bool("tty", false, "")
	if err := parse(fs, args[1:]); err != nil {
		return nil, err
	}
	if !runIDRe.MatchString(*id) {
		return nil, proto.Errf(proto.CodeUsage, "", "invalid --id %q", *id)
	}
	switch args[0] {
	case "create":
		return runCreate(*app, *id, *memory, *tty, fs.Args())
	case "finish":
		if err := checkAppName(*app); err != nil {
			return nil, err
		}
		return runFinish(*app, *id)
	}
	return nil, proto.Errf(proto.CodeUsage, "", "unknown run operation %q", args[0])
}

func runCreate(app, id, memory string, tty bool, command []string) (any, error) {
	if len(command) == 0 || command[0] == "" {
		return nil, proto.Errf(proto.CodeUsage, "", "no command given")
	}
	if memory != "" && !validMemory(memory) {
		return nil, proto.Errf(proto.CodeUsage, `use a size like "256m" or "1g" (at least 6m)`, "invalid memory limit %q", memory)
	}
	a, err := loadApp(app)
	if err != nil {
		return nil, err
	}
	// say it now: attach has no way to
	unlock, err := enterRuns(app)
	if err != nil {
		if err == errLocked {
			err = proto.Errf(proto.CodeLocked, "try again when it is done", "the data of %q is being moved or replaced", app)
		}
		return nil, err
	}
	defer unlock()
	pruneRuns(app)
	container := runContainer(app, id)
	// a deploy may replace the release and remove the image in between: look again
	for try := 0; ; try++ {
		if a.Current == nil {
			return nil, proto.Errf(proto.CodeNotFound, "run `homebase deploy` first", "app %q has no release", app)
		}
		envFile, err := ensureEnvFile(app)
		if err != nil {
			return nil, err
		}
		args := append(runFlags(a, memory, tty), containerEnv(a, envFile, a.Current.ContainerPort)...)
		args = append(args, "--entrypoint", command[0], a.Current.Image)
		out, err := createContainer(container, "", append(args, command[1:]...)...)
		if err == nil {
			return proto.RunStart{App: app, Release: a.Current.ID, Container: container}, nil
		}
		combined("docker", "rm", "-f", container)
		if try == 2 || imageExists(a.Current.Image) {
			return nil, &proto.Error{Code: proto.CodeContainer, Message: "cannot create a container for the command", Logs: tail(out, 10)}
		}
		if a, err = loadApp(app); err != nil {
			return nil, err
		}
	}
}

// runFlags are the docker flags that only a one-off command has. It gets no
// ports: the app has them. Its output isn't kept, it goes to who started it.
func runFlags(a *proto.App, memory string, tty bool) []string {
	args := []string{"-i", "--label", "ship.app=" + a.Name, "--label", runLabel + "=" + a.Name, "--log-driver", "none"}
	if tty {
		args = append(args, "-t")
	}
	if memory != "" {
		args = append(args, "--memory", memory, "--memory-swap", memory)
	}
	if hasDockerInit() {
		// a program that is process 1 ignores the signals it doesn't handle,
		// so Ctrl-C would do nothing
		args = append(args, "--init")
	}
	return args
}

// hasDockerInit looks where dockerd does. Some distributions leave it out.
func hasDockerInit() bool {
	for _, dir := range []string{"/usr/local/libexec/docker", "/usr/libexec/docker", "/usr/local/lib/docker", "/usr/lib/docker"} {
		if _, err := os.Stat(dir + "/docker-init"); err == nil {
			return true
		}
	}
	_, err := exec.LookPath("docker-init")
	return err == nil
}

// runAttach runs the command with this process's stdin, stdout and stderr and
// returns its exit code. If the connection ends first, it stops and removes it.
func runAttach(args []string) int {
	problem := func(err error) int {
		fmt.Fprintln(os.Stderr, "homebase:", err)
		return 1
	}
	fs := newFlags("run attach")
	app := fs.String("app", "", "")
	id := fs.String("id", "", "")
	if err := parse(fs, args); err != nil {
		return problem(err)
	}
	if !runIDRe.MatchString(*id) {
		return problem(errors.New("invalid --id"))
	}
	if _, err := loadApp(*app); err != nil {
		return problem(err)
	}
	unlock, err := enterRuns(*app)
	if err != nil {
		return problem(err)
	}
	defer unlock()
	container := runContainer(*app, *id)

	// SIGPIPE too: writing to a closed connection must not end this process
	gone := make(chan os.Signal, 4)
	signal.Notify(gone, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGPIPE)
	cmd := exec.Command("docker", "start", "-a", "-i", container)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		return problem(err)
	}
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	look := time.NewTicker(time.Second)
	defer look.Stop()
	for {
		select {
		case <-done:
			// docker's client also ends when it loses the terminal or the connection
			if !hungUp(1) && !hungUp(2) {
				return max(cmd.ProcessState.ExitCode(), 0)
			}
		case <-gone:
		case <-look.C:
			if !hungUp(1) && !hungUp(2) {
				continue
			}
		}
		stopRun(container)
		removeRun(*app, container)
		return 1
	}
}

// hungUp tells whether nobody reads any more what goes to a file descriptor.
func hungUp(fd int) bool {
	p := []unix.PollFd{{Fd: int32(fd)}}
	n, err := unix.Poll(p, 0)
	return err == nil && n > 0 && p[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
}

func stopRun(container string) {
	combined("docker", "stop", "-t", strconv.Itoa(jobStopGrace), container)
}

// runFinish tells how a command ended, and stops it first if it goes on without
// the connection it belongs to.
func runFinish(app, id string) (any, error) {
	container := runContainer(app, id)
	st, err := inspectContainer(container)
	if err != nil {
		return proto.RunResult{State: proto.RunInterrupted}, nil // attach has removed it
	}
	res := proto.RunResult{State: proto.RunOK}
	if st.Status == "running" {
		stopRun(container)
		res.State = proto.RunStopped
		if st, err = inspectContainer(container); err != nil {
			return res, nil
		}
	}
	res.ExitCode = st.ExitCode
	switch {
	case res.State == proto.RunStopped:
	case st.Status == "created" && st.ExitCode == 0:
		res.State = proto.RunInterrupted // attach did not start it
	case st.ExitCode != 0 && st.OOMKilled:
		res.State = proto.RunOOM
	case st.ExitCode != 0:
		res.State = proto.RunFailed
	}
	removeRun(app, container)
	return res, nil
}

// removeRun removes a command's container, and its image if a deploy in the
// meantime could not.
func removeRun(app, container string) {
	image, _ := output("docker", "inspect", "--format", "{{.Config.Image}}", container)
	combined("docker", "rm", "-f", container)
	if a, err := loadApp(app); err == nil && strings.TrimSpace(image) != "" && !listsImage(a, strings.TrimSpace(image)) {
		combined("docker", "rmi", strings.TrimSpace(image))
	}
}

// pruneRuns removes what is left of commands whose homebase was killed. A
// fresh one may still be waited for.
func pruneRuns(app string) {
	names, _ := output("docker", "ps", "-a", "--filter", "label="+runLabel+"="+app,
		"--filter", "status=created", "--filter", "status=exited", "--filter", "status=dead", "--format", "{{.Names}}")
	for _, c := range strings.Fields(names) {
		out, err := output("docker", "inspect", "--format", "{{.Created}} {{.State.FinishedAt}}", c)
		if err == nil && abandoned(out, time.Now()) {
			removeRun(app, c)
		}
	}
}

// abandoned tells from the times a container was created and ended whether an
// hour has passed since.
func abandoned(times string, now time.Time) bool {
	f := strings.Fields(times)
	for _, s := range f {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil || now.Sub(t) < time.Hour {
			return false
		}
	}
	return len(f) > 0
}
