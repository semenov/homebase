package agent

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

func cmdBuild(args []string) (any, error) {
	fs := newFlags("build")
	tag := fs.String("tag", "", "")
	dockerfile := fs.String("dockerfile", "Dockerfile", "")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(*tag, "ship/") {
		return nil, proto.Errf(proto.CodeUsage, "", "build needs --tag ship/<app>:<id>")
	}
	// build context arrives as a tar stream on stdin; --pull so a cached base
	// image (node:22-alpine etc.) picks up security releases
	cmd := exec.Command("docker", "build", "--pull", "-t", *tag, "-f", *dockerfile, "-")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return nil, proto.Errf(proto.CodeBuild, "see the build output above", "docker build failed: %v", err)
	}
	// builds on the server leave intermediate images and cache behind; keep the
	// last week's cache so rebuilds stay fast, drop the rest
	combined("docker", "image", "prune", "-f")
	combined("docker", "builder", "prune", "-f", "--filter", "until=168h")
	return map[string]string{"image": *tag}, nil
}

func cmdHasImage(args []string) (any, error) {
	fs := newFlags("has-image")
	image := fs.String("image", "", "")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	return map[string]bool{"exists": imageExists(*image)}, nil
}

// appStatus tells how an app is. all are the apps on the server.
func appStatus(a *proto.App, all []*proto.App) *proto.AppStatus {
	st := &proto.AppStatus{App: *a, State: "stopped"}
	st.History = nil // see cmdReleases
	st.Password, st.PasswordHash = a.PasswordHash != "", ""
	st.Database, _ = loadDB(a.Name)
	st.Jobs = jobStatuses(a, 0)
	st.Backup = backupStatus(a)
	st.SharedWith = sharedWith(a, all)
	if a.Current == nil {
		return st
	}
	if cs, err := inspectContainer(a.Current.Container); err == nil {
		st.State, st.Restarts = cs.Status, cs.Restarts
		st.OOMKills = oomKills(a.Current.Container, a.Current.DeployedAt)
		st.Healthy = cs.Status == "running" && healthy(a.Current, a.HealthPath)
	}
	return st
}

func cmdStatus(args []string) (any, error) {
	fs := newFlags("status")
	name := fs.String("app", "", "")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	a, err := loadApp(*name)
	if err != nil {
		return nil, err
	}
	all, _ := listApps()
	st := appStatus(a, all)
	fillResources([]*proto.AppStatus{st}, nil)
	return st, nil
}

func cmdList(args []string) (any, error) {
	cfg, err := readServerConfig()
	if err != nil {
		cfg = &serverConfig{}
	}
	apps, err := listApps()
	if err != nil {
		return nil, err
	}
	out := struct {
		Server *proto.ServerInfo  `json:"server"`
		Apps   []*proto.AppStatus `json:"apps"`
	}{Apps: make([]*proto.AppStatus, len(apps))}
	parallel(len(apps)+1, func(i int) {
		if i == len(apps) {
			out.Server = serverInfo(cfg, len(apps))
			return
		}
		out.Apps[i] = appStatus(apps[i], apps)
	})
	fillResources(out.Apps, out.Server)
	hostResources(out.Server)
	return out, nil
}

func cmdLogs(args []string) error {
	fs := newFlags("logs")
	name := fs.String("app", "", "")
	lines := fs.Int("n", 100, "")
	follow := fs.Bool("f", false, "")
	since := fs.String("since", "", "")
	relID := fs.String("release", "", "a release of the history")
	previous := fs.Bool("previous", false, "the release before the current one")
	if err := parse(fs, args); err != nil {
		return err
	}
	a, err := loadApp(*name)
	if err != nil {
		return err
	}
	rel := a.Current
	if *previous {
		past := pastReleases(a)
		if len(past) == 0 {
			return proto.Errf(proto.CodeNoPrevious, "", "app %q has no release before the current one", *name)
		}
		rel = past[0]
	} else if *relID != "" {
		if rel, err = findRelease(a, *relID); err != nil {
			return err
		}
	}
	if rel == nil {
		return proto.Errf(proto.CodeNotFound, "", "app %q has no running release", *name)
	}
	if rel != a.Current {
		if *follow || *since != "" {
			return proto.Errf(proto.CodeUsage, "use only -n with it", "release %s no longer runs: its log has an end", rel.ID)
		}
		return printReleaseLog(os.Stdout, a.Name, rel, *lines)
	}
	dargs := []string{"logs", "--timestamps", "--tail", strconv.Itoa(*lines)}
	if *follow {
		dargs = append(dargs, "-f")
	}
	if *since != "" {
		dargs = append(dargs, "--since", *since)
	}
	cmd := exec.Command("docker", append(dargs, rel.Container)...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stdout
	return cmd.Run()
}

func cmdRollback(args []string) (any, error) {
	fs := newFlags("rollback")
	to := fs.String("to", "", "the release to go back to; default: the previous version")
	return redeploy(fs, args, func(a *proto.App) (*proto.Release, error) {
		rel, err := rollbackTarget(a, *to)
		if err != nil {
			return nil, err
		}
		progress("Rolling back to %s", rel.Image)
		return &proto.Release{Image: rel.Image, ContainerPort: rel.ContainerPort, Source: rel.Source,
			Kind: proto.ReleaseRollback, RollbackOf: rel.ID}, nil
	})
}

func cmdRestart(args []string) (any, error) {
	return redeploy(newFlags("restart"), args, func(a *proto.App) (*proto.Release, error) {
		if a.Current == nil {
			return nil, proto.Errf(proto.CodeNotFound, "", "app %q has no release", a.Name)
		}
		return restartOf(a), nil
	})
}

// restartOf is the current version as a new release.
func restartOf(a *proto.App) *proto.Release {
	return &proto.Release{Image: a.Current.Image, ContainerPort: a.Current.ContainerPort, Source: a.Current.Source,
		Kind: proto.ReleaseRestart}
}

// redeploy releases an image the app already has.
func redeploy(fs *flag.FlagSet, args []string, pick func(*proto.App) (*proto.Release, error)) (any, error) {
	app := fs.String("app", "", "")
	timeout := fs.Duration("timeout", 60*time.Second, "")
	by := fs.String("by", "", "who does it, for the history")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	cfg, err := loadServer("")
	if err != nil {
		return nil, err
	}
	a, unlock, err := takeApp(*app)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rel, err := pick(a)
	if err != nil {
		return nil, err
	}
	rel.By = *by
	return release(cfg, a, *rel, *timeout, "")
}

func cmdDestroy(args []string) (any, error) {
	fs := newFlags("destroy")
	name := fs.String("app", "", "")
	data := fs.Bool("data", false, "also delete volumes and the database")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	a, unlock, err := takeApp(*name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	removeJobs(a.Name, nil) // running ones end with their containers below
	progress("Removing containers")
	ids, _ := output("docker", "ps", "-aq", "--filter", "label=ship.app="+a.Name)
	rm := strings.Fields(ids)
	if a.Current != nil {
		if _, err := inspectContainer(a.Current.Container); err == nil {
			rm = append(rm, a.Current.Container) // labeled with the old name if the app was renamed
		}
	}
	if len(rm) > 0 {
		combined("docker", append([]string{"rm", "-f"}, rm...)...)
	}
	if cfg, err := readServerConfig(); err == nil {
		progress("Removing %s route", cfg.proxy())
		unlockProxy, err := lockProxy()
		if err != nil {
			return nil, err
		}
		defer unlockProxy()
		if err := unroute(cfg, a); err != nil {
			return nil, err
		}
		// other apps' routes are made from the records, so this one is saved
		// without its release before anyone else changes the proxy
		clearReleases(a)
		a.Jobs, a.UpdatedAt = nil, time.Now().UTC()
		if err := saveApp(a); err != nil {
			return nil, err
		}
		unlockProxy()
	}
	unpublish(a.Name)
	progress("Removing images")
	if imgs, _ := output("docker", "images", "ship/"+a.Name, "--format", "{{.Repository}}:{{.Tag}}"); strings.TrimSpace(imgs) != "" {
		combined("docker", append([]string{"rmi"}, strings.Fields(imgs)...)...)
	}

	res := map[string]any{"app": a.Name, "destroyed": true, "data_deleted": *data}
	db, _ := loadDB(a.Name)
	volumes := volumeNames(a)
	os.RemoveAll(releasesDir(a.Name)) // the logs
	if !*data {
		// keep the app record (without releases), env, database and volumes so a
		// later deploy picks them up again and `destroy --data` can still find them
		clearReleases(a)
		a.Jobs, a.UpdatedAt = nil, time.Now().UTC()
		if err := saveApp(a); err != nil {
			return nil, err
		}
		if len(volumes) > 0 {
			res["kept_volumes"] = volumes
		}
		if db != nil {
			res["kept_database"] = db.Name
		}
		return res, nil
	}
	if db != nil {
		b, err := backupDB(a.Name, db)
		if err != nil {
			return nil, err
		}
		progress("Final backup: %s", b.Path)
		res["final_backup"] = b.Path
		progress("Dropping database %s", db.Name)
		if err := dropDB(a.Name, db); err != nil {
			return nil, err
		}
	}
	var warnings []string
	for _, v := range volumes {
		progress("Removing volume %s", v)
		if out, err := combined("docker", "volume", "rm", "-f", v); err != nil { // -f: it may never have been created
			warnings = append(warnings, fmt.Sprintf("the volume %s is still there; delete it on the server with docker volume rm %s (%s)", v, v, tail(out, 1)))
		}
	}
	if len(warnings) > 0 {
		res["warnings"] = warnings
	}
	if err := os.RemoveAll(appDir(a.Name)); err != nil {
		return nil, err
	}
	if backupsEnabled() { // its backups stay
		updateBackupState(func(st *backupState) { delete(st.Apps, backupID(a)) })
	}
	return res, nil
}
