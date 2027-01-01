package cli

import (
	"fmt"
	"os/exec"
	"os/user"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/proto"
)

// prodRelease releases an image the app already has.
func prodRelease(verb string, timeout time.Duration, agentArgs ...string) error {
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	var res proto.DeployResult
	if err := r.Agent(nil, &res, append(agentArgs, "--app", app, "--by", whoami(), "--timeout", timeout.String())...); err != nil {
		return err
	}
	emit(res, func(u *UI) {
		u.OK("%s %s on prod", res.App, verb)
		u.KV("URL", res.URL+privateNote(u, res.Private))
		aliasLines(u, res.URL, res.Aliases, res.Redirects)
		pathLines(u, res.Paths, res.SharedWith)
		portLine(u, res.Ports)
		passwordLine(u, res.Password)
		u.KV("Release", res.Release.ID+u.p.dim(" · "+res.Release.Image))
		if s := res.Release.Source; s != nil {
			u.KV("Commit", sourceText(s)+u.p.dim(" "+s.Subject))
		}
		u.KV("Server", r.Target)
	})
	return nil
}

func rollbackCmd() *cobra.Command {
	var timeout time.Duration
	c := &cobra.Command{
		Use:   "rollback [RELEASE]",
		Short: "Switch prod back to the previous release, or to an older one (zero downtime)",
		Long: `Runs the previous version of the deployed app again, or the one of a release that
` + "`homebase releases`" + ` lists: homebase rollback 20270101-120000

Only the code goes back. Files in volumes, the database, env vars and the settings in
homebase.toml stay as they are, so an older version must cope with the newer data.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			a := []string{"rollback"}
			if len(args) > 0 {
				a = append(a, "--to", args[0])
			}
			return prodRelease("rolled back", timeout, a...)
		},
	}
	c.Flags().DurationVar(&timeout, "timeout", 90*time.Second, "how long to wait for the app to become healthy")
	return c
}

func releasesCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "releases",
		Short: "Who deployed what and when: the app's last releases on the server",
		Long: `Lists the deployed app's releases, newest first: when, by whom and from which git
commit. The last five versions are kept, with the logs of their containers, and some of
the restarts between them.

  homebase rollback RELEASE               run that version again
  homebase logs --prod --release RELEASE  what it printed`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, app, err := prodTarget()
			if err != nil {
				return err
			}
			var l proto.ReleaseList
			if err := r.Agent(nil, &l, "releases", "--app", app); err != nil {
				return err
			}
			emit(l, func(u *UI) { releaseLines(u, &l, r.Target) })
			return nil
		},
	}
}

func releaseLines(u *UI, l *proto.ReleaseList, server string) {
	u.Head("RELEASES  " + u.p.dim(l.App+" on "+server))
	if len(l.Releases) == 0 {
		u.Line("    " + u.p.dim("none: homebase deploy"))
		return
	}
	back, log := "", ""
	for _, rel := range l.Releases {
		mark := u.p.dim("○")
		if rel.Current {
			mark = u.p.green("●")
		}
		what := "deployed"
		switch rel.Kind {
		case proto.ReleaseRestart:
			what = "restarted"
		case proto.ReleaseRollback:
			what = "rolled back to " + rel.RollbackOf
		}
		text := what + " " + ago(rel.DeployedAt) + " ago"
		if rel.By != "" {
			text += " by " + rel.By
		}
		u.Line("    " + mark + " " + u.p.blue(rel.ID) + "  " + text)
		if s := rel.Source; s != nil {
			u.Line("      " + u.p.dim(strings.TrimSpace(sourceText(s)+" "+s.Subject)))
		}
		if !rel.Current && !rel.CanRollBack && rel.Image != l.Releases[0].Image {
			u.Line("      " + u.p.dim("its image is gone: no way back to it"))
		}
		if rel.CanRollBack && back == "" {
			back = rel.ID
		}
		if !rel.Current && rel.HasLog && log == "" {
			log = rel.ID
		}
	}
	if back != "" {
		u.Hint("Go back to one with", "homebase rollback "+back)
	}
	if log != "" {
		u.Hint("See what one printed with", "homebase logs --prod --release "+log)
	}
}

// sourceText is a commit in short: "1a2b3c4", or "1a2b3c4 + uncommitted changes".
func sourceText(s *proto.Source) string {
	text := s.Commit[:min(7, len(s.Commit))]
	if s.Dirty {
		text += " + uncommitted changes"
	}
	return text
}

// gitSource is the commit a project's folder is at; nil without one.
func gitSource(dir string) *proto.Source {
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"--no-optional-locks", "-C", dir}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	out, err := git("log", "-1", "--no-show-signature", "--format=%H %s")
	if err != nil || out == "" {
		return nil
	}
	s := &proto.Source{}
	s.Commit, s.Subject, _ = strings.Cut(out, " ")
	if r := []rune(s.Subject); len(r) > 100 {
		s.Subject = string(r[:99]) + "…"
	}
	// only the project's folder: the repository may have others
	changes, err := git("status", "--porcelain", "--", ".")
	s.Dirty = err == nil && changes != ""
	return s
}

// whoami tells the history of an app's releases who made one: the name git
// knows, or that of the account, and the machine.
func whoami() string {
	name := ""
	if out, err := exec.Command("git", "config", "--get", "user.name").Output(); err == nil {
		name = strings.TrimSpace(string(out))
	}
	if u, err := user.Current(); name == "" && err == nil {
		name = u.Username
	}
	return strings.TrimSpace(fmt.Sprintf("%s on %s", name, machineName()))
}
