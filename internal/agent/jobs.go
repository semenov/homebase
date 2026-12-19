package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/schedule"
)

// Jobs run through systemd: a timer per job starts `shipd job exec`, which runs
// the container and waits for it. systemd never starts a unit that is
// active, and exec also holds a lock and looks for a container left behind, so
// a job never runs twice at once. A deploy replaces neither the unit's process
// nor its container.
const (
	keepRuns          = 10
	defaultJobTimeout = 24 * time.Hour
	jobStopGrace      = 30 // seconds between SIGTERM and SIGKILL
)

func jobsDir(app string) string              { return filepath.Join(appDir(app), "jobs") }
func jobFile(app, job, suffix string) string { return filepath.Join(jobsDir(app), job+suffix) }

// jobUnit names a job's units. App and job names have no dots, so it is unique.
func jobUnit(app, job string) string { return "ship-job-" + app + "." + job }

func jobTimeout(j proto.Job) time.Duration {
	if d, err := time.ParseDuration(j.Timeout); err == nil && d > 0 {
		return d
	}
	return defaultJobTimeout
}

func checkJobs(jobs []proto.Job) error {
	seen := map[string]bool{}
	for _, j := range jobs {
		if !appNameRe.MatchString(j.Name) {
			return proto.Errf(proto.CodeConfig, "use lowercase letters, digits and dashes", "invalid job name %q", j.Name)
		}
		if seen[j.Name] {
			return proto.Errf(proto.CodeConfig, "", "two jobs are called %q", j.Name)
		}
		seen[j.Name] = true
		if strings.TrimSpace(j.Command) == "" {
			return proto.Errf(proto.CodeConfig, "", "job %q has no command", j.Name)
		}
		if j.Memory != "" && (!memoryRe.MatchString(j.Memory) || memoryBytes(j.Memory) < 6<<20) {
			return proto.Errf(proto.CodeConfig, `use a size like "256m" or "4g" (at least 6m)`, "job %q: invalid memory limit %q", j.Name, j.Memory)
		}
		if j.Timeout != "" {
			if d, err := time.ParseDuration(j.Timeout); err != nil || d < time.Second {
				return proto.Errf(proto.CodeConfig, `use a duration like "30m" or "4h"`, "job %q: invalid timeout %q", j.Name, j.Timeout)
			}
		}
		events, err := schedule.Calendar(j.Schedule, j.Timezone)
		if err != nil {
			return proto.Errf(proto.CodeConfig, `use e.g. schedule = "0 5 * * *" and timezone = "Europe/Belgrade"`, "job %q: %v", j.Name, err)
		}
		for _, e := range events { // also checks the server's time zone data
			if out, err := combined("systemd-analyze", "calendar", e); err != nil {
				return &proto.Error{Code: proto.CodeConfig, Message: fmt.Sprintf("job %q: the server does not accept the schedule", j.Name), Logs: tail(out, 5)}
			}
		}
	}
	return nil
}

func serviceUnit(app string, j proto.Job) string {
	return fmt.Sprintf(`# managed by homebase (do not edit, rewritten on deploy)
[Unit]
Description=homebase: job %s of %s
Requires=docker.service
After=docker.service

[Service]
Type=oneshot
ExecStart=/usr/local/bin/shipd job exec --app %s --job %s
KillMode=mixed
TimeoutStopSec=%d
`, j.Name, app, app, j.Name, jobStopGrace+30)
}

func timerUnit(app string, j proto.Job) (string, error) {
	events, err := schedule.Calendar(j.Schedule, j.Timezone)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`# managed by homebase (do not edit, rewritten on deploy)
[Unit]
Description=homebase: schedule of job %s of %s

[Timer]
OnCalendar=%s
AccuracySec=1s
Persistent=true

[Install]
WantedBy=timers.target
`, j.Name, app, strings.Join(events, "\nOnCalendar=")), nil
}

// syncJobs makes systemd's units match a.Jobs. A job that is running goes on,
// even if it was removed.
func syncJobs(a *proto.App) error {
	removeJobs(a.Name, a.Jobs)
	var start []string
	for _, j := range a.Jobs {
		unit := jobUnit(a.Name, j.Name)
		timer, err := timerUnit(a.Name, j)
		if err != nil {
			return err
		}
		if err := writeFileAtomic(filepath.Join(systemdDir, unit+".service"), []byte(serviceUnit(a.Name, j)), 0o644); err != nil {
			return err
		}
		path := filepath.Join(systemdDir, unit+".timer")
		if old, err := os.ReadFile(path); err == nil && string(old) == timer {
			if _, err := output("systemctl", "is-active", unit+".timer"); err == nil {
				continue
			}
		}
		if err := writeFileAtomic(path, []byte(timer), 0o644); err != nil {
			return err
		}
		start = append(start, unit+".timer")
	}
	if out, err := combined("systemctl", "daemon-reload"); err != nil {
		return errors.New(tail(out, 3))
	}
	for _, t := range start {
		// Without the stamp of its last run, a persistent timer counts from now.
		// With an old one, a new schedule could start the job right away.
		combined("systemctl", "stop", t)
		os.Remove("/var/lib/systemd/timers/stamp-" + t)
		if out, err := combined("systemctl", "enable", "--now", t); err != nil {
			return errors.New(tail(out, 3))
		}
	}
	return nil
}

// removeJobs drops the units of the app's jobs that are not in keep. It does
// not stop a running one.
func removeJobs(app string, keep []proto.Job) {
	timers, _ := filepath.Glob(filepath.Join(systemdDir, jobUnit(app, "*")+".timer"))
	for _, t := range timers {
		unit := strings.TrimSuffix(filepath.Base(t), ".timer")
		if slices.ContainsFunc(keep, func(j proto.Job) bool { return jobUnit(app, j.Name) == unit }) {
			continue
		}
		combined("systemctl", "disable", "--now", unit+".timer")
		combined("systemctl", "reset-failed", unit+".service")
		os.Remove(t)
		os.Remove(filepath.Join(systemdDir, unit+".service"))
		os.Remove("/var/lib/systemd/timers/stamp-" + unit + ".timer")
	}
	if len(timers) > 0 {
		combined("systemctl", "daemon-reload")
	}
}

func readRuns(app, job string) []proto.JobRun {
	var runs []proto.JobRun
	if b, err := os.ReadFile(jobFile(app, job, ".json")); err == nil {
		json.Unmarshal(b, &runs)
	}
	return runs
}

// saveRun adds or updates a run in the job's history, newest first, and drops
// the oldest ones with their logs.
func saveRun(app, job string, run proto.JobRun) error {
	runs := readRuns(app, job)
	if len(runs) > 0 && runs[0].ID == run.ID {
		runs[0] = run
	} else {
		runs = append([]proto.JobRun{run}, runs...)
	}
	for len(runs) > keepRuns {
		os.Remove(runLog(app, job, runs[len(runs)-1].ID))
		runs = runs[:len(runs)-1]
	}
	return writeJSON(jobFile(app, job, ".json"), runs)
}

func runLog(app, job, id string) string { return jobFile(app, job, "."+id+".log") }

// jobContainers lists the containers of a job, running or not.
func jobContainers(app, job string, all bool) []string {
	args := []string{"ps", "--format", "{{.Names}}", "--filter", "label=ship.job=" + app + "/" + job}
	if all {
		args = append(args, "-a")
	}
	out, _ := output("docker", args...)
	return strings.Fields(out)
}

func lockJob(app, job string) (func(), bool) {
	if err := os.MkdirAll(jobsDir(app), 0o700); err != nil {
		return nil, false
	}
	f, err := os.OpenFile(jobFile(app, job, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, false
	}
	return func() { f.Close() }, true
}

func jobRunning(app, job string) bool {
	if _, err := os.Stat(jobFile(app, job, ".lock")); err != nil {
		return false
	}
	unlock, ok := lockJob(app, job)
	if ok {
		unlock()
	}
	return !ok
}

// runningJob returns a job of a that is running, or "".
func runningJob(a *proto.App) string {
	for _, j := range a.Jobs {
		if jobRunning(a.Name, j.Name) {
			return j.Name
		}
	}
	return ""
}

func jobStatuses(a *proto.App, history int) []proto.JobStatus {
	var out []proto.JobStatus
	for _, j := range a.Jobs {
		st := proto.JobStatus{Job: j, Running: jobRunning(a.Name, j.Name)}
		runs := readRuns(a.Name, j.Name)
		if len(runs) > 0 {
			if runs[0].State == proto.RunRunning && !st.Running {
				// it may have ended between the two checks
				if runs = readRuns(a.Name, j.Name); runs[0].State == proto.RunRunning {
					runs[0].State = proto.RunInterrupted
				}
			}
			last := runs[0]
			st.Last = &last
		}
		st.Runs = runs[:min(history, len(runs))]
		st.Next = nextRun(jobUnit(a.Name, j.Name) + ".timer")
		out = append(out, st)
	}
	return out
}

// nextRun asks systemd when a timer fires next.
func nextRun(timer string) *time.Time {
	cmd := exec.Command("systemctl", "show", timer, "-p", "NextElapseUSecRealtime", "--value")
	cmd.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return parseNextRun(string(out))
}

func parseNextRun(s string) *time.Time {
	t, err := time.Parse("Mon 2006-01-02 15:04:05 UTC", strings.TrimSpace(s))
	if err != nil {
		return nil
	}
	return &t
}

func findJob(a *proto.App, name string) (*proto.Job, error) {
	var names []string
	for i, j := range a.Jobs {
		if j.Name == name {
			return &a.Jobs[i], nil
		}
		names = append(names, j.Name)
	}
	hint := "add a [[deploy.jobs]] table to homebase.toml and deploy"
	if len(names) > 0 {
		hint = "its jobs: " + strings.Join(names, ", ")
	}
	return nil, proto.Errf(proto.CodeUsage, hint, "app %q has no job %q", a.Name, name)
}

// job: shipd job list|start|stop|exec|logs --app X [--job Y]
func cmdJob(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: job list|start|stop|logs --app NAME [--job NAME]")
	}
	fs := newFlags("job " + args[0])
	app := fs.String("app", "", "")
	name := fs.String("job", "", "")
	if err := parse(fs, args[1:]); err != nil {
		return nil, err
	}
	a, err := loadApp(*app)
	if err != nil {
		return nil, err
	}
	list := func() any {
		return map[string]any{"app": a.Name, "jobs": append([]proto.JobStatus{}, jobStatuses(a, keepRuns)...)}
	}
	if args[0] == "list" {
		return list(), nil
	}
	j, err := findJob(a, *name)
	if err != nil {
		return nil, err
	}
	unit := jobUnit(a.Name, j.Name) + ".service"
	switch args[0] {
	case "start":
		if a.Current == nil {
			return nil, proto.Errf(proto.CodeNotFound, "run `homebase deploy` first", "app %q has no release", a.Name)
		}
		if jobRunning(a.Name, j.Name) {
			return nil, proto.Errf(proto.CodeLocked, "see it with `homebase job logs "+j.Name+"`, or stop it with `homebase job stop "+j.Name+"`", "job %q is already running", j.Name)
		}
		before := ""
		if runs := readRuns(a.Name, j.Name); len(runs) > 0 {
			before = runs[0].ID
		}
		if err := os.MkdirAll(jobsDir(a.Name), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(jobFile(a.Name, j.Name, ".manual"), nil, 0o600); err != nil {
			return nil, err
		}
		// systemd runs it, so it doesn't depend on this ssh session
		combined("systemctl", "reset-failed", unit)
		if out, err := combined("systemctl", "start", "--no-block", unit); err != nil {
			return nil, &proto.Error{Code: proto.CodeContainer, Message: "systemd did not start the job", Logs: tail(out, 5)}
		}
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			if runs := readRuns(a.Name, j.Name); len(runs) > 0 && runs[0].ID != before {
				return list(), nil
			}
		}
		out, _ := combined("systemctl", "status", "--no-pager", unit)
		return nil, &proto.Error{Code: proto.CodeContainer, Message: "the job did not start", Logs: tail(out, 15)}
	case "stop":
		if !jobRunning(a.Name, j.Name) {
			return nil, proto.Errf(proto.CodeUsage, "", "job %q is not running", j.Name)
		}
		if out, err := combined("systemctl", "stop", unit); err != nil {
			return nil, &proto.Error{Code: proto.CodeContainer, Message: "cannot stop the job", Logs: tail(out, 5)}
		}
		return list(), nil
	case "exec":
		return jobExec(a.Name, *j)
	}
	return nil, proto.Errf(proto.CodeUsage, "", "unknown job operation %q", args[0])
}

// jobExec runs a job to its end. systemd starts it.
func jobExec(app string, j proto.Job) (any, error) {
	unlock, ok := lockJob(app, j.Name)
	for try := 0; !ok && try < 20; try++ { // `status` takes the lock for a moment to look
		time.Sleep(100 * time.Millisecond)
		unlock, ok = lockJob(app, j.Name)
	}
	if !ok {
		return nil, proto.Errf(proto.CodeLocked, "", "job %q is already running", j.Name)
	}
	defer unlock()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)

	run := proto.JobRun{ID: time.Now().UTC().Format("20060102-150405"), State: proto.RunRunning, Trigger: "schedule", Started: time.Now().UTC()}
	if runs := readRuns(app, j.Name); len(runs) > 0 && runs[0].ID == run.ID {
		run.ID += "b"
	}
	if os.Remove(jobFile(app, j.Name, ".manual")) == nil {
		run.Trigger = "manual"
	}
	finish := func(state, msg string) (any, error) {
		now := time.Now().UTC()
		run.State, run.Error, run.Finished = state, msg, &now
		if err := saveRun(app, j.Name, run); err != nil {
			return nil, err
		}
		if state != proto.RunOK {
			return nil, proto.Errf(proto.CodeContainer, "", "job %s of %s: %s", j.Name, app, firstNonEmpty(msg, state))
		}
		return run, nil
	}

	// containers of a run whose shipd died: docker kept a running one going
	for _, c := range jobContainers(app, j.Name, false) {
		progress("Waiting for %s, which is still running", c)
		combined("docker", "wait", c)
	}
	if old := jobContainers(app, j.Name, true); len(old) > 0 {
		combined("docker", append([]string{"rm", "-f"}, old...)...)
	}
	if err := saveRun(app, j.Name, run); err != nil {
		return nil, err
	}

	container := "ship-" + app + "-job-" + j.Name + "-" + run.ID
	logFile := runLog(app, j.Name, run.ID)
	image, out, err := startJob(app, j, container, &run)
	if err != nil {
		combined("docker", "rm", "-f", container)
		os.WriteFile(logFile, []byte(out), 0o600)
		return finish(proto.RunFailed, "the container did not start: "+tail(strings.TrimSpace(out), 1))
	}
	saveRun(app, j.Name, run) // now with the release

	state := proto.RunOK
	done := make(chan struct{})
	go func() { waitExit(container); close(done) }()
	select {
	case <-done:
	case <-time.After(jobTimeout(j)):
		state = proto.RunTimeout
	case <-sig:
		state = proto.RunStopped
	}
	if state != proto.RunOK {
		combined("docker", "stop", "-t", strconv.Itoa(jobStopGrace), container)
	}
	msg := ""
	cs, err := inspectContainer(container)
	switch {
	case state == proto.RunTimeout:
		msg = "stopped after " + jobTimeout(j).String()
	case state == proto.RunStopped:
	case err != nil:
		state, msg = proto.RunInterrupted, "its container is gone"
	case cs.OOMKilled:
		state, msg = proto.RunOOM, "it ran out of memory"
	case cs.ExitCode != 0:
		state, msg = proto.RunFailed, fmt.Sprintf("exit code %d", cs.ExitCode)
	}
	if err == nil {
		run.ExitCode = cs.ExitCode
	}
	if f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600); err == nil {
		cmd := exec.Command("docker", "logs", "--timestamps", container)
		cmd.Stdout, cmd.Stderr = f, f
		cmd.Run()
		f.Close()
	}
	combined("docker", "rm", "-f", container)
	res, err := finish(state, msg)
	// a deploy during the run could not remove the image
	if a, e := loadApp(app); e == nil && !usesImage(a, image) {
		combined("docker", "rmi", image)
	}
	return res, err
}

func usesImage(a *proto.App, image string) bool {
	return a.Current != nil && a.Current.Image == image || a.Previous != nil && a.Previous.Image == image
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// startJob starts the job in the app's current image. It returns the image and
// docker's output.
func startJob(app string, j proto.Job, container string, run *proto.JobRun) (string, string, error) {
	var image, out string
	var err error
	// a deploy may replace the release and remove the image in between: look again
	for try := 0; try < 3; try++ {
		a, lerr := loadApp(app)
		if lerr != nil {
			return "", lerr.Error(), lerr
		}
		if a.Current == nil {
			return "", "the app has no release", errors.New("no release")
		}
		image, run.Release = a.Current.Image, a.Current.ID
		envFile, lerr := ensureEnvFile(app)
		if lerr != nil {
			return "", lerr.Error(), lerr
		}
		args := []string{"--label", "ship.app=" + app, "--label", "ship.job=" + app + "/" + j.Name,
			"--log-opt", "max-size=50m", "--log-opt", "max-file=2"}
		if j.Memory != "" {
			args = append(args, "--memory", j.Memory, "--memory-swap", j.Memory)
		}
		args = append(args, containerEnv(a, envFile, a.Current.ContainerPort)...)
		out, err = startContainer(container, "", append(slices.Clone(args), "--entrypoint", "sh", image, "-c", j.Command)...)
		if err != nil && strings.Contains(out, `"sh"`) && strings.Contains(out, "not found") {
			// no shell in the image (scratch, distroless): run the program itself
			combined("docker", "rm", "-f", container)
			words := strings.Fields(j.Command)
			out, err = startContainer(container, "", append(append(args, "--entrypoint", words[0], image), words[1:]...)...)
		}
		if err == nil || imageExists(image) {
			return image, out, err
		}
		combined("docker", "rm", "-f", container)
	}
	return image, out, err
}

// waitExit waits until a container has exited. `docker wait` fails when the
// docker daemon restarts (e.g. for an update), so it asks again.
func waitExit(container string) {
	for misses := 0; misses < 60; {
		combined("docker", "wait", container)
		st, err := inspectContainer(container)
		if err == nil && st.Status != "running" {
			return
		}
		if err != nil {
			misses++
		}
		time.Sleep(2 * time.Second)
	}
}

// jobLogs streams the output of a run: the running or last one, or --run.
func jobLogs(args []string) error {
	fs := newFlags("job logs")
	app := fs.String("app", "", "")
	name := fs.String("job", "", "")
	runID := fs.String("run", "", "")
	lines := fs.Int("n", 100, "")
	follow := fs.Bool("f", false, "")
	if err := parse(fs, args); err != nil {
		return err
	}
	a, err := loadApp(*app)
	if err != nil {
		return err
	}
	j, err := findJob(a, *name)
	if err != nil {
		return err
	}
	runs := readRuns(a.Name, j.Name)
	if len(runs) == 0 {
		return proto.Errf(proto.CodeUsage, "start it with `homebase job run "+j.Name+"`", "job %q has not run yet", j.Name)
	}
	id := runs[0].ID
	if *runID != "" {
		i := slices.IndexFunc(runs, func(r proto.JobRun) bool { return r.ID == *runID })
		if i < 0 {
			return proto.Errf(proto.CodeUsage, "see `homebase job` for the runs", "there is no run %q", *runID)
		}
		id = runs[i].ID
	}
	var cmd *exec.Cmd
	container := "ship-" + a.Name + "-job-" + j.Name + "-" + id
	if _, err := inspectContainer(container); err == nil {
		dargs := []string{"logs", "--timestamps", "--tail", strconv.Itoa(*lines)}
		if *follow {
			dargs = append(dargs, "-f")
		}
		cmd = exec.CommandContext(context.Background(), "docker", append(dargs, container)...)
	} else {
		if _, err := os.Stat(runLog(a.Name, j.Name, id)); err != nil {
			return proto.Errf(proto.CodeUsage, "", "run %s has no output", id)
		}
		cmd = exec.Command("tail", "-n", strconv.Itoa(*lines), runLog(a.Name, j.Name, id))
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stdout
	return cmd.Run()
}
