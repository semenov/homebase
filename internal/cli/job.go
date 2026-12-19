package cli

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/proto"
)

func jobCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "job",
		Short: "The deployed app's scheduled jobs: results, run, logs, stop",
		Long: `Jobs are commands that run on a schedule on the server. They are listed in
homebase.toml, and a deploy puts the list into effect:

  [[deploy.jobs]]
  name = "daily"
  schedule = "0 5 * * *"            # minute hour day month weekday
  timezone = "Europe/Belgrade"      # default UTC
  command = "npm run daily"
  memory = "4g"                     # optional; the app's own limit doesn't apply
  timeout = "4h"                    # default 24h

Each run gets its own container with the current release's image and the app's env and
volumes. A job never runs twice at once: if it is still running when it is due, that run
is skipped. Deploys, restarts and rollbacks don't touch a running job; the next run uses
the new release. A run missed while the server was down starts when it is back.

  homebase job                 schedule and results of the last runs
  homebase job run NAME        run it now, on the server (--wait for the result)
  homebase job logs NAME [-f]  output of the running or last run (--run ID for another)
  homebase job stop NAME       stop it`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runJobList() },
	}
	ls := &cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "Schedule and results of the last runs", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runJobList() }}

	var wait bool
	run := &cobra.Command{Use: "run NAME", Short: "Run a job now", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runJob(args[0], wait) }}
	run.Flags().BoolVar(&wait, "wait", false, "wait until it is done, and fail if it fails")

	var lines int
	var follow bool
	var id string
	logs := &cobra.Command{Use: "logs NAME", Short: "Output of the running or last run", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, app, err := prodTarget()
			if err != nil {
				return err
			}
			a := []string{"job", "logs", "--app", app, "--job", args[0], "-n", strconv.Itoa(lines)}
			if follow {
				a = append(a, "-f")
			}
			if id != "" {
				a = append(a, "--run", id)
			}
			return r.StreamLogs(a...)
		}}
	logs.Flags().IntVarP(&lines, "lines", "n", 100, "how many lines")
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "follow the output until the run ends")
	logs.Flags().StringVar(&id, "run", "", "a run's ID, from `homebase job`")

	stop := &cobra.Command{Use: "stop NAME", Short: "Stop a running job", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, app, err := prodTarget()
			if err != nil {
				return err
			}
			j, err := jobAction(r, app, "stop", args[0])
			if err != nil {
				return err
			}
			emit(j, func(u *UI) { u.Off("Stopped %s", j.Name) })
			return nil
		}}
	c.AddCommand(ls, run, logs, stop)
	return c
}

type jobList struct {
	App  string            `json:"app"`
	Jobs []proto.JobStatus `json:"jobs"`
}

func (l *jobList) find(name string) *proto.JobStatus {
	for i := range l.Jobs {
		if l.Jobs[i].Name == name {
			return &l.Jobs[i]
		}
	}
	return nil
}

func jobAction(r *Remote, app, op, name string) (*proto.JobStatus, error) {
	var l jobList
	if err := r.Agent(nil, &l, "job", op, "--app", app, "--job", name); err != nil {
		return nil, err
	}
	j := l.find(name)
	if j == nil || j.Last == nil {
		return nil, errf(CodeInternal, "", "the server did not report the run")
	}
	return j, nil
}

func runJobList() error {
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	var l jobList
	if err := r.Agent(nil, &l, "job", "list", "--app", app); err != nil {
		return err
	}
	emit(l, func(u *UI) {
		u.Head("JOBS  " + u.p.dim(app+" on "+r.Target))
		if len(l.Jobs) == 0 {
			u.Line("    " + u.p.dim("none: add a [[deploy.jobs]] table to homebase.toml and deploy"))
			return
		}
		for i, j := range l.Jobs {
			if i > 0 {
				u.Line("")
			}
			mark := u.p.dim("○")
			switch {
			case j.Running:
				mark = u.p.blue("▶")
			case j.Last != nil && jobFailed(j.Last.State):
				mark = u.p.red("✗")
			case j.Last != nil:
				mark = u.p.green("●")
			}
			u.Line("    " + mark + " " + u.p.bold(j.Name) + "  " + u.p.blue(j.Command))
			when := j.Schedule + " " + firstNonEmpty(j.Timezone, "UTC")
			if j.Next != nil {
				when += " · next " + j.Next.Local().Format("Mon 2 Jan 15:04")
			}
			u.Line("      " + u.p.dim(when))
			for _, run := range j.Runs {
				u.Line("      " + run.ID + "  " + u.p.dim(runText(&run)+" · "+run.Trigger))
			}
			if len(j.Runs) == 0 {
				u.Line("      " + u.p.dim("has not run yet"))
			}
		}
	})
	return nil
}

func runJob(name string, wait bool) error {
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	j, err := jobAction(r, app, "start", name)
	if err != nil {
		return err
	}
	if !wait {
		emit(j, func(u *UI) {
			u.OK("%s is running", name)
			u.KV("Run", j.Last.ID)
			u.Hint("It doesn't depend on this terminal. Its output:", "homebase job logs "+name)
		})
		return nil
	}
	id := j.Last.ID
	step("Running %s (%s); it goes on if you stop waiting", name, id)
	s := spin(name + " is running")
	defer s.Stop()
	for misses := 0; ; time.Sleep(2 * time.Second) {
		var l jobList
		if err := r.Agent(nil, &l, "job", "list", "--app", app); err != nil {
			var e *Error
			if misses++; errors.As(err, &e) && e.Code == proto.CodeSSH && misses < 30 {
				continue // the connection dropped; the job goes on
			}
			return err
		}
		misses = 0
		j := l.find(name)
		if j == nil {
			return errf(CodeInternal, "", "job %q is gone", name)
		}
		for _, run := range j.Runs {
			if run.ID != id || run.State == proto.RunRunning {
				continue
			}
			s.Stop()
			if jobFailed(run.State) || run.State == proto.RunStopped {
				logs, _ := r.command(r.sudo + agentPath + " " + shellJoin([]string{"job", "logs", "--app", app, "--job", name, "--run", id, "-n", "40"})).Output()
				return &Error{Code: proto.CodeJob, Message: "job " + name + ": " + runText(&run), Logs: string(logs)}
			}
			emit(run, func(u *UI) {
				u.OK("%s is done", name)
				u.KV("Run", run.ID+u.p.dim(" · "+runText(&run)))
				u.Hint("Its output:", "homebase job logs "+name)
			})
			return nil
		}
	}
}

// jobFailed tells whether a run's state needs attention.
func jobFailed(state string) bool {
	switch state {
	case proto.RunFailed, proto.RunTimeout, proto.RunOOM, proto.RunInterrupted:
		return true
	}
	return false
}

// runText is "ok, 3h ago, took 2m" for a run.
func runText(r *proto.JobRun) string {
	what := r.State
	switch r.State {
	case proto.RunOOM:
		what = "ran out of memory"
	case proto.RunFailed, proto.RunTimeout:
		what = firstNonEmpty(r.Error, r.State)
	}
	if r.Finished == nil {
		return what + ", started " + ago(r.Started) + " ago"
	}
	return fmt.Sprintf("%s, %s ago, took %s", what, ago(*r.Finished), r.Finished.Sub(r.Started).Round(time.Second))
}

// jobLines shows jobs in status: when they run and how the last run went.
func jobLines(u *UI, jobs []proto.JobStatus) {
	for _, j := range jobs {
		s := ""
		if j.Last != nil {
			s = " · " + runText(j.Last)
		} else {
			s = " · has not run yet"
		}
		if j.Next != nil {
			s += " · next " + j.Next.Local().Format("Mon 15:04")
		}
		u.KV("Job", j.Name+u.p.dim(s))
	}
}
