package cli

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/proto"
)

// Commands that act on the deployed app. "prod" is the app on the server,
// as opposed to the dev server on this Mac.

var (
	flagServer string // -s/--server user@host
	flagProd   bool   // --prod on commands that work on both sides
)

// resolveServer picks the server: --server, [deploy] server in homebase.toml,
// $HOMEBASE_SERVER (or ship's $SHIP_SERVER), or the one from `homebase server add`.
// d is nil outside of a project and in one without [deploy].
func resolveServer(cfg *config.Config, d *config.Deploy) (string, error) {
	if d == nil {
		d = &config.Deploy{}
	}
	var def string
	if cfg.Remote != nil {
		def = cfg.Remote.Host
	}
	s := cmp.Or(flagServer, d.Server, os.Getenv("HOMEBASE_SERVER"), os.Getenv("SHIP_SERVER"), def)
	if s == "" {
		return "", errf(CodeConfig, "add your server once: homebase server add user@host (or pass --server user@host)", "no server yet")
	}
	return s, nil
}

// appName is the app's name on the server: -a, [deploy] name, the project's
// name, the dev server registered for the folder, or the folder name.
func appName(cfg *config.Config, dir string, proj *config.Project) (string, error) {
	name := flagApp
	if name == "" && proj != nil {
		name = cmp.Or(proj.Settings().Name, proj.Name)
	}
	if name == "" {
		name = registeredAs(cfg, dir)
	}
	if name == "" {
		if name, err := nameFromDir(dir); err != nil || len(name) <= 42 {
			return name, err
		}
		return config.ShipAppName(dir), nil // app names are at most 42 characters
	}
	return name, nil
}

// registeredAs is the name of the dev server registered for a folder, or "".
func registeredAs(cfg *config.Config, dir string) string {
	for _, n := range cfg.Names() {
		if cfg.Servers[n].Dir == dir {
			return n
		}
	}
	return ""
}

// prodTarget resolves the server and app for commands on the deployed app.
func prodTarget() (*Remote, string, error) {
	cfg, proj, dir, err := currentProject()
	if err != nil {
		return nil, "", err
	}
	name, err := appName(cfg, dir, proj)
	if err != nil {
		return nil, "", err
	}
	server, err := resolveServer(cfg, proj.Settings())
	if err != nil {
		return nil, "", err
	}
	r, err := Connect(server)
	if err != nil {
		return nil, "", err
	}
	return r, name, nil
}

// currentProject loads the project of the current folder (nil if it has no
// homebase.toml).
func currentProject() (*config.Config, *config.Project, string, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, nil, "", err
	}
	dir, err := projectDir(cfg, "")
	if err != nil {
		return nil, nil, "", err
	}
	proj, err := config.LoadProject(dir)
	if err != nil {
		return nil, nil, "", errf(CodeConfig, "fix the file and try again", "%v", err)
	}
	return cfg, proj, dir, nil
}

// ---- status ---------------------------------------------------------------

func prodStatus() (*Remote, *proto.AppStatus, error) {
	r, app, err := prodTarget()
	if err != nil {
		return nil, nil, err
	}
	var st proto.AppStatus
	if err := r.Agent(nil, &st, "status", "--app", app); err != nil {
		return nil, nil, err
	}
	return r, &st, nil
}

func showProd(r *Remote, st *proto.AppStatus) {
	emit(st, func(u *UI) {
		prodHeadline(u, st)
		prodLines(u, st, r.Target)
		if st.State == "running" && !st.Healthy || st.Restarts > 0 {
			u.Hint("See why with", "homebase logs --prod")
		}
	})
}

func prodHeadline(u *UI, st *proto.AppStatus) {
	switch {
	case st.Current == nil:
		u.Off("%s is not running on the server (no release)", st.Name)
	case st.State == "running" && st.Healthy:
		u.OK("%s is live", st.Name)
	case st.State == "running":
		u.Bad("%s is running but unhealthy: %s doesn't answer", st.Name, st.HealthPath)
	default:
		u.Bad("%s is %s", st.Name, st.State)
	}
}

// prodLines prints the deployed app's details.
func prodLines(u *UI, st *proto.AppStatus, server string) {
	u.KV("URL", st.URL+privateNote(u, st.Private))
	aliasLines(u, st.URL, st.Aliases, st.Redirects)
	pathLines(u, st.Paths, st.SharedWith)
	portLine(u, st.Ports)
	passwordLine(u, st.Password)
	if c := st.Current; c != nil {
		text := " · deployed " + ago(c.DeployedAt) + " ago"
		if c.Source != nil {
			text += " · " + sourceText(c.Source)
		}
		u.KV("Release", c.ID+u.p.dim(text))
	}
	if st.Previous != nil {
		u.KV("Previous", st.Previous.ID+u.p.dim(" · homebase rollback, or see homebase releases"))
	}
	if r := st.Resources; r != nil && st.State == "running" {
		usage := "cpu " + cpuStr(r.CPUPercent) + " · mem " + memStr(r)
		if r.VolumeBytes > 0 {
			usage += " · volumes " + humanBytes(r.VolumeBytes)
		}
		if r.DatabaseBytes > 0 {
			usage += " · database " + humanBytes(r.DatabaseBytes)
		}
		u.KV("Usage", usage)
	}
	for _, v := range st.Volumes {
		u.KV("Volume", v+u.p.dim(" (persistent)"))
	}
	if st.Database != nil {
		u.KV("Database", st.Database.Engine+" "+st.Database.Name+u.p.dim(" · DATABASE_URL, homebase db shell"))
	}
	jobLines(u, st.Jobs)
	backupLines(u, st)
	u.KV("Server", server)
	if st.Backup != nil {
		for _, w := range st.Backup.Warnings {
			u.gap()
			u.Bullet(u.p.amber("!"), w)
		}
	}
	for _, j := range st.Jobs {
		if l := j.Last; l != nil && jobFailed(l.State) {
			u.gap()
			u.Bullet(u.p.amber("!"), fmt.Sprintf("The last run of job %s failed: %s. See homebase job logs %s.", j.Name, runText(l), j.Name))
		}
	}
	if st.OOMKills > 0 {
		u.gap()
		u.Bullet(u.p.amber("!"), fmt.Sprintf("Killed %d times for running out of memory since this release; raise `memory` under [deploy] in homebase.toml.", st.OOMKills))
	}
	if st.Restarts > 0 {
		u.gap()
		u.Bullet(u.p.amber("!"), fmt.Sprintf("The container restarted %d times.", st.Restarts))
	}
}

// aliasLines shows an app's other domains.
func aliasLines(u *UI, url string, aliases, redirects []string) {
	for _, a := range aliases {
		if slices.Contains(redirects, a) {
			u.KV("Redirect", aliasURL(url, a)+u.p.dim(" (leads to the app's domain)"))
			continue
		}
		u.KV("Alias", aliasURL(url, a)+u.p.dim(" (same app)"))
	}
}

// pathLines shows how an app shares its domains: its paths, and the other apps.
func pathLines(u *UI, paths []string, others []proto.SharedApp) {
	if len(paths) > 0 {
		u.KV("Paths", strings.Join(paths, ", "))
	} else if len(others) > 0 {
		u.KV("Paths", "all that other apps on the domain don't take")
	}
	rest := false
	for _, o := range others {
		what := strings.Join(o.Paths, ", ")
		if len(o.Paths) == 0 {
			what, rest = "all other paths", true
		}
		u.KV("Shared", o.Domain+u.p.dim(" with "+o.App+": "+what))
	}
	if len(paths) > 0 && !rest {
		u.KV("", u.p.dim("no app serves the other paths: they answer 404"))
	}
}

// portLine shows an app's own public ports.
func portLine(u *UI, ports []string) {
	if len(ports) > 0 {
		u.KV("Ports", strings.Join(ports, ", ")+u.p.dim(" (public, straight to the app)"))
	}
}

// passwordLine tells how visitors get in when the site is closed with a password.
func passwordLine(u *UI, on bool) {
	if on {
		u.KV("Password", "visitors log in as "+proto.PasswordUser+u.p.dim(" with "+proto.PasswordEnv+" (homebase env --prod --reveal)"))
	}
}

// aliasURL is the app's address with another host: a domain, or for a private
// app (http://name:port) another name.
func aliasURL(url, alias string) string {
	if port := url[strings.LastIndex(url, ":")+1:]; strings.HasPrefix(url, "http://") && !strings.Contains(alias, ".") {
		return "http://" + alias + ":" + port
	}
	return "https://" + alias
}

func privateNote(u *UI, private bool) string {
	if private {
		return u.p.dim(" (private: only for apps on this server)")
	}
	return ""
}

func cpuStr(p float64) string { return fmt.Sprintf("%.1f%%", p) }

// memStr shows memory use, against the limit when the app has one.
func memStr(r *proto.Resources) string {
	if r.MemLimitBytes > 0 {
		return fmt.Sprintf("%s/%s", humanBytes(r.MemBytes), humanBytes(r.MemLimitBytes))
	}
	return humanBytes(r.MemBytes)
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return strconv.Itoa(int(d.Seconds())) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h"
	}
	return strconv.Itoa(int(d.Hours()/24)) + "d"
}

// restartIfDeployed restarts the app so it picks up env changes. Returns true if it did.
func restartIfDeployed(r *Remote, app string) bool {
	var st proto.AppStatus
	if err := r.Agent(nil, &st, "status", "--app", app); err != nil || st.Current == nil {
		return false
	}
	step("Restarting %s on prod to apply the change", app)
	return r.Agent(nil, nil, "restart", "--app", app, "--by", whoami(), "--timeout", (90*time.Second).String()) == nil
}

func destroyCmd() *cobra.Command {
	var data, yes bool
	c := &cobra.Command{
		Use:   "destroy",
		Short: "Remove the app from the server; its data is kept unless --data",
		Long: `Removes the deployed app's containers, images and route from the server.

Volumes, the database and env vars are kept, so deploying again brings its data back.
With --data they are deleted too (the database gets a final backup in
/var/lib/ship/backups/<app>/ first). The dev server on this Mac is not touched.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			r, app, err := prodTarget()
			if err != nil {
				return err
			}
			if !yes {
				what := "this removes %q from %s (its data is kept)"
				if data {
					what = "this removes %q from %s, including its volumes and database"
				}
				return proto.Errf(proto.CodeConfirm, fmt.Sprintf("run it again with --yes: homebase destroy -a %s%s --yes", app, map[bool]string{true: " --data"}[data]), what, app, r.Target)
			}
			a := []string{"destroy", "--app", app}
			if data {
				a = append(a, "--data")
			}
			var res map[string]any
			if err := r.Agent(nil, &res, a...); err != nil {
				return err
			}
			var warnings []string
			list, _ := res["warnings"].([]any)
			for _, w := range list {
				warnings = append(warnings, fmt.Sprint(w))
			}
			emit(res, func(u *UI) {
				u.Off("%s is gone from %s", app, r.Target)
				if v, ok := res["kept_volumes"]; ok {
					u.KV("Kept", fmt.Sprintf("volumes %v", v))
				}
				if v, ok := res["kept_database"]; ok {
					u.KV("Kept", fmt.Sprintf("database %v", v))
				}
				if v, ok := res["final_backup"]; ok {
					u.KV("Backup", fmt.Sprint(v))
				}
				if _, ok := res["kept_volumes"]; ok || res["kept_database"] != nil {
					u.Para("A new deploy picks them up again. Delete them with `homebase destroy -a %s --data --yes`.", app)
				}
				warnLines(u, warnings)
			})
			return nil
		},
	}
	c.Flags().BoolVarP(&yes, "yes", "y", false, "confirm")
	c.Flags().BoolVar(&data, "data", false, "also delete the volumes, the database and env vars")
	return c
}

// ---- env ------------------------------------------------------------------

func envCmd() *cobra.Command {
	var reveal, noRestart bool
	c := &cobra.Command{
		Use:   "env",
		Short: "Environment variables of the dev server, or with --prod of the deployed app",
		Long: `Without --prod: the [env] table of homebase.toml, which the dev server on this
Mac gets. That file is committed, so it is not for secrets.

With --prod: the deployed app's variables, stored on the server (mode 0600). This is
where secrets go. Changing them restarts the app.

  homebase env [--prod]                list (prod values are hidden unless --reveal)
  homebase env set K=V [K2=V2] [--prod] set, then restart
  homebase env unset K... [--prod]      remove, then restart

To keep a secret out of the command and the shell's history:

  homebase env set K --prod                    asks for it; or reads it from a pipe
  homebase env set --from-file K=PATH --prod   the contents of a file (repeatable)`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runEnv("list", nil, reveal, noRestart) },
	}
	c.PersistentFlags().BoolVar(&flagProd, "prod", false, "the deployed app's variables, on the server")
	c.Flags().BoolVar(&reveal, "reveal", false, "show prod values")
	ls := &cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "List the variables", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runEnv("list", nil, reveal, noRestart) }}
	ls.Flags().BoolVar(&reveal, "reveal", false, "show prod values")
	var files []string
	set := &cobra.Command{Use: "set KEY=VALUE... | KEY | --from-file KEY=PATH", Short: "Set variables and restart",
		Long: `Sets variables and restarts. In homebase.toml, or with --prod on the server.

With --prod a secret can stay out of the command and the shell's history: with only
a KEY its value is asked for, or read from standard input, and --from-file reads it
from a file. Newlines at the end are left out.`,
		Example: `  homebase env set LOG_LEVEL=debug --prod
  homebase env set API_KEY --prod
  pbpaste | homebase env set API_KEY --prod
  homebase env set --from-file API_KEY=secrets/api-key --prod`,
		RunE: func(cmd *cobra.Command, args []string) error {
			args, err := envValues(args, files)
			if err != nil {
				return err
			}
			return runEnv("set", args, reveal, noRestart)
		}}
	set.Flags().StringArrayVar(&files, "from-file", nil, "KEY=PATH: take the value from a file, - is standard input (repeatable; only with --prod)")
	unset := &cobra.Command{Use: "unset KEY...", Short: "Remove variables and restart", Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runEnv("unset", args, reveal, noRestart) }}
	for _, sc := range []*cobra.Command{set, unset} {
		sc.Flags().BoolVar(&noRestart, "no-restart", false, "don't restart")
	}
	c.AddCommand(ls, set, unset)
	return c
}

// envValues returns KEY=VALUE pairs: the ones in args, with the value of a lone
// KEY from stdin, and those of files, which are KEY=PATH.
func envValues(args, files []string) ([]string, error) {
	if len(args)+len(files) == 0 {
		return nil, errf(CodeUsage, "homebase env set KEY=VALUE, or KEY to be asked for the value", "no variable to set")
	}
	var pairs, stdin []string
	for _, a := range args {
		if strings.Contains(a, "=") {
			pairs = append(pairs, a)
		} else {
			stdin = append(stdin, a)
		}
	}
	type source struct{ key, path string }
	var sources []source
	for _, f := range files {
		k, path, ok := strings.Cut(f, "=")
		switch {
		case !ok || k == "" || path == "":
			return nil, errf(CodeUsage, "", "expected --from-file KEY=PATH, got %q", f)
		case path == "-":
			stdin = append(stdin, k)
		default:
			sources = append(sources, source{k, path})
		}
	}
	if !flagProd && len(stdin)+len(sources) > 0 {
		return nil, errf(CodeUsage, "add --prod for the deployed app, or use KEY=VALUE for the dev server", "without --prod the value would go into %s, which is committed", config.ProjectFile)
	}
	if len(stdin) > 1 {
		return nil, errf(CodeUsage, "use --from-file KEY=PATH, or one command for each", "standard input has one value, not those of %s", strings.Join(stdin, ", "))
	}
	add := func(key, value, from string) error {
		value = strings.TrimRight(value, "\r\n")
		switch {
		case value == "":
			return errf(CodeUsage, "", "no value for %s: %s is empty", key, from)
		case strings.Contains(value, "\x00"):
			return errf(CodeUsage, "", "the value of %s is not text: %s has NUL bytes", key, from)
		}
		pairs = append(pairs, key+"="+value)
		return nil
	}
	for _, s := range sources {
		b, err := os.ReadFile(s.path)
		if err != nil {
			return nil, errf(CodeUsage, "", "can't read the value of %s: %v", s.key, err)
		}
		if err := add(s.key, string(b), s.path); err != nil {
			return nil, err
		}
	}
	for _, k := range stdin {
		value, err := readHidden("The value of " + k + " (it isn't shown):")
		if err != nil {
			return nil, errf(CodeUsage, "", "can't read the value of %s: %v", k, err)
		}
		if err := add(k, value, "standard input"); err != nil {
			return nil, err
		}
	}
	return pairs, nil
}

// readHidden reads all of stdin; at a terminal it asks for one line, which isn't
// shown while it's typed.
func readHidden(prompt string) (string, error) {
	if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		b, err := io.ReadAll(os.Stdin)
		return string(b), err
	}
	step("%s", prompt)
	stty := func(arg string) {
		c := exec.Command("stty", arg)
		c.Stdin = os.Stdin
		c.Run()
	}
	// Ctrl-C must not leave the terminal without echo
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(interrupted)
	stty("-echo")
	defer stty("echo")
	type result struct {
		line string
		err  error
	}
	read := make(chan result, 1)
	go func() {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err == io.EOF {
			err = nil
		}
		read <- result{line, err}
	}()
	select {
	case r := <-read:
		return r.line, r.err
	case <-interrupted:
		return "", errors.New("interrupted")
	}
}

func runEnv(op string, args []string, reveal, noRestart bool) error {
	if flagProd {
		return prodEnv(op, args, reveal, noRestart)
	}
	if err := macOnly(); err != nil {
		return err
	}
	cfg, proj, dir, err := currentProject()
	if err != nil {
		return err
	}
	if proj == nil {
		proj = &config.Project{}
	}
	env := proj.Env
	if env == nil {
		env = map[string]string{}
	}
	for _, a := range args {
		k, v, ok := strings.Cut(a, "=")
		switch {
		case op == "set" && (!ok || k == ""):
			return errf(CodeUsage, "", "expected KEY=VALUE, got %q", a)
		case op == "set":
			env[k] = v
		default:
			delete(env, a)
		}
	}
	restarted := false
	if op != "list" {
		if len(env) == 0 {
			env = nil
		}
		proj.Env = env
		if proj.Name == "" {
			if proj.Name, err = appName(cfg, dir, proj); err != nil {
				return err
			}
		}
		if err := proj.Save(dir); err != nil {
			return errf(CodeConfig, "", "write %s: %v", config.ProjectFile, err)
		}
		step("Updated [env] in %s %s", short(filepath.Join(dir, config.ProjectFile)), errPalette.dim("(committed with the project: no secrets here)"))
		if names := serversFor(cfg, dir); len(names) == 1 && !noRestart && stateName(launchdStatus(names[0])) == "running" {
			if err := syncFromProject(cfg, names[0]); err != nil {
				return err
			}
			step("Restarting %s on this Mac", names[0])
			if err := restartLocal(names[0], cfg.Servers[names[0]], 60*time.Second); err != nil {
				return err
			}
			restarted = true
		}
	}
	emit(map[string]any{"env": env, "file": filepath.Join(dir, config.ProjectFile), "restarted": restarted}, func(u *UI) {
		u.Head("ENV  " + u.p.dim("this Mac, "+config.ProjectFile))
		listEnv(u, env)
		if op == "list" {
			u.Hint("The deployed app's variables:", "homebase env --prod")
		}
	})
	return nil
}

func listEnv(u *UI, env map[string]string) {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) == 0 {
		u.Line("    " + u.p.dim("no variables"))
	}
	for _, k := range keys {
		u.Line("    " + k + u.p.dim("=") + u.p.blue(env[k]))
	}
}

func prodEnv(op string, args []string, reveal, noRestart bool) error {
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	var res struct {
		App       string            `json:"app"`
		Env       map[string]string `json:"env"`
		Restarted bool              `json:"restarted"`
	}
	if op == "set" {
		err = setProdEnv(r, app, args, &res)
	} else {
		a := []string{"env", op, "--app", app}
		if reveal {
			a = append(a, "--reveal")
		}
		err = r.Agent(nil, &res, append(a, args...)...)
	}
	if err != nil {
		return err
	}
	if op != "list" && !noRestart {
		res.Restarted = restartIfDeployed(r, app)
	}
	emit(res, func(u *UI) {
		u.Head("ENV  " + u.p.dim(app+" on "+r.Target))
		listEnv(u, res.Env)
		if op == "list" && !reveal && len(res.Env) > 0 {
			u.Hint("Show the values with", "homebase env --prod --reveal")
		}
	})
	return nil
}

// setProdEnv sets KEY=VALUE pairs on the server. They go through stdin, as they
// may be secrets: `ps` and the server's log of sudo show the arguments.
func setProdEnv(r *Remote, app string, pairs []string, out any) error {
	return r.Agent(strings.NewReader(strings.Join(pairs, "\x00")), out, "env", "set", "--app", app, "--stdin")
}

// ---- the server -----------------------------------------------------------

func serverCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "server",
		Short: "Your server: set it up (`server add`) or see how it is doing",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return serverStatus() },
	}
	status := &cobra.Command{
		Use:   "status",
		Short: "The server's domains, apps, memory and disk",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, args []string) error { return serverStatus() },
	}
	c.AddCommand(serverAddCmd(), status)
	return c
}

func serverAddCmd() *cobra.Command {
	var domain, wildcard, tokenFile string
	var install, noDefault bool
	c := &cobra.Command{
		Use:   "add user@host",
		Short: "Set up a server for deploys, and make it the default",
		Long: `Connects over SSH, installs homebase's helper (shipd), checks Docker and the reverse
proxy and remembers the server. Safe to run again.

  --install               install missing Docker and Caddy (Debian/Ubuntu)
  --domain example.com    apps get https://<name>.example.com. Set up the DNS once, at
                          any provider: a record *.example.com → the server's IP.
                          Without a domain: <name>.<ip>.sslip.io, which needs no DNS.
  --wildcard cloudflare   optional: one *.example.com certificate through a DNS challenge,
                          so new apps get HTTPS instantly (--dns-token-file FILE)

Caddy is the default proxy (automatic HTTPS). If the server already runs nginx on
:443, homebase uses it instead (with certbot).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			server := args[0]
			step("Connecting to %s", server)
			r, err := Connect(server)
			if err != nil {
				return err
			}
			a := []string{"setup"}
			if ip := PublicIP(server); ip != "" {
				a = append(a, "--ip", ip)
			}
			if domain != "" {
				a = append(a, "--base-domain", domain)
			}
			if install {
				a = append(a, "--install")
			}
			var stdin *strings.Reader
			if wildcard != "" {
				token, err := dnsToken(tokenFile)
				if err != nil {
					return err
				}
				a = append(a, "--wildcard", wildcard)
				stdin = strings.NewReader(token + "\n")
			}
			var si proto.ServerInfo
			if stdin != nil {
				err = r.Agent(stdin, &si, a...)
			} else {
				err = r.Agent(nil, &si, a...)
			}
			if err != nil {
				return err
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			if !noDefault {
				if err := updateConfig(cfg, func(c *config.Config) error {
					c.Remote = &config.Remote{Host: server, Domain: si.BaseDomain}
					return nil
				}); err != nil {
					return err
				}
			}
			dns := dnsProblems(si)
			emit(map[string]any{"server": si, "default": !noDefault, "dns_problems": dns}, func(u *UI) {
				u.OK("%s is ready", server)
				u.KV("System", fmt.Sprintf("linux/%s · docker %s · %s %s", si.Arch, si.Docker, si.Proxy, si.ProxyVersion))
				apps := "https://<name>." + appsDomain(si)
				if si.WildcardDNS != "" {
					apps += u.p.dim(" (one wildcard certificate)")
				}
				u.KV("Apps", apps)
				if si.Proxy == "nginx" {
					u.KV("nginx", "https on "+strings.Join(si.SSLListen, ", ")+u.p.dim(", configs in "+si.NginxDir))
				}
				warnLines(u, dns)
				if noDefault {
					u.Para("Not made the default: pass --server %s to use it.", server)
				}
				u.Hint("Deploy a project with", "cd my-app && homebase deploy")
			})
			return nil
		},
	}
	c.Flags().StringVar(&domain, "domain", "", "domain for apps: <name>.DOMAIN")
	c.Flags().StringVar(&domain, "base-domain", "", "same as --domain")
	c.Flags().MarkHidden("base-domain")
	c.Flags().BoolVar(&install, "install", false, "install missing Docker and Caddy")
	c.Flags().StringVar(&wildcard, "wildcard", "", "one *.DOMAIN certificate via a DNS challenge (provider: cloudflare)")
	c.Flags().StringVar(&tokenFile, "dns-token-file", "", "file with the DNS provider's API token (default: $CLOUDFLARE_API_TOKEN)")
	c.Flags().BoolVar(&noDefault, "no-default", false, "don't make this the default server")
	return c
}

func appsDomain(si proto.ServerInfo) string {
	if si.BaseDomain != "" {
		return si.BaseDomain
	}
	return strings.ReplaceAll(si.PublicIP, ".", "-") + ".sslip.io"
}

// dnsProblems checks that the wildcard records point at the server.
func dnsProblems(si proto.ServerInfo) []string {
	if si.PublicIP == "" {
		return nil
	}
	d := si.BaseDomain
	if d == "" || strings.HasSuffix(d, ".sslip.io") {
		return nil
	}
	if ips, _ := lookupHost("homebase-check." + d); !slices.Contains(ips, si.PublicIP) {
		return []string{fmt.Sprintf("*.%s does not point at this server yet: add a DNS record *.%s → %s (type A, not proxied)", d, d, si.PublicIP)}
	}
	return nil
}

// dnsToken reads the DNS API token from a file or $CLOUDFLARE_API_TOKEN.
func dnsToken(file string) (string, error) {
	if file != "" {
		if strings.HasPrefix(file, "~/") {
			home, _ := os.UserHomeDir()
			file = filepath.Join(home, file[2:])
		}
		b, err := os.ReadFile(file)
		if err != nil {
			return "", errf(CodeConfig, "", "cannot read the token file: %v", err)
		}
		line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
		// accept both a bare token and KEY=token
		if k, v, ok := strings.Cut(line, "="); ok && !strings.ContainsAny(k, " ") {
			line = v
		}
		return strings.Trim(strings.TrimSpace(line), `"'`), nil
	}
	if t := os.Getenv("CLOUDFLARE_API_TOKEN"); t != "" {
		return t, nil
	}
	return "", errf(CodeConfig, "pass --dns-token-file or set CLOUDFLARE_API_TOKEN", "--wildcard needs a DNS API token")
}

type serverOverview struct {
	Host   string             `json:"host"`
	Server proto.ServerInfo   `json:"server"`
	Apps   []*proto.AppStatus `json:"apps"`
}

func fetchServer(host string) (*serverOverview, error) {
	r, err := Connect(host)
	if err != nil {
		return nil, err
	}
	out := &serverOverview{Host: host}
	if err := r.Agent(nil, out, "list"); err != nil {
		return nil, err
	}
	sort.Slice(out.Apps, func(i, j int) bool { return out.Apps[i].Name < out.Apps[j].Name })
	return out, nil
}

func serverStatus() error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	host, err := resolveServer(cfg, nil)
	if err != nil {
		return err
	}
	o, err := fetchServer(host)
	if err != nil {
		return err
	}
	emit(o, func(u *UI) { serverLines(u, host, o) })
	return nil
}

// serverLines prints one server's status.
func serverLines(u *UI, host string, o *serverOverview) {
	si := o.Server
	u.OK("%s", host)
	u.KV("System", fmt.Sprintf("linux/%s · docker %s · %s %s", si.Arch, si.Docker, si.Proxy, si.ProxyVersion))
	u.KV("Apps", "https://<name>."+appsDomain(si))
	if si.MemTotal > 0 {
		u.KV("Memory", humanBytes(si.MemAvailable)+" free of "+humanBytes(si.MemTotal))
		if pg := si.Postgres; pg != nil {
			u.KV("Postgres", memStr(pg)+u.p.dim(" · shared database, container ship-postgres"))
		}
		u.KV("Disk", humanBytes(si.DiskFree)+" free of "+humanBytes(si.DiskTotal))
		u.KV("Load", fmt.Sprintf("%.2f (%d cpu)", si.Load1, si.CPUs))
	}
	appTable(u, "APPS", o.Apps)
}

// appTable lists deployed apps.
func appTable(u *UI, title string, apps []*proto.AppStatus) {
	u.Head(title)
	if len(apps) == 0 {
		u.Line("    " + u.p.dim("none deployed yet: homebase deploy in a project folder"))
		return
	}
	nameW, urlW := 0, 0
	for _, a := range apps {
		nameW, urlW = max(nameW, len(a.Name)), max(urlW, len(a.URL))
	}
	for _, a := range apps {
		mark, detail := u.p.green("●"), ""
		switch {
		case a.Current == nil:
			mark = u.p.dim("○")
			detail = "no release"
		case a.State != "running":
			mark = u.p.red("✗")
			detail = a.State
		case !a.Healthy:
			mark = u.p.red("✗")
			detail = "unhealthy"
		}
		if r := a.Resources; r != nil && a.State == "running" {
			detail = strings.TrimPrefix(detail+" · cpu "+cpuStr(r.CPUPercent)+" · "+memStr(r), " · ")
		}
		if a.OOMKills > 0 {
			detail += fmt.Sprintf(" · out of memory ×%d", a.OOMKills)
		}
		for _, j := range a.Jobs {
			if j.Last != nil && jobFailed(j.Last.State) {
				detail += " · job " + j.Name + " failed"
			}
		}
		if a.Backup != nil && len(a.Backup.Warnings) > 0 {
			detail += " · check its backups (status --prod)"
		}
		if a.Private {
			detail += " · private"
		}
		if a.Password {
			detail += " · password"
		}
		if len(a.Paths) > 0 {
			detail += " · only " + strings.Join(a.Paths, ", ")
		}
		if len(a.Ports) > 0 {
			detail += " · ports " + strings.Join(a.Ports, ", ")
		}
		if a.Current != nil {
			detail += " · " + ago(a.Current.DeployedAt) + " ago"
		}
		u.Line(fmt.Sprintf("    %s %s%s  %s%s  %s", mark, a.Name, strings.Repeat(" ", nameW-len(a.Name)),
			u.p.blue(a.URL), strings.Repeat(" ", urlW-len(a.URL)), u.p.dim(strings.TrimPrefix(detail, " · "))))
		for _, al := range a.Aliases {
			what := "alias "
			if slices.Contains(a.Redirects, al) {
				what = "redirect "
			}
			u.Line(fmt.Sprintf("      %s  %s", strings.Repeat(" ", nameW), u.p.dim(what+aliasURL(a.URL, al))))
		}
	}
}
