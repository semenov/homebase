package cli

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/detect"
	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/schedule"
)

type deployOpts struct {
	domain      string
	port        int
	health      string
	start       string
	volumes     []string
	release     string
	memory      string
	remoteBuild bool
	noSave      bool
	timeout     time.Duration
}

func deployCmd() *cobra.Command {
	var o deployOpts
	c := &cobra.Command{
		Use:   "deploy [dir]",
		Short: "Build the project and release it on your server (zero downtime)",
		Long: `Builds a Docker image of the project (from its Dockerfile, or one generated for the
detected stack), uploads it to your server over SSH and releases it behind the server's
proxy with HTTPS. The new version must answer HTTP before traffic switches to it; if it
doesn't, the old one keeps serving and the deploy fails with its logs.

The first deploy writes a [deploy] table to homebase.toml. Commit it.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runDeploy(firstArg(args), o) },
	}
	f := c.Flags()
	f.StringVar(&o.domain, "domain", "", "domain for the app (its DNS record must point at the server)")
	f.IntVarP(&o.port, "port", "p", 0, "port the app listens on inside the container (default: detected)")
	f.StringVar(&o.health, "health", "", `HTTP path that must answer non-5xx before traffic switches (default /), or "tcp:PORT" or "tls:PORT"`)
	f.StringVar(&o.start, "start", "", "start command in the image, when there is no Dockerfile")
	f.StringArrayVar(&o.volumes, "volume", nil, "container path to keep across deploys, e.g. /data (repeatable)")
	f.StringVar(&o.memory, "memory", "", `memory limit like "256m" (the app restarts if it exceeds it)`)
	f.StringVar(&o.release, "release", "", `command run in the new image before traffic switches, e.g. "npm run migrate"`)
	f.BoolVar(&o.remoteBuild, "remote-build", false, "build the image on the server instead of locally")
	f.BoolVar(&o.noSave, "no-save", false, "don't write the [deploy] table to homebase.toml")
	f.DurationVar(&o.timeout, "timeout", 90*time.Second, "how long to wait for the app to become healthy")
	return c
}

func runDeploy(arg string, o deployOpts) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	dir, err := projectDir(cfg, arg)
	if err != nil {
		return err
	}
	proj, err := config.LoadProject(dir)
	if err != nil {
		return errf(CodeConfig, "fix the file and deploy again", "%v", err)
	}
	if proj == nil {
		proj = &config.Project{}
	}
	firstDeploy := proj.Deploy == nil
	d := proj.Settings()
	name, err := appName(cfg, dir, proj)
	if err != nil {
		return err
	}
	server, err := resolveServer(cfg, d)
	if err != nil {
		return err
	}

	plan, err := detect.Build(dir, d.Dockerfile, cmp.Or(o.start, d.Start))
	if err != nil {
		return err
	}
	// before the build, which may take minutes
	if err := checkDeploy(d, o.domain); err != nil {
		return err
	}
	port := cmp.Or(o.port, d.Port, directPort(d), plan.Port)
	step("Deploying %s to %s %s", name, server, errPalette.dim(fmt.Sprintf("(%s, port %d)", plan.Stack, port)))

	r, err := Connect(server)
	if err != nil {
		return err
	}
	source := gitSource(dir) // now, as the build takes a while
	tag := fmt.Sprintf("ship/%s:%s", name, time.Now().UTC().Format("20060102-150405"))

	args := []string{"deploy", "--app", name, "--image", tag, "--port", strconv.Itoa(port),
		"--timeout", o.timeout.String(), "--by", whoami()}
	if source != nil {
		b, _ := json.Marshal(source)
		args = append(args, "--source", string(b))
	}
	if ip := PublicIP(server); ip != "" {
		args = append(args, "--ip", ip)
	}
	if v := cmp.Or(o.domain, d.Domain); v != "" {
		args = append(args, "--domain", v)
	}
	if v := cmp.Or(o.health, d.Health); v != "" {
		args = append(args, "--health", v)
	}
	for _, v := range append(d.Volumes, o.volumes...) {
		args = append(args, "--volume", v)
	}
	for _, v := range d.Aliases {
		args = append(args, "--alias", v)
	}
	for _, v := range d.Redirects {
		args = append(args, "--redirect", v)
	}
	// like the memory limit: no paths means the whole domain
	paths, _ := json.Marshal(append([]string{}, d.Paths...))
	args = append(args, "--paths", string(paths))
	// and the public ports: without any, or `stop_first`, releases overlap again
	ports, _ := json.Marshal(append([]string{}, d.Ports...))
	args = append(args, "--ports", string(ports), "--stop-first", strconv.FormatBool(d.StopFirst))
	if v := cmp.Or(o.release, d.Release); v != "" {
		args = append(args, "--release-cmd", v)
	}
	// homebase.toml is the source of truth for the limit: no value removes it
	args = append(args, "--memory", cmp.Or(o.memory, d.Memory, "none"))
	args = append(args, "--password", strconv.FormatBool(bool(d.Password)))
	if d.Public != nil {
		args = append(args, "--public", strconv.FormatBool(*d.Public))
	}
	// the jobs too: one that is no longer in the file is removed
	jobs, err := json.Marshal(append([]proto.Job{}, d.Jobs...))
	if err != nil {
		return err
	}
	args = append(args, "--jobs", string(jobs))
	if d.Backup == nil {
		args = append(args, "--backup", "null")
	} else {
		paths, _ := json.Marshal(append([]string{}, *d.Backup...))
		args = append(args, "--backup", string(paths))
	}
	// what only the server knows, e.g. that another app has the domain or a path:
	// also before the build
	if err := r.Agent(nil, nil, append(args, "--check")...); err != nil {
		return err
	}
	required := slices.Clone(d.RequiredEnv)
	if bool(d.Password) && !slices.Contains(required, proto.PasswordEnv) {
		required = append(required, proto.PasswordEnv)
	}
	if err := checkRequiredEnv(r, name, required); err != nil {
		return err
	}

	remote := o.remoteBuild || d.Build == "remote"
	if !remote && exec.Command("docker", "info").Run() != nil {
		detail("Docker is not running on this machine, building on the server instead")
		remote = true
	}
	ctxInfo, err := inspectContext(dir, plan, remote)
	if err != nil {
		return err
	}
	what := "Image contents"
	if strings.HasPrefix(plan.Stack, "static") {
		what = "Published files"
	}
	step("%s: %s", what, ctxInfo)
	for _, w := range ctxInfo.Warnings {
		detail("! %s", w)
	}
	if remote {
		err = buildRemote(r, dir, plan, tag)
	} else {
		err = buildLocal(r, dir, plan, tag)
	}
	if err != nil {
		return err
	}

	step("Releasing")
	var res proto.DeployResult
	if err := r.Agent(nil, &res, args...); err != nil {
		return err
	}

	// The first deploy remembers the server and the flags, like the first
	// `homebase` remembers how to start the dev server.
	if !o.noSave && (firstDeploy || proj.FromShip) {
		if firstDeploy {
			d = &config.Deploy{Server: server, Domain: o.domain, Port: o.port, Health: o.health, Start: o.start,
				Volumes: o.volumes, Release: o.release, Memory: o.memory}
		}
		if proj.Name == "" {
			proj.Name = name
		} else if name != proj.Name {
			d.Name = name
		}
		verb := "Updated"
		if _, err := os.Stat(filepath.Join(dir, config.ProjectFile)); err != nil {
			verb = "Wrote"
		}
		if proj.FromShip {
			verb = "Moved ship.toml into"
		}
		proj.Deploy = d
		if err := proj.Save(dir); err != nil {
			return errf(CodeConfig, "", "write %s: %v", config.ProjectFile, err)
		}
		step("%s %s %s", verb, config.ProjectFile, errPalette.dim("(commit it: next time just run `homebase deploy`)"))
	}

	res.Warnings = append(ctxInfo.Warnings, res.Warnings...)
	// aliases are only removed explicitly: clients on them would break
	for _, a := range res.Aliases {
		if slices.Contains(d.Aliases, a) || slices.Contains(d.Redirects, a) {
			continue
		}
		what, add := "an alias", "add "
		if slices.Contains(res.Redirects, a) {
			what, add = "a redirect", "add --redirect "
		}
		res.Warnings = append(res.Warnings, fmt.Sprintf("%s is still %s on the server but not in %s; keep it there with `homebase alias %s%s`, or remove it with `homebase alias rm %s`", a, what, config.ProjectFile, add, a, a))
	}
	out := struct {
		proto.DeployResult
		Context *ContextInfo `json:"context"`
	}{res, ctxInfo}
	emit(out, func(u *UI) {
		u.OK("%s is live", res.App)
		u.KV("URL", res.URL+privateNote(u, res.Private))
		aliasLines(u, res.URL, res.Aliases, res.Redirects)
		pathLines(u, res.Paths, res.SharedWith)
		portLine(u, res.Ports)
		passwordLine(u, res.Password)
		u.KV("Release", res.Release.ID+u.p.dim(" · "+res.Release.Image))
		jobLines(u, res.Jobs)
		u.KV("Server", server)
		warnLines(u, res.Warnings)
		u.Hint("Check on it with", "homebase status --prod")
	})
	return nil
}

// directPort is the port of an app without a website, in $PORT and its private
// address: the first public TCP one.
func directPort(d *config.Deploy) int {
	if d.Public == nil || *d.Public {
		return 0
	}
	ports, _ := proto.CleanPorts(d.Ports)
	for _, p := range ports {
		if num, ok := strings.CutSuffix(p, "/tcp"); ok {
			n, _ := strconv.Atoi(num)
			return n
		}
	}
	return 0
}

// checkRequiredEnv fails if variables the app requires have no value on the server.
func checkRequiredEnv(r *Remote, app string, required []string) error {
	if len(required) == 0 {
		return nil
	}
	var res struct {
		Missing []string `json:"missing"`
	}
	if err := r.Agent(nil, &res, append([]string{"env", "missing", "--app", app}, required...)...); err != nil {
		return err
	}
	return missingEnvError(res.Missing)
}

func missingEnvError(missing []string) error {
	if len(missing) == 0 {
		return nil
	}
	target := " --prod" // the same app as this deploy's
	if flagApp != "" {
		target += " -a " + shellQuote(flagApp)
	}
	if flagServer != "" {
		target += " -s " + shellQuote(flagServer)
	}
	var hints, set []string
	for _, k := range missing {
		if k != "DATABASE_URL" {
			set = append(set, k)
		}
	}
	if len(set) == 1 {
		hints = append(hints, fmt.Sprintf("set it with `homebase env set %s%s`, which asks for the value, or `homebase env set --from-file %s=PATH%s`", set[0], target, set[0], target))
	} else if len(set) > 1 {
		cmd := "homebase env set"
		for _, k := range set {
			cmd += " --from-file " + k + "=PATH"
		}
		hints = append(hints, "set them with `"+cmd+target+"`, or one by one with `homebase env set KEY"+target+"`, which asks for the value")
	}
	if len(set) < len(missing) {
		hints = append(hints, "`homebase db add"+strings.TrimPrefix(target, " --prod")+"` creates a database and sets DATABASE_URL")
	}
	setting := "required_env"
	if slices.Contains(missing, proto.PasswordEnv) {
		hints = append(hints, "visitors log in as "+proto.PasswordUser+" with the value of "+proto.PasswordEnv)
		if setting = "password"; len(missing) > 1 {
			setting = "required_env and password"
		}
	}
	return errf(proto.CodeEnvMissing, strings.Join(hints, "; ")+"; then deploy again",
		"nothing was built: the server has no value for %s (%s in %s)", strings.Join(missing, ", "), setting, config.ProjectFile)
}

// checkDeploy finds mistakes in the [deploy] table.
func checkDeploy(d *config.Deploy, domain string) error {
	if _, err := proto.CleanPorts(d.Ports); err != nil {
		return err
	}
	if _, _, err := proto.PortHealth(d.Health); err != nil {
		return err
	}
	if _, err := proto.CleanPaths(d.Paths); err != nil {
		return err
	}
	if d.Public != nil && !*d.Public && len(d.Paths) > 0 {
		return errf(CodeConfig, "remove paths, or public = false", "an app with public = false has no domain to share")
	}
	if d.Public != nil && !*d.Public && cmp.Or(domain, d.Domain) != "" {
		return errf(CodeConfig, "remove domain, or public = false", "an app with public = false has no domain")
	}
	if d.Public != nil && !*d.Public && len(d.Redirects) > 0 {
		return errf(CodeConfig, "remove redirects, or public = false", "an app with public = false has no domain to redirect to")
	}
	for _, r := range d.Redirects {
		if slices.ContainsFunc(d.Aliases, func(a string) bool { return strings.EqualFold(a, r) }) {
			return errf(CodeConfig, "keep it in aliases to serve the app there, or in redirects to lead to the app's domain", "%s is in both aliases and redirects under [deploy]", r)
		}
	}
	if d.Public != nil && !*d.Public && bool(d.Password) {
		return errf(CodeConfig, "remove password, or public = false", "an app with public = false has no site to close with a password")
	}
	for i, k := range d.RequiredEnv {
		switch {
		case k == "" || strings.ContainsAny(k, "= \t\r\n") || strings.HasPrefix(k, "-"):
			return errf(CodeConfig, `list only names: required_env = ["API_KEY"]; the values go to the server with homebase env set`, "required_env under [deploy]: entry %d is not a variable name", i+1)
		case k == "PORT" || k == "DATA_DIR":
			return errf(CodeConfig, "remove it from required_env", "homebase sets %s itself", k)
		}
	}
	if d.Backup != nil {
		for _, p := range *d.Backup {
			in := false
			for _, v := range d.Volumes {
				v, p := strings.TrimSuffix(v, "/"), strings.TrimSuffix(p, "/")
				in = in || p == v || strings.HasPrefix(p, v+"/")
			}
			if !in {
				return errf(CodeConfig, "only files in volumes outlive a deploy; list the folder in volumes, too", "backup path %q is not in one of the volumes under [deploy]", p)
			}
		}
	}
	seen := map[string]bool{}
	for _, j := range d.Jobs {
		switch {
		case j.Name == "":
			return errf(CodeConfig, `give it one: name = "daily"`, "a job under [[deploy.jobs]] has no name")
		case seen[j.Name]:
			return errf(CodeConfig, "", "two jobs are called %q", j.Name)
		case j.Command == "":
			return errf(CodeConfig, "", "job %q has no command", j.Name)
		}
		seen[j.Name] = true
		if _, err := schedule.Calendar(j.Schedule, j.Timezone); err != nil {
			return errf(CodeConfig, `use e.g. schedule = "0 5 * * *" and timezone = "Europe/Belgrade"`, "job %q: %v", j.Name, err)
		}
		if j.Timeout != "" {
			if t, err := time.ParseDuration(j.Timeout); err != nil || t < time.Second {
				return errf(CodeConfig, `use a duration like "30m" or "4h"`, "job %q: invalid timeout %q", j.Name, j.Timeout)
			}
		}
	}
	return nil
}

// generatedFiles writes the generated Dockerfile (and a default ignore file if
// the project has none) to a temp dir, returning the Dockerfile path.
func generatedFiles(dir string, plan *detect.Plan) (string, func(), error) {
	tmp, err := os.MkdirTemp("", "homebase-build-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { os.RemoveAll(tmp) }
	df := filepath.Join(tmp, "Dockerfile")
	if err := os.WriteFile(df, []byte(plan.Generated), 0o644); err != nil {
		cleanup()
		return "", nil, err
	}
	if _, err := os.Stat(filepath.Join(dir, ".dockerignore")); err != nil {
		// BuildKit reads <Dockerfile>.dockerignore next to the Dockerfile
		os.WriteFile(df+".dockerignore", []byte(plan.Ignore), 0o644)
	}
	return df, cleanup, nil
}

func buildLocal(r *Remote, dir string, plan *detect.Plan, tag string) error {
	df := filepath.Join(dir, plan.Dockerfile)
	if plan.Generated != "" {
		var cleanup func()
		var err error
		if df, cleanup, err = generatedFiles(dir, plan); err != nil {
			return err
		}
		defer cleanup()
	}
	step("Building the image for linux/%s", r.Arch)
	cmd := exec.Command("docker", "buildx", "build", "--pull", "--platform", "linux/"+r.Arch,
		"-f", df, "-t", tag, "--load", "--progress", "plain", dir)
	var logs strings.Builder
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	if !jsonOut {
		cmd.Stdout = io.MultiWriter(&logs, dimWriter{})
		cmd.Stderr = cmd.Stdout
	}
	if err := cmd.Run(); err != nil {
		return &proto.Error{Code: proto.CodeBuild, Message: "docker build failed", Hint: "fix the build error; run `docker build .` locally to reproduce", Logs: lastLines(logs.String(), 40)}
	}

	size := ""
	if out, err := exec.Command("docker", "image", "inspect", "--format", "{{.Size}}", tag).Output(); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64); err == nil {
			size = " " + errPalette.dim("("+humanBytes(n)+" uncompressed)")
		}
	}
	step("Uploading the image%s", size)
	err := r.LoadImage(tag)
	exec.Command("docker", "rmi", tag).Run()
	return err
}

func buildRemote(r *Remote, dir string, plan *detect.Plan, tag string) error {
	step("Uploading the source and building on the server")
	dockerfile := plan.Dockerfile
	var extra map[string][]byte
	if plan.Generated != "" {
		dockerfile = ".homebase.Dockerfile"
		extra = map[string][]byte{dockerfile: []byte(plan.Generated)}
	}
	patterns, err := ignorePatterns(dir, plan, true)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(writeContext(pw, dir, patterns, extra)) }()
	return r.Agent(pr, nil, "build", "--tag", tag, "--dockerfile", dockerfile)
}

// writeContext writes dir as a gzipped tar, leaving out paths matched by patterns.
func writeContext(w io.Writer, dir string, patterns []string, extra map[string][]byte) error {
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := walkContext(dir, patterns, func(rel string, d fs.DirEntry) error {
		fi, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if fi.Mode()&fs.ModeSymlink != 0 {
			link, _ = os.Readlink(filepath.Join(dir, rel))
		}
		hdr, err := tar.FileInfoHeader(fi, link)
		if err != nil {
			return nil // sockets etc.
		}
		hdr.Name = rel
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if fi.Mode().IsRegular() {
			f, err := os.Open(filepath.Join(dir, rel))
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(tw, f)
			return err
		}
		return nil
	}, nil)
	if err != nil {
		return err
	}
	for name, b := range extra {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(b)), ModTime: time.Now()})
		tw.Write(b)
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
