package cli

import (
	"cmp"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/launchd"
	"github.com/semenov/homebase/internal/proto"
)

func renameCmd() *cobra.Command {
	var domain string
	var noAlias bool
	c := &cobra.Command{
		Use:   "rename NEW-NAME",
		Short: "Rename the deployed app, keeping its data; the old domain stays an alias",
		Long: `Renames the deployed app on the server and in homebase.toml. Everything stays: volumes,
env, the database, the release history (rollback works) and the running container, which
is renamed in place, not restarted, so open connections (WebSockets too) stay up.

The app moves to https://NEW-NAME.<server domain> (or --domain). Its old domain keeps
working as an alias of the same container, not a redirect, so clients that have it
hard-coded keep working; drop it with --no-alias, or later with ` + "`homebase alias rm`" + `.

Docker volumes and the Postgres database cannot be renamed while in use, so they keep
their names (ship-<old>-data, database <old>); homebase records that. No new app can
take the old name while they do.

If the dev server on this Mac has the old name, it is renamed too (and restarted if it
was running).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runRename(args[0], domain, noAlias) },
	}
	c.Flags().StringVar(&domain, "domain", "", "the app's new domain (default: NEW-NAME.<server domain>)")
	c.Flags().BoolVar(&noAlias, "no-alias", false, "don't keep the old domain as an alias")
	return c
}

func runRename(to, domain string, noAlias bool) error {
	cfg, proj, dir, err := currentProject()
	if err != nil {
		return err
	}
	r, from, err := prodTarget()
	if err != nil {
		return err
	}
	step("Renaming %s to %s on %s", from, to, r.Target)
	a := []string{"rename", "--app", from, "--to", to}
	if domain != "" {
		a = append(a, "--domain", domain)
	}
	if noAlias {
		a = append(a, "--no-alias")
	}
	var res proto.RenameResult
	if err := r.Agent(nil, &res, a...); err != nil {
		return err
	}
	out := struct {
		proto.RenameResult
		ProjectFile string `json:"project_file,omitempty"` // homebase.toml that was updated
		DevServer   string `json:"dev_server,omitempty"`   // the dev server on this Mac, if renamed
	}{RenameResult: res}
	out.ProjectFile, out.DevServer, err = renameInProject(cfg, proj, dir, from, &res)
	if err != nil {
		return err
	}
	emit(out, func(u *UI) {
		u.OK("%s is now %s", from, res.App)
		switch {
		case res.URL != "":
			u.KV("URL", res.URL+privateNote(u, res.Private))
		case !res.Private:
			u.KV("URL", "https://"+res.Domain+u.p.dim(" (no release running)"))
		}
		aliasLines(u, res.URL, res.Aliases, res.Redirects)
		for _, v := range res.Volumes {
			if strings.HasPrefix(v, "ship-"+res.App+"-") {
				u.KV("Volume", v)
			} else {
				u.KV("Volume", v+u.p.dim(" (kept its name)"))
			}
		}
		if res.Database != "" {
			u.KV("Database", res.Database+u.p.dim(" (kept its name; DATABASE_URL unchanged)"))
		}
		if out.ProjectFile != "" {
			u.KV("Updated", short(out.ProjectFile)+u.p.dim(" (commit it)"))
		}
		if out.DevServer != "" {
			u.KV("Local", out.DevServer+u.p.dim(" (dev server renamed)"))
		}
		warnLines(u, res.Warnings)
		if out.ProjectFile == "" {
			u.Para("homebase.toml was not changed (the current folder is not this app's project): set name = %q in the app's homebase.toml.", res.App)
		}
		if len(res.Aliases) > 0 {
			u.Hint("When nothing uses the old address any more:", "homebase alias rm "+res.Aliases[0])
		}
	})
	return nil
}

// projectApp is the app name the project in dir deploys as, ignoring -a.
func projectApp(cfg *config.Config, dir string, proj *config.Project) string {
	saved := flagApp
	flagApp = ""
	defer func() { flagApp = saved }()
	name, _ := appName(cfg, dir, proj)
	return name
}

// renameInProject points the project's homebase.toml at the renamed app, and
// renames the dev server on this Mac when it shares the name. It returns the
// updated file and the dev server's new URL ("" if untouched).
func renameInProject(cfg *config.Config, proj *config.Project, dir, from string, res *proto.RenameResult) (string, string, error) {
	if proj == nil || projectApp(cfg, dir, proj) != from {
		return "", "", nil
	}
	if proj.Deploy == nil {
		proj.Deploy = &config.Deploy{}
	}
	d := proj.Deploy
	moveDev := false
	switch {
	case d.Name != "":
		d.Name = res.App
		if d.Name == proj.Name {
			d.Name = ""
		}
	case cfg.Servers[res.App] != nil && cfg.Servers[res.App].Dir != dir:
		// another dev server already has the new name: only the app is renamed
		if proj.Name == "" {
			proj.Name = from
		}
		d.Name = res.App
	default:
		proj.Name = res.App // the dev server's name too
		moveDev = true
	}
	if d.Domain != "" {
		d.Domain = res.Domain
	}
	d.SetAliases(res.Aliases, res.Redirects)
	if err := proj.Save(dir); err != nil {
		return "", "", errf(CodeConfig, "", "write %s: %v", config.ProjectFile, err)
	}
	file := filepath.Join(dir, config.ProjectFile)
	if !moveDev {
		return file, "", nil
	}
	dev, err := renameDevServer(cfg, from, res.App, dir)
	return file, dev, err
}

// renameDevServer moves the dev server registered as from (for dir) to the
// name to, restarting it if it runs.
func renameDevServer(cfg *config.Config, from, to, dir string) (string, error) {
	s := cfg.Servers[from]
	if s == nil || filepath.Clean(s.Dir) != filepath.Clean(dir) || runtime.GOOS != "darwin" {
		return "", nil
	}
	running := launchdStatus(from).Running
	if err := launchd.Remove(serverLabelPrefix + from); err != nil {
		return "", errf(CodeLaunchd, "", "stop the dev server %s: %v", from, err)
	}
	os.Rename(logPath(from), logPath(to))
	if err := updateConfig(cfg, func(c *config.Config) error {
		if o := c.Servers[to]; to != from && o != nil && o.Dir != s.Dir {
			return errf(CodeConfig, "", "a server named %q already runs from %s", to, short(o.Dir))
		}
		if c.Servers[from] != nil {
			s = c.Servers[from]
		}
		delete(c.Servers, from)
		c.Servers[to] = s
		return nil
	}); err != nil {
		return "", err
	}
	if running {
		step("Restarting the dev server as %s", to)
		if err := start(to, s, 60*time.Second); err != nil {
			return "", err
		}
	}
	return cfg.URL(to), nil
}

func aliasCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "alias",
		Short: "The deployed app's other domains: list, add, rm",
		Long: `An alias is another domain served by the same container, with its own HTTPS
certificate (or the server's wildcard one if it covers it). It is not a redirect, so
WebSocket and API clients work on it. ` + "`homebase rename`" + ` keeps the old domain as one.

With --redirect the domain leads visitors to the same page on the app's own domain
instead. That is for browsers: many WebSocket and API clients don't follow redirects.

  homebase alias                  list
  homebase alias add DOMAIN...    add (its DNS must point at the server)
  homebase alias add --redirect DOMAIN...    add as a redirect, or make an alias one
  homebase alias rm DOMAIN...     remove

Changes apply right away with a proxy reload (the app is not restarted) and are written
to aliases or redirects under [deploy] in homebase.toml. Deploys add what is listed there but
never remove one: only ` + "`homebase alias rm`" + ` does, so clients on it never break by accident.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runAlias("list", nil, false) },
	}
	var redirect bool
	ls := &cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "List the aliases", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runAlias("list", nil, false) }}
	add := &cobra.Command{Use: "add DOMAIN...", Short: "Serve the app on more domains", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runAlias("add", args, redirect) }}
	add.Flags().BoolVar(&redirect, "redirect", false, "lead visitors to the app's own domain instead of serving the app")
	rm := &cobra.Command{Use: "rm DOMAIN...", Aliases: []string{"remove"}, Short: "Stop serving the app on these domains", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runAlias("rm", args, false) }}
	c.AddCommand(ls, add, rm)
	return c
}

func runAlias(op string, domains []string, redirect bool) error {
	cfg, proj, dir, err := currentProject()
	if err != nil {
		return err
	}
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	var res struct {
		App         string   `json:"app"`
		URL         string   `json:"url"`
		Domain      string   `json:"domain"`
		Aliases     []string `json:"aliases"` // with the redirects
		Redirects   []string `json:"redirects"`
		Changed     []string `json:"changed"`
		Warnings    []string `json:"warnings,omitempty"`
		ProjectFile string   `json:"project_file,omitempty"`
	}
	args := []string{"alias", op, "--app", app}
	if redirect {
		args = append(args, "--redirect")
	}
	if err := r.Agent(nil, &res, append(args, domains...)...); err != nil {
		return err
	}
	if op != "list" && proj != nil && proj.Deploy != nil && projectApp(cfg, dir, proj) == app &&
		!sameNames(append(slices.Clone(proj.Deploy.Aliases), proj.Deploy.Redirects...), proj.Deploy.Redirects, res.Aliases, res.Redirects) {
		proj.Deploy.SetAliases(res.Aliases, res.Redirects)
		if err := proj.Save(dir); err != nil {
			return errf(CodeConfig, "", "write %s: %v", config.ProjectFile, err)
		}
		res.ProjectFile = filepath.Join(dir, config.ProjectFile)
	}
	emit(res, func(u *UI) {
		switch {
		case redirect && len(res.Changed) > 0:
			u.OK("%s now leads to %s", joinURLs(res.URL, res.Changed), cmp.Or(res.URL, "https://"+res.Domain))
		case op == "add" && len(res.Changed) > 0:
			u.OK("%s is now also served on %s", res.App, joinURLs(res.URL, res.Changed))
		case op == "rm" && len(res.Changed) > 0:
			u.Off("%s is no longer served on %s", res.App, joinURLs(res.URL, res.Changed))
		default:
			u.Head("ALIASES  " + u.p.dim(res.App+" on "+r.Target))
		}
		u.KV("URL", cmp.Or(res.URL, "https://"+res.Domain))
		aliasLines(u, res.URL, res.Aliases, res.Redirects)
		if len(res.Aliases) == 0 {
			u.Line("    " + u.p.dim("no aliases"))
		}
		if res.ProjectFile != "" {
			u.KV("Updated", short(res.ProjectFile)+u.p.dim(" (commit it)"))
		}
		warnLines(u, res.Warnings)
	})
	return nil
}

// sameNames compares aliases and redirects, in any order.
func sameNames(aliases, redirects, aliases2, redirects2 []string) bool {
	same := func(a, b []string) bool {
		return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
	}
	return same(aliases, aliases2) && same(redirects, redirects2)
}

func joinURLs(url string, domains []string) string {
	s := ""
	for i, d := range domains {
		if i > 0 {
			s += ", "
		}
		s += aliasURL(url, d)
	}
	return s
}
