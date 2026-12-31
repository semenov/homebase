package agent

import (
	"bufio"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/semenov/homebase/internal/proto"
)

// The app's record lists the releases before the current one (History), so that
// `homebase releases` can tell who deployed what, and `rollback` can go back to
// any of them. Their images stay, and what their containers printed is in
// releases/<id>.log.gz: the containers themselves are removed.

const (
	keepVersions = 5 // images per app, with the current one
	keepRepeats  = 5 // restarts, and releases of a version that ran again later
)

func releasesDir(app string) string    { return filepath.Join(appDir(app), "releases") }
func releaseLog(app, id string) string { return filepath.Join(releasesDir(app), id+".log.gz") }

// pastReleases are the ones before the current, newest first. A record from
// before there was a history, or changed by an older shipd, has only Previous.
func pastReleases(a *proto.App) []*proto.Release {
	if len(a.History) == 0 && a.Previous != nil {
		return []*proto.Release{a.Previous}
	}
	return a.History
}

// allReleases are the current one, if any, and those before it.
func allReleases(a *proto.App) []*proto.Release {
	past := pastReleases(a)
	if a.Current == nil {
		return past
	}
	return append([]*proto.Release{a.Current}, past...)
}

// setCurrent makes rel the app's release and moves the one it had to the history.
func setCurrent(a *proto.App, rel *proto.Release) {
	past := allReleases(a)
	if a.Current != nil && a.Current.Image != rel.Image {
		a.Previous = a.Current
	}
	a.Current = rel
	a.History = trimReleases(append([]*proto.Release{rel}, past...))[1:]
}

// trimReleases drops the oldest of the releases (newest first): it keeps
// keepVersions images, and only a few of the restarts and rollbacks among them,
// so that an app that is restarted often doesn't lose its older versions.
func trimReleases(all []*proto.Release) []*proto.Release {
	var kept []*proto.Release
	images := map[string]bool{}
	repeats := 0
	for _, r := range all {
		switch {
		case !images[r.Image] && len(images) == keepVersions:
			return kept
		case r.Kind == proto.ReleaseRestart || images[r.Image]:
			if repeats == keepRepeats {
				continue
			}
			repeats++
		default:
			images[r.Image] = true
		}
		kept = append(kept, r)
	}
	return kept
}

// clearReleases empties the record of an app that is removed.
func clearReleases(a *proto.App) { a.Current, a.Previous, a.History = nil, nil, nil }

// pruneReleases removes the images and logs of releases the app no longer
// lists. When the disk is nearly full it keeps only the current image and the
// previous one, as releases must go on.
func pruneReleases(a *proto.App) {
	images, logs := map[string]bool{}, map[string]bool{}
	full := diskNearlyFull()
	for _, r := range allReleases(a) {
		logs[filepath.Base(releaseLog(a.Name, r.ID))] = true
		images[r.Image] = !full || usesImage(a, r.Image)
	}
	if out, err := output("docker", "images", "ship/"+a.Name, "--format", "{{.Repository}}:{{.Tag}}"); err == nil {
		for _, img := range strings.Fields(out) {
			if !images[img] {
				combined("docker", "rmi", img)
			}
		}
	}
	entries, _ := os.ReadDir(releasesDir(a.Name))
	for _, e := range entries {
		if !logs[e.Name()] {
			os.Remove(filepath.Join(releasesDir(a.Name), e.Name()))
		}
	}
}

// diskNearlyFull: less than a tenth of the disk with docker's images is free.
func diskNearlyFull() bool {
	var st syscall.Statfs_t
	if syscall.Statfs("/var/lib/docker", &st) != nil {
		return false
	}
	return st.Bavail < st.Blocks/10
}

// usesImage tells whether the app runs an image or goes back to it with a plain
// rollback.
func usesImage(a *proto.App, image string) bool {
	return a.Current != nil && a.Current.Image == image || a.Previous != nil && a.Previous.Image == image
}

// listsImage tells whether an image belongs to any release of the app.
func listsImage(a *proto.App, image string) bool {
	return usesImage(a, image) || slices.ContainsFunc(a.History, func(r *proto.Release) bool { return r.Image == image })
}

// saveReleaseLog keeps what a container printed, before it is removed. Docker
// limits that to 30 MB; compressed it is a tenth.
func saveReleaseLog(app string, rel *proto.Release) error {
	if err := os.MkdirAll(releasesDir(app), 0o700); err != nil {
		return err
	}
	path := releaseLog(app, rel.ID)
	f, err := os.CreateTemp(releasesDir(app), ".log*") // mode 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	gz := gzip.NewWriter(f)
	cmd := exec.Command("docker", "logs", "--timestamps", rel.Container)
	cmd.Stdout, cmd.Stderr = gz, gz
	if err := errors.Join(cmd.Run(), gz.Close(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// printReleaseLog writes the last n lines of a saved log; all if n < 0.
func printReleaseLog(w io.Writer, app string, rel *proto.Release, n int) error {
	f, err := os.Open(releaseLog(app, rel.ID))
	if errors.Is(err, os.ErrNotExist) {
		return proto.Errf(proto.CodeNotFound, "see `homebase releases` for those that have one", "the log of release %s was not kept", rel.ID)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if n < 0 {
		_, err = io.Copy(w, gz)
		return err
	}
	if n == 0 {
		return nil
	}
	var last [][]byte // a ring once it has n lines
	next := 0
	for r := bufio.NewReader(gz); ; {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 {
			if len(last) < n {
				last = append(last, line)
			} else {
				last[next] = line
				next = (next + 1) % n
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	for _, line := range append(last[next:len(last):len(last)], last[:next]...) {
		if _, err := w.Write(line); err != nil {
			return err
		}
	}
	return nil
}

func findRelease(a *proto.App, id string) (*proto.Release, error) {
	for _, r := range allReleases(a) {
		if r.ID == id {
			return r, nil
		}
	}
	return nil, proto.Errf(proto.CodeNoRelease, "see `homebase releases` for the ones that are kept", "app %q has no release %q", a.Name, id)
}

// rollbackTarget is the release to go back to: the previous version, or the one
// with the given ID.
func rollbackTarget(a *proto.App, id string) (*proto.Release, error) {
	rel := a.Previous
	if id != "" {
		var err error
		if rel, err = findRelease(a, id); err != nil {
			return nil, err
		}
		if a.Current != nil && rel.Image == a.Current.Image {
			return nil, proto.Errf(proto.CodeUsage, "to restart it: homebase restart --prod", "release %s is the version that is running", id)
		}
	}
	if rel == nil {
		return nil, proto.Errf(proto.CodeNoPrevious, "", "app %q has no previous release to roll back to", a.Name)
	}
	if !imageExists(rel.Image) {
		return nil, proto.Errf(proto.CodeNoPrevious, "deploy that version again from its commit", "the image of release %s is no longer on the server", rel.ID)
	}
	return rel, nil
}

func cmdReleases(args []string) (any, error) {
	fs := newFlags("releases")
	name := fs.String("app", "", "")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	a, err := loadApp(*name)
	if err != nil {
		return nil, err
	}
	out, err := output("docker", "images", "ship/"+a.Name, "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		return nil, proto.Errf(proto.CodeServerNotReady, "", "docker does not list the images: %v", err)
	}
	images := strings.Fields(out)
	list := proto.ReleaseList{App: a.Name, Releases: []proto.ReleaseInfo{}}
	for _, r := range allReleases(a) {
		i := proto.ReleaseInfo{Release: *r, Current: r == a.Current}
		i.CanRollBack = (a.Current == nil || r.Image != a.Current.Image) && slices.Contains(images, r.Image)
		_, err := os.Stat(releaseLog(a.Name, r.ID))
		i.HasLog = i.Current || err == nil
		list.Releases = append(list.Releases, i)
	}
	return list, nil
}
