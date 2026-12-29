package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

const (
	portRangeStart = proto.AppPortStart
	portRangeEnd   = proto.AppPortEnd
)

func cmdDeploy(args []string) (any, error) {
	fs := newFlags("deploy")
	name := fs.String("app", "", "")
	image := fs.String("image", "", "")
	port := fs.Int("port", 0, "container port")
	domain := fs.String("domain", "", "")
	health := fs.String("health", "", "")
	releaseCmd := fs.String("release-cmd", "", "command run in the new image before traffic switches")
	memory := fs.String("memory", "", `memory limit like "256m"; "none" removes it`)
	var volumes, aliases stringList
	fs.Var(&volumes, "volume", "container path backed by a persistent volume (repeatable)")
	fs.Var(&aliases, "alias", "another domain for the app (repeatable); aliases are only added here, `alias rm` removes them")
	pathsJSON := fs.String("paths", "", "the only paths the app answers on its domains, as JSON; [] = all")
	portsJSON := fs.String("ports", "", "public ports that go straight to the container, as JSON; [] = none")
	stopFirst := fs.String("stop-first", "", `"true": stop the old release before the new one starts; "" keeps what the app has`)
	check := fs.Bool("check", false, "only check the settings (before the image is built)")
	public := fs.String("public", "", `"true", "false", or "" to keep what the app has (a new app is public)`)
	jobsJSON := fs.String("jobs", "", "scheduled jobs as JSON; they replace the app's jobs")
	backupJSON := fs.String("backup", "", "paths in volumes to back up, as JSON; null: not decided")
	ip := fs.String("ip", "", "")
	timeout := fs.Duration("timeout", 60*time.Second, "")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	if err := checkAppName(*name); err != nil {
		return nil, err
	}
	if (*image == "" || *port <= 0) && !*check {
		return nil, proto.Errf(proto.CodeUsage, "", "deploy needs --image and --port")
	}
	if !*check && !imageExists(*image) {
		return nil, proto.Errf(proto.CodeUpload, "", "image %s is not present on the server", *image)
	}
	cfg, err := loadServer(*ip)
	if err != nil {
		return nil, err
	}
	if !*check {
		unlock, err := lockApp(*name)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}

	a, err := loadApp(*name)
	var pe *proto.Error
	if errors.As(err, &pe) && pe.Code == proto.CodeNotFound {
		if owner := dataOwner(*name); owner != "" {
			return nil, renamedError(*name, owner)
		}
		a, err = &proto.App{Name: *name, HealthPath: "/"}, nil
	}
	if err != nil {
		return nil, err
	}
	var warnings []string
	if a.Private != (*public == "false") && *public != "" {
		a.Private = !a.Private
		if a.Private && a.Domain != "" && a.Current != nil {
			warnings = append(warnings, "the app is private now: "+strings.Join(append([]string{a.Domain}, a.Aliases...), ", ")+" no longer reaches it")
		}
		a.Aliases = nil // domains and private names don't mix
	}
	if *pathsJSON != "" {
		var paths []string
		if err := json.Unmarshal([]byte(*pathsJSON), &paths); err != nil {
			return nil, proto.Errf(proto.CodeUsage, "", "invalid --paths: %v", err)
		}
		if a.Paths, err = proto.CleanPaths(paths); err != nil {
			return nil, err
		}
	}
	if a.Private {
		if *domain != "" {
			return nil, proto.Errf(proto.CodeConfig, "remove the domain, or public = false", "a private app has no domain")
		}
		if err := checkPrivateName(a.Name); err != nil {
			return nil, err
		}
		if len(a.Paths) > 0 {
			return nil, proto.Errf(proto.CodeConfig, "remove `paths`, or public = false", "a private app has no domain to share")
		}
		a.Domain, a.TLS = "", false
	} else if *domain != "" {
		a.Domain = normDomain(*domain)
		if err := checkDomain(a.Domain); err != nil {
			return nil, err
		}
	}
	if a.Domain == "" && !a.Private {
		if a.Domain, err = defaultDomain(cfg, a.Name); err != nil {
			return nil, err
		}
	}
	// a domain that was an alias and is now the main one stays only once
	a.Aliases = slices.DeleteFunc(a.Aliases, func(d string) bool { return d == a.Domain })
	if _, err := addAliases(a, aliases); err != nil {
		return nil, err
	}
	if err := checkDomainsFree(a); err != nil {
		return nil, err
	}
	if *health != "" {
		if _, _, err := proto.PortHealth(*health); err != nil {
			return nil, err
		}
		a.HealthPath = *health
	}
	if *portsJSON != "" {
		var ports []string
		if err := json.Unmarshal([]byte(*portsJSON), &ports); err != nil {
			return nil, proto.Errf(proto.CodeUsage, "", "invalid --ports: %v", err)
		}
		if a.Ports, err = proto.CleanPorts(ports); err != nil {
			return nil, err
		}
	}
	if err := checkPortsFree(a); err != nil {
		return nil, err
	}
	if *stopFirst != "" {
		a.StopFirst = *stopFirst == "true"
	}
	switch {
	case *memory == "none":
		a.Memory = ""
	case *memory != "":
		if !memoryRe.MatchString(*memory) || memoryBytes(*memory) < 6<<20 {
			return nil, proto.Errf(proto.CodeConfig, `use a size like "256m" or "1g" (at least 6m)`, "invalid memory limit %q", *memory)
		}
		a.Memory = strings.ToLower(*memory)
	}
	if err := addVolumes(a, volumes); err != nil {
		return nil, err
	}
	if *jobsJSON != "" {
		var jobs []proto.Job
		if err := json.Unmarshal([]byte(*jobsJSON), &jobs); err != nil {
			return nil, proto.Errf(proto.CodeUsage, "", "invalid --jobs: %v", err)
		}
		if err := checkJobs(jobs); err != nil {
			return nil, err
		}
		a.Jobs = jobs
	}
	if *backupJSON != "" {
		var paths []string
		if err := json.Unmarshal([]byte(*backupJSON), &paths); err != nil {
			return nil, proto.Errf(proto.CodeUsage, "", "invalid --backup: %v", err)
		}
		if paths != nil {
			if paths, err = cleanBackupPaths(a, paths); err != nil {
				return nil, err
			}
		}
		for _, p := range a.BackupPaths {
			if !slices.ContainsFunc(paths, func(n string) bool { return p == n || strings.HasPrefix(p, n+"/") }) {
				warnings = append(warnings, p+" is no longer backed up: it is not in `backup` in homebase.toml")
			}
		}
		a.BackupPaths = paths
	}
	if *check {
		return map[string]string{"app": a.Name}, nil
	}
	res, err := release(cfg, a, *image, *port, *timeout, *releaseCmd)
	if err != nil {
		return nil, err
	}
	if err := syncJobs(a); err != nil {
		warnings = append(warnings, "the app is live, but its jobs could not be scheduled: "+err.Error())
	}
	if len(a.BackupPaths) > 0 {
		if !backupsEnabled() {
			if err := enableBackups(""); err != nil {
				warnings = append(warnings, "the app is live, but nightly backups could not be turned on: "+err.Error())
			}
		}
		if len(readBackupState().Copies) == 0 {
			warnings = append(warnings, "backups run every night, but stay on the server: run `homebase backup` once on the Mac that should keep copies")
		}
	}
	res.Jobs = jobStatuses(a, 0)
	res.Warnings = append(warnings, res.Warnings...)
	return res, nil
}

// addVolumes adds container paths to the app's persistent volumes. They are
// only ever added: dropping one from homebase.toml must not hide data.
func addVolumes(a *proto.App, volumes []string) error {
	for _, v := range volumes {
		if !path.IsAbs(v) || path.Clean(v) == "/" {
			return proto.Errf(proto.CodeConfig, `use absolute paths like "/data"`, "invalid volume path %q", v)
		}
		if v = path.Clean(v); !slices.Contains(a.Volumes, v) {
			a.Volumes = append(a.Volumes, v)
		}
	}
	return nil
}

func defaultDomain(cfg *serverConfig, app string) (string, error) {
	if cfg.BaseDomain != "" {
		return app + "." + cfg.BaseDomain, nil
	}
	if ip := net.ParseIP(cfg.PublicIP); ip != nil && ip.To4() != nil {
		return app + "." + strings.ReplaceAll(cfg.PublicIP, ".", "-") + ".sslip.io", nil
	}
	return "", proto.Errf(proto.CodeConfig, "pass --domain, or set a domain for the server with `homebase server add <host> --domain example.com`", "cannot pick a default domain: server public IP is unknown")
}

// release starts image as a new container next to the current one, waits until
// it is healthy, points the proxy at it and only then removes the old container.
// An app that StopsFirst has the old one stopped before anything of the new one
// runs; it is started again if the new one fails at any point.
func release(cfg *serverConfig, a *proto.App, image string, containerPort int, timeout time.Duration, releaseCmd string) (*proto.DeployResult, error) {
	envFile, err := ensureEnvFile(a.Name)
	if err != nil {
		return nil, err
	}
	if err := ensureNetwork(); err != nil {
		return nil, err
	}
	rel := proto.Release{
		ID:            time.Now().UTC().Format("20060102-150405"),
		Image:         image,
		ContainerPort: containerPort,
		DeployedAt:    time.Now().UTC(),
	}
	rel.Container = "ship-" + a.Name + "-" + rel.ID
	if a.Current != nil && a.Current.Container == rel.Container {
		rel.Container += "b"
	}

	if a.Seeded && a.Current == nil {
		if err := ownSeededVolumes(a, image); err != nil {
			return nil, err
		}
	}

	var old *stopped
	if a.StopsFirst() {
		// once the app is down, finish also when the connection drops
		signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
		removeLeftovers(a)
		if a.Current != nil {
			if old, err = stopCurrent(a); err != nil {
				pruneImages(a)
				return nil, err
			}
		}
	}
	unlockPorts, unlockProxy := func() {}, func() {}
	fail := func(err error) (*proto.DeployResult, error) {
		discard(a, rel.Container)
		if old != nil {
			unlockPorts()
			unlockProxy()
			err = old.startAgain(err)
		}
		return nil, err
	}

	if releaseCmd != "" {
		if err := runReleaseCommand(a, rel, envFile, releaseCmd); err != nil {
			return fail(err)
		}
	}

	// after the release command: a long migration must not hold up other deploys
	if unlock, err := lockPorts(); err != nil {
		return fail(err)
	} else {
		unlockPorts = unlock
	}
	defer unlockPorts()
	hostPort, err := allocPort(a)
	if err != nil {
		return fail(err)
	}
	rel.HostPort = hostPort
	progress("Starting container %s (port %d → %d)", rel.Container, hostPort, containerPort)
	restart := "unless-stopped"
	if old != nil {
		restart = "no" // until it is live, see stopCurrent
	}
	args := []string{"--restart", restart,
		"--label", "ship.app=" + a.Name,
		"--label", "ship.release=" + rel.ID,
		"-p", fmt.Sprintf("127.0.0.1:%d:%d", hostPort, containerPort),
		"--log-opt", "max-size=10m", "--log-opt", "max-file=3"}
	if a.Memory != "" {
		args = append(args, "--memory", a.Memory, "--memory-swap", a.Memory)
	}
	args = append(args, publicPorts(a)...)
	args = append(args, containerEnv(a, envFile, containerPort)...)
	out, err := createContainer(rel.Container, releaseOf(a), append(args, image)...)
	if err == nil && len(a.Ports) > 0 {
		out, err = startPublic(rel.Container)
	} else if err == nil {
		out, err = combined("docker", "start", rel.Container)
	}
	unlockPorts()
	if err != nil {
		return fail(&proto.Error{Code: proto.CodeContainer, Message: "the container did not start", Logs: tail(out, 20)})
	}

	progress("Waiting for the app to answer on %s (timeout %s)", a.HealthPath, timeout)
	if err := waitHealthy(&rel, a.HealthPath, timeout); err != nil {
		err.Logs = containerLogs(rel.Container, 60)
		return fail(err)
	}

	if unlock, err := lockProxy(); err != nil {
		return fail(err)
	} else {
		unlockProxy = unlock
	}
	defer unlockProxy()
	var warnings []string
	if a.Private {
		// from here on the new release answers at the private address; the old
		// one leaves it when it stops
		if err := publish(rel.Container, a); err != nil {
			return fail(err)
		}
		a.URL, a.TLS = privateURL(a.Name, containerPort), false
		if a.Current != nil && a.Current.ContainerPort != containerPort {
			warnings = append(warnings, fmt.Sprintf("the port changed from %d to %d: the address is now %s", a.Current.ContainerPort, containerPort, a.URL))
		}
		if was, lerr := loadApp(a.Name); lerr == nil && !was.Private {
			err = unroute(cfg, was)
		}
		a.CertByShip = false
	} else {
		err = route(cfg, a, hostPort) // if it fails, the old route is still there
	}
	if err != nil {
		return fail(err)
	}

	was, previous := a.Current, a.Previous
	if was != nil && was.Image != image {
		a.Previous = was
	}
	a.Current = &rel
	a.Seeded = false
	a.UpdatedAt = time.Now().UTC()
	if err := saveApp(a); err != nil {
		if old == nil {
			return nil, err
		}
		a.Current, a.Previous = was, previous
		if !a.Private {
			route(cfg, a, was.HostPort)
		}
		return fail(err)
	}
	unlockProxy()
	if old != nil {
		combined("docker", "update", "--restart", "unless-stopped", rel.Container)
	}
	if was != nil {
		progress("Removing previous container %s", was.Container)
		combined("docker", "stop", "-t", "15", was.Container)
		combined("docker", "rm", was.Container)
	}
	if !a.Private {
		unpublish(a.Name) // it may have been private
		warnings = routeTLS(cfg, a)
		if err := saveApp(a); err != nil {
			return nil, err
		}
	}
	pruneImages(a)
	return &proto.DeployResult{App: a.Name, Private: a.Private, URL: a.URL, Domain: a.Domain, Aliases: a.Aliases, Paths: a.Paths, Ports: a.Ports, SharedWith: sharedWith(a), TLS: a.TLS, Release: rel, Warnings: warnings}, nil
}

// containerEnv returns the docker run flags shared by the app container and its
// release command: network, env, and persistent volumes.
func containerEnv(a *proto.App, envFile string, containerPort int) []string {
	args := []string{"--network", shipNetwork, "--env-file", envFile, "-e", "PORT=" + strconv.Itoa(containerPort)}
	for _, v := range a.Volumes {
		args = append(args, "-v", volumeName(volumePrefix(a), v)+":"+v)
	}
	if len(a.Volumes) > 0 {
		args = append(args, "-e", "DATA_DIR="+a.Volumes[0])
	}
	return args
}

var volumeSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

// volumeName maps a container path to a docker volume: /data → ship-<app>-data.
// app is volumePrefix(a): a renamed app keeps the volumes of its old name.
func volumeName(app, p string) string {
	return "ship-" + app + "-" + strings.Trim(volumeSlugRe.ReplaceAllString(strings.ToLower(p), "-"), "-")
}

// runReleaseCommand runs cmd (e.g. migrations) once in the new image with the
// app's env and volumes. The old release keeps serving if it fails.
func runReleaseCommand(a *proto.App, rel proto.Release, envFile, cmd string) error {
	progress("Running release command: %s", cmd)
	name := "ship-" + a.Name + "-release-" + rel.ID
	args := append([]string{"--label", "ship.app=" + a.Name},
		containerEnv(a, envFile, rel.ContainerPort)...)
	args = append(args, "--entrypoint", "sh", rel.Image, "-c", cmd)
	ctx, cancel := context.WithTimeout(context.Background(), releaseLimit)
	defer cancel()
	defer combined("docker", "rm", "-f", name)
	text, err := createContainer(name, releaseOf(a), args...)
	out := []byte(text)
	if err == nil {
		out, err = exec.CommandContext(ctx, "docker", "start", "-a", name).CombinedOutput()
	}
	if err != nil {
		msg := "release command failed"
		if ctx.Err() != nil {
			msg = "release command timed out after " + releaseLimit.String()
		}
		return &proto.Error{Code: proto.CodeRelease, Message: msg, Hint: "the previous release is still serving; fix the command or the code and redeploy", Logs: tail(string(out), 40)}
	}
	for _, line := range strings.Split(strings.TrimSpace(tail(string(out), 10)), "\n") {
		if line != "" {
			progress("  %s", line)
		}
	}
	return nil
}

type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

func waitHealthy(rel *proto.Release, health string, timeout time.Duration) *proto.Error {
	hint := "check the logs below; the app must listen on 0.0.0.0 and the port given by $PORT (or pass --port)"
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err := inspectContainer(rel.Container)
		if err != nil {
			return proto.Errf(proto.CodeContainer, hint, "container disappeared: %v", err)
		}
		if st.OOMKilled {
			return proto.Errf(proto.CodeContainer, "raise `memory` in homebase.toml [deploy] (or remove the limit) and redeploy", "container ran out of memory during startup")
		}
		if st.Status == "exited" || st.Status == "dead" {
			return proto.Errf(proto.CodeContainer, hint, "container exited with code %d", st.ExitCode)
		}
		if st.Restarts > 0 {
			return proto.Errf(proto.CodeContainer, hint, "container crashed on start (restarted %d times)", st.Restarts)
		}
		if healthy(rel, health) {
			return nil
		}
		time.Sleep(time.Second)
	}
	if kind, port, _ := proto.PortHealth(health); kind != "" {
		return proto.Errf(proto.CodeHealth, "check the logs below; the app must listen on 0.0.0.0", "the app did not accept a %s connection on port %d within %s", strings.ToUpper(kind), port, timeout)
	}
	return proto.Errf(proto.CodeHealth, hint, "app did not answer HTTP on %s within %s", health, timeout)
}

func ensureEnvFile(app string) (string, error) {
	dir := appDir(app)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, "env")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return "", err
	}
	f.Close()
	return path, nil
}

// lockPorts serializes picking a host port, waiting for its turn. A port is
// taken only once the container has started, so the caller holds the lock from
// allocPort until then: otherwise a deploy of another app in that moment would
// pick the same port.
func lockPorts() (func(), error) { return lockServer("ports.lock") }

// allocPort picks a free host port. The caller holds lockPorts.
func allocPort(a *proto.App) (int, error) {
	used := map[int]bool{}
	apps, _ := listApps()
	for _, o := range apps {
		for _, r := range []*proto.Release{o.Current, o.Previous} {
			if r != nil {
				used[r.HostPort] = true
			}
		}
	}
	if a.Current != nil {
		used[a.Current.HostPort] = true
	}
	for p := portRangeStart; p <= portRangeEnd; p++ {
		if !used[p] && portFree(p) {
			return p, nil
		}
	}
	return 0, proto.Errf(proto.CodeContainer, "", "no free ports in %d-%d", portRangeStart, portRangeEnd)
}

// discard removes a release that failed to go live, including its image.
func discard(a *proto.App, container string) {
	combined("docker", "rm", "-f", container)
	pruneImages(a)
}

// pruneImages keeps only the current and previous image of the app.
func pruneImages(a *proto.App) {
	out, err := output("docker", "images", "ship/"+a.Name, "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return
	}
	keep := map[string]bool{}
	for _, r := range []*proto.Release{a.Current, a.Previous} {
		if r != nil {
			keep[r.Image] = true
		}
	}
	for _, img := range strings.Fields(out) {
		if !keep[img] {
			combined("docker", "rmi", img)
		}
	}
}
