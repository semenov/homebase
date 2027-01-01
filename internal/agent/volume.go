package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/transfer"
)

// Files are copied into a volume in three steps: `volume begin` compares the
// list of files with what is there, `volume recv` collects the missing ones in
// uploadDir inside the volume (so a broken upload continues, and the app never
// sees half a file), and `volume commit` renames them into place.
//
// shipd is root and the app controls what is in its volume, so everything goes
// through os.Root, which symlinks cannot lead out of the volume.
const (
	uploadDir     = ".homebase-upload"
	stalePart     = 14 * 24 * time.Hour
	recvIdle      = 45 * time.Second // the client pings every 5 s
	diskReserve   = 1 << 30
	sqliteMagic   = "SQLite format 3\x00"
	stateUploaded = "uploaded"
	stateSame     = "same"
)

// volumeFor splits a container path into the app's volume it is in and the
// path inside that volume ("." = the volume itself).
func volumeFor(a *proto.App, p string) (string, string, error) {
	if !path.IsAbs(p) {
		return "", "", proto.Errf(proto.CodeUsage, `use the path in the container, like "/data/file"`, "%q is not an absolute path", p)
	}
	p = path.Clean(p)
	best := ""
	for _, v := range a.Volumes {
		if (p == v || strings.HasPrefix(p, v+"/")) && len(v) > len(best) {
			best = v
		}
	}
	if best == "" {
		have := "it has no volumes"
		if len(a.Volumes) > 0 {
			have = "its volumes: " + strings.Join(a.Volumes, ", ")
		}
		return "", "", proto.Errf(proto.CodeConfig, `add it under [deploy] in homebase.toml: volumes = ["/data"]`, "%s is not in a volume of %q (%s)", p, a.Name, have)
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(p, best), "/")
	if rel == "" {
		rel = "."
	}
	if rel == uploadDir || strings.HasPrefix(rel, uploadDir+"/") {
		return "", "", proto.Errf(proto.CodeUsage, "", "%s is where homebase keeps unfinished uploads", p)
	}
	return best, rel, nil
}

// openVolume opens the docker volume behind a container path, creating it.
func openVolume(a *proto.App, volume string) (*os.Root, error) {
	name := volumeName(volumePrefix(a), volume)
	if out, err := combined("docker", "volume", "create", name); err != nil {
		return nil, &proto.Error{Code: proto.CodeContainer, Message: "cannot create volume " + name, Logs: tail(out, 5)}
	}
	dir, err := mountpoint(name)
	if err != nil {
		return nil, err
	}
	return os.OpenRoot(dir)
}

// volumeNames are the docker volumes of an app, in the order of its paths.
func volumeNames(a *proto.App) []string {
	var out []string
	for _, v := range a.Volumes {
		out = append(out, volumeName(volumePrefix(a), v))
	}
	return out
}

// mountpoints returns the folders of docker volumes, of those that exist.
func mountpoints(names ...string) map[string]string {
	dirs := map[string]string{}
	if len(names) == 0 {
		return dirs
	}
	// it fails if one is missing, but prints the others
	out, _ := output("docker", append([]string{"volume", "inspect", "--format", "{{.Name}} {{.Mountpoint}}"}, names...)...)
	for _, line := range strings.Split(out, "\n") {
		if name, dir, ok := strings.Cut(line, " "); ok {
			dirs[name] = dir
		}
	}
	return dirs
}

func mountpoint(name string) (string, error) {
	if dir := mountpoints(name)[name]; dir != "" {
		return dir, nil
	}
	return "", proto.Errf(proto.CodeContainer, "", "docker does not say where the volume %s is", name)
}

func cmdVolume(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: volume list|begin|recv|commit|send --app NAME --path PATH")
	}
	fs := newFlags("volume " + args[0])
	app := fs.String("app", "", "")
	p := fs.String("path", "", "container path")
	var volumes stringList
	fs.Var(&volumes, "volume", "volume to create if the app does not have it (repeatable)")
	dir := fs.Bool("dir", false, "the upload is a folder")
	recursive := fs.Bool("recursive", false, "")
	restart := fs.Bool("restart", false, "stop the app while the files are replaced")
	if err := parse(fs, args[1:]); err != nil {
		return nil, err
	}
	switch args[0] {
	case "list":
		return volumeList(*app, *p, *recursive)
	case "begin":
		return volumeBegin(*app, *p, volumes, *dir)
	case "recv":
		return volumeRecv(*app, *p)
	case "commit":
		return volumeCommit(*app, *p, *restart)
	}
	return nil, proto.Errf(proto.CodeUsage, "", "unknown volume operation %q", args[0])
}

func volumeFile(p string, fi fs.FileInfo) proto.VolumeFile {
	f := proto.VolumeFile{Path: p, Size: fi.Size(), Mtime: fi.ModTime().UTC(), Dir: fi.IsDir()}
	if f.Dir {
		f.Size = 0
	}
	return f
}

// volumeList lists the volumes (no path), or what is at a path.
func volumeList(app, p string, recursive bool) (any, error) {
	a, err := loadApp(app)
	if err != nil {
		return nil, err
	}
	files := []proto.VolumeFile{}
	res := func() any {
		return map[string]any{"app": a.Name, "path": p, "volumes": orEmpty(a.Volumes), "files": files}
	}
	if p == "" {
		names := volumeNames(a)
		sizes := volumeSizes(names)
		for i, v := range a.Volumes {
			files = append(files, proto.VolumeFile{Path: v, Dir: true, Size: sizes[names[i]]})
		}
		return res(), nil
	}
	volume, rel, err := volumeFor(a, p)
	if err != nil {
		return nil, err
	}
	p = path.Clean(p)
	root, err := openVolume(a, volume)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fi, err := root.Stat(rel)
	if err != nil {
		return nil, noFile(p, err)
	}
	if !fi.IsDir() {
		files = append(files, volumeFile(p, fi))
		return res(), nil
	}
	err = fs.WalkDir(root.FS(), rel, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil // deleted meanwhile
			}
			return err
		}
		if name == rel {
			return nil
		}
		if d.IsDir() && name == uploadDir {
			return fs.SkipDir
		}
		fi, err := d.Info()
		if err != nil || !d.IsDir() && !fi.Mode().IsRegular() {
			return nil
		}
		files = append(files, volumeFile(path.Join(volume, name), fi))
		if d.IsDir() && !recursive {
			return fs.SkipDir
		}
		return nil
	})
	return res(), err
}

func noFile(p string, err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return proto.Errf(proto.CodeUsage, "see what is there with `homebase volume ls`", "there is no %s", p)
	}
	return err
}

// partID names an unfinished upload. It depends on the file's size and time,
// so a file that changed in the meantime starts over.
func partID(rel string, f proto.PushFile) string {
	sum := sha256.Sum256([]byte(rel + "\x00" + strconv.FormatInt(f.Size, 10) + "\x00" + strconv.FormatInt(f.Mtime.UnixNano(), 10)))
	return hex.EncodeToString(sum[:12])
}

func partPath(id string) string { return uploadDir + "/" + id + ".part" }
func donePath(id string) string { return uploadDir + "/" + id + ".done" }

// readPlan reads the list of files from stdin and checks their names.
func readPlan(r io.Reader) (*proto.PushPlan, error) {
	var plan proto.PushPlan
	if err := json.NewDecoder(r).Decode(&plan); err != nil {
		return nil, proto.Errf(proto.CodeUsage, "", "invalid file list: %v", err)
	}
	if plan.Dest != "" && (!filepath.IsLocal(plan.Dest) || strings.Contains(plan.Dest, "/")) {
		return nil, proto.Errf(proto.CodeUsage, "", "invalid file name %q", plan.Dest)
	}
	for _, f := range plan.Files {
		if f.Rel != "" && !filepath.IsLocal(f.Rel) || f.Size < 0 {
			return nil, proto.Errf(proto.CodeUsage, "", "invalid file name %q", f.Rel)
		}
	}
	return &plan, nil
}

func isSQLiteIn(root *os.Root, name string) bool {
	f, err := root.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	return isSQLite(f)
}

func nonEmpty(root *os.Root, name string) bool {
	fi, err := root.Stat(name)
	return err == nil && fi.Size() > 0
}

func volumeBegin(app, p string, volumes []string, dir bool) (any, error) {
	plan, err := readPlan(os.Stdin)
	if err != nil {
		return nil, err
	}
	// check the path before anything is created for a new app
	known, _, err := loadOrNew(app)
	if err != nil {
		return nil, err
	}
	if err := addVolumes(known, volumes); err != nil {
		return nil, err
	}
	if _, _, err := volumeFor(known, p); err != nil {
		return nil, err
	}
	a, err := volumeApp(app, volumes)
	if err != nil {
		return nil, err
	}
	volume, rel, err := volumeFor(a, p)
	if err != nil {
		return nil, err
	}
	root, err := openVolume(a, volume)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	fi, err := root.Stat(rel)
	isDir := err == nil && fi.IsDir()
	switch {
	case dir && err == nil && !isDir:
		return nil, proto.Errf(proto.CodeUsage, "", "%s is a file, not a folder", path.Clean(p))
	case !dir && (isDir || strings.HasSuffix(p, "/")): // like cp: into the folder, under its own name
		rel = path.Join(rel, plan.Dest)
	}
	res := &proto.PushPlan{Dest: path.Join(volume, rel), Files: []proto.PushFile{}}

	// uploads nobody continued
	if d, err := fs.ReadDir(root.FS(), uploadDir); err == nil {
		for _, e := range d {
			if fi, err := e.Info(); err == nil && time.Since(fi.ModTime()) > stalePart {
				root.Remove(path.Join(uploadDir, e.Name()))
			}
		}
	}
	var need int64
	for _, f := range plan.Files {
		name := path.Join(rel, f.Rel)
		f.ID, f.Offset, f.State = partID(name, f), 0, ""
		if fi, err := root.Stat(name); err == nil {
			if fi.IsDir() {
				return nil, proto.Errf(proto.CodeUsage, "", "%s is a folder on the server", path.Join(volume, name))
			}
			if fi.Size() == f.Size && fi.ModTime().Equal(f.Mtime) && !nonEmpty(root, name+"-wal") {
				f.State = stateSame
			}
		}
		if fi, err := root.Stat(donePath(f.ID)); f.State == "" && err == nil && fi.Size() == f.Size {
			f.State = stateUploaded
		}
		if fi, err := root.Stat(partPath(f.ID)); f.State == "" && err == nil && fi.Size() <= f.Size {
			f.Offset = fi.Size()
		}
		if f.State == "" {
			need += f.Size - f.Offset
		}
		res.Files = append(res.Files, f)
	}
	if free := diskFree(root.Name()); need > 0 && need > free-diskReserve {
		return nil, proto.Errf(proto.CodeUpload, "free some space or get a bigger disk; a file that replaces another needs room for both",
			"not enough disk space on the server: %.1f GB to upload, %.1f GB free", float64(need)/1e9, float64(free)/1e9)
	}
	return res, nil
}

// volumeApp loads the app for an upload. Before the first deploy there is no
// app yet: this creates its record, which the deploy then picks up.
func volumeApp(name string, volumes []string) (*proto.App, error) {
	a, isNew, err := loadOrNew(name)
	if err != nil {
		return nil, err
	}
	if !isNew && !slices.ContainsFunc(volumes, func(v string) bool { return !slices.Contains(a.Volumes, path.Clean(v)) }) {
		return a, nil
	}
	if isNew && len(volumes) == 0 {
		return nil, proto.Errf(proto.CodeConfig, `add it under [deploy] in homebase.toml: volumes = ["/data"]`, "app %q has no volumes", name)
	}
	unlock, err := lockApp(name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if a, _, err = loadOrNew(name); err != nil { // as of the lock
		return nil, err
	}
	if err := addVolumes(a, volumes); err != nil {
		return nil, err
	}
	a.Seeded = a.Seeded || a.Current == nil
	a.UpdatedAt = time.Now().UTC()
	return a, saveApp(a)
}

func volumeRecv(app, p string) (any, error) {
	a, err := loadApp(app)
	if err != nil {
		return nil, err
	}
	volume, _, err := volumeFor(a, p)
	if err != nil {
		return nil, err
	}
	unlock, err := lockFile(filepath.Join(appDir(a.Name), "upload.lock"), tryOnly)
	if err == errLocked {
		err = proto.Errf(proto.CodeLocked, "wait for it; after a lost connection that takes up to a minute", "another upload to %q is in progress", a.Name)
	}
	if err != nil {
		return nil, err
	}
	defer unlock()
	root, err := openVolume(a, volume)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := root.Mkdir(uploadDir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, err
	}
	in := transfer.NewReader(os.Stdin)
	go func() { // a lost connection must not hold the lock until TCP notices
		for range time.Tick(time.Second) {
			if in.Idle() > recvIdle {
				os.Exit(1)
			}
		}
	}()
	fail := func([]byte) error { return proto.Errf(proto.CodeUpload, "", "the upload was cancelled") }
	var n int
	for {
		h, err := in.Next(fail)
		if err == io.EOF {
			return map[string]int{"received": n}, nil
		}
		if err != nil {
			return nil, uploadError(err)
		}
		if _, err := hex.DecodeString(h.ID); err != nil || h.ID == "" {
			return nil, proto.Errf(proto.CodeUsage, "", "invalid upload id %q", h.ID)
		}
		f, err := root.OpenFile(partPath(h.ID), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		err = in.Receive(h, f, nil, fail)
		if err == nil {
			err = f.Sync()
		}
		f.Close()
		if errors.Is(err, transfer.ErrChecksum) {
			root.Remove(partPath(h.ID)) // start over
			return nil, proto.Errf(proto.CodeUpload, "run the command again", "an uploaded file was damaged (its checksum differs)")
		}
		if err != nil {
			return nil, uploadError(err)
		}
		if err := root.Rename(partPath(h.ID), donePath(h.ID)); err != nil {
			return nil, err
		}
		n++
	}
}

func uploadError(err error) error {
	var pe *proto.Error
	if errors.As(err, &pe) {
		return err
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return proto.Errf(proto.CodeSSH, "run the command again: it continues where it stopped", "the upload was interrupted")
	}
	return proto.Errf(proto.CodeUpload, "", "upload failed: %v", err)
}

func volumeCommit(app, p string, restart bool) (any, error) {
	plan, err := readPlan(os.Stdin)
	if err != nil {
		return nil, err
	}
	a, unlock, err := takeApp(app)
	if err != nil {
		return nil, err
	}
	defer unlock()
	volume, rel, err := volumeFor(a, p)
	if err != nil {
		return nil, err
	}
	root, err := openVolume(a, volume)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	type move struct {
		f        proto.PushFile
		name     string
		replaces bool
	}
	var moves []move
	incoming := map[string]bool{}
	replaced := 0
	openDB := "" // a SQLite database somebody is using
	for _, f := range plan.Files {
		name := path.Join(rel, f.Rel)
		incoming[name] = true
		if f.State == stateSame {
			continue
		}
		f.ID = partID(name, f)
		if fi, err := root.Stat(donePath(f.ID)); err != nil || fi.Size() != f.Size {
			return nil, proto.Errf(proto.CodeUpload, "run the command again: it continues where it stopped", "%s is not uploaded completely", path.Join(volume, name))
		}
		_, err := root.Stat(name)
		m := move{f: f, name: name, replaces: err == nil}
		if m.replaces {
			replaced++
			if _, err := root.Stat(name + "-wal"); err == nil && isSQLiteIn(root, name) {
				openDB = path.Join(volume, name)
			}
		}
		moves = append(moves, m)
	}
	running := false
	if a.Current != nil {
		st, err := inspectContainer(a.Current.Container)
		running = err == nil && st.Status == "running"
	}
	job := runningJob(a)
	if replaced > 0 && job != "" && (openDB != "" || restart) {
		return nil, proto.Errf(proto.CodeLocked, "the files are uploaded; run the command again when the job is done", "the job %q is running and may be using the files", job)
	}
	if replaced > 0 && (openDB != "" || restart) {
		unlockRuns, err := holdRuns(a.Name)
		if err != nil {
			return nil, err
		}
		defer unlockRuns()
	}
	if openDB != "" && running && !restart {
		return nil, proto.Errf(proto.CodeConfirm, "it is uploaded; run the command again with --restart to stop the app for a moment while the file is replaced",
			"the app has the SQLite database %s open: replacing it now could damage it", openDB)
	}

	stopped := false
	if restart && running && len(moves) > 0 {
		if err := stopApp(a); err != nil {
			return nil, err
		}
		stopped = true
	}
	err = func() error {
		uid, gid := owner(root, ".")
		for _, m := range moves {
			if err := mkdirs(root, path.Dir(m.name), uid, gid); err != nil {
				return err
			}
			u, g, mode := uid, gid, fs.FileMode(m.f.Mode).Perm()
			if fi, err := root.Stat(m.name); err == nil { // a replaced file keeps its owner and mode
				u, g = owner(root, m.name)
				mode = fi.Mode().Perm()
			}
			part := donePath(m.f.ID)
			if err := errors.Join(root.Chown(part, u, g), root.Chmod(part, mode), root.Chtimes(part, m.f.Mtime, m.f.Mtime)); err != nil {
				return err
			}
			// a leftover write-ahead log belongs to the old database
			if m.replaces && isSQLiteIn(root, part) {
				for _, s := range sqliteSidecars {
					if !incoming[m.name+s] {
						root.Remove(m.name + s)
					}
				}
			}
			if err := root.Rename(part, m.name); err != nil {
				return err
			}
		}
		root.Remove(uploadDir) // if it is empty
		return nil
	}()
	if stopped {
		err = startApp(a, err, "the app did not start again")
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"app": a.Name, "dest": path.Join(volume, rel), "written": len(moves), "replaced": replaced,
		"unchanged": len(plan.Files) - len(moves), "restarted": stopped, "running": running}, nil
}

// stopApp stops an app while its files are replaced.
func stopApp(a *proto.App) error {
	progress("Stopping the app")
	if out, err := combined("docker", "stop", "-t", "30", a.Current.Container); err != nil {
		return &proto.Error{Code: proto.CodeContainer, Message: "cannot stop the app", Logs: tail(out, 5)}
	}
	return nil
}

// startApp starts it again, also after replacing the files failed with err. It
// returns err, or what is wrong with the app: failed if it does not start.
func startApp(a *proto.App, err error, failed string) error {
	progress("Starting the app")
	out, serr := combined("docker", "start", a.Current.Container)
	switch {
	case err != nil:
		return err
	case serr != nil:
		return &proto.Error{Code: proto.CodeContainer, Message: failed, Logs: tail(out, 10)}
	case !answers(a.Current, a.HealthPath, 90*time.Second):
		return &proto.Error{Code: proto.CodeHealth, Message: "the files are in place, but the app does not answer", Hint: "see `homebase logs --prod`", Logs: containerLogs(a.Current.Container, 40)}
	}
	return nil
}

func owner(root *os.Root, name string) (int, int) {
	if fi, err := root.Stat(name); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int(st.Uid), int(st.Gid)
		}
	}
	return 0, 0
}

// mkdirs creates a folder and its parents, owned by uid.
func mkdirs(root *os.Root, dir string, uid, gid int) error {
	if dir == "." {
		return nil
	}
	if fi, err := root.Stat(dir); err == nil {
		if !fi.IsDir() {
			return proto.Errf(proto.CodeUsage, "", "%s is a file, not a folder", dir)
		}
		return nil
	}
	if err := mkdirs(root, path.Dir(dir), uid, gid); err != nil {
		return err
	}
	if err := root.Mkdir(dir, 0o755); err != nil {
		return err
	}
	return root.Chown(dir, uid, gid)
}

// volumeSend streams the files listed on stdin, each from its offset.
func volumeSend(args []string) error {
	fs := newFlags("volume send")
	app := fs.String("app", "", "")
	p := fs.String("path", "", "a path in the volume")
	if err := parse(fs, args); err != nil {
		return err
	}
	a, err := loadApp(*app)
	if err != nil {
		return err
	}
	volume, _, err := volumeFor(a, *p)
	if err != nil {
		return err
	}
	var files []proto.PullFile
	if err := json.NewDecoder(os.Stdin).Decode(&files); err != nil {
		return proto.Errf(proto.CodeUsage, "", "invalid file list: %v", err)
	}
	root, err := openVolume(a, volume)
	if err != nil {
		return err
	}
	defer root.Close()
	out := transfer.NewWriter(os.Stdout)
	// from here on stdout is the stream, so errors go into it
	for _, pf := range files {
		if err := sendFile(out, root, a, volume, pf); err != nil {
			var pe *proto.Error
			if !errors.As(err, &pe) {
				pe = proto.Errf(proto.CodeInternal, "", "%s: %v", pf.Path, err)
			}
			out.Fail(pe)
			return nil
		}
	}
	out.Close()
	return nil
}

func sendFile(out *transfer.Writer, root *os.Root, a *proto.App, volume string, pf proto.PullFile) error {
	v, rel, err := volumeFor(a, pf.Path)
	if err != nil {
		return err
	}
	if v != volume {
		return fmt.Errorf("not in volume %s", volume)
	}
	f, err := root.Open(rel)
	if err != nil {
		return noFile(pf.Path, err)
	}
	defer f.Close()
	changed := proto.Errf(proto.CodeLocked, "the app is writing to it: try again, or copy a snapshot (for SQLite: VACUUM INTO)", "%s changed while it was being copied", pf.Path)
	before, err := f.Stat()
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	if before.Size() != pf.Size {
		return changed
	}
	if err := out.Send(transfer.Header{ID: pf.ID, Offset: pf.Offset, Size: pf.Size}, f, nil); err != nil {
		if errors.Is(err, transfer.ErrChanged) {
			return changed
		}
		return err
	}
	if after, err := f.Stat(); err != nil || after.Size() != before.Size() || !after.ModTime().Equal(before.ModTime()) {
		return changed
	}
	return nil
}

// ownSeededVolumes gives files that were pushed before the first release the
// owner the image wants. Docker does that itself only for an empty volume:
// when it is first mounted, it takes over the owner of the image's folder. So
// mount an empty one and look.
func ownSeededVolumes(a *proto.App, image string) error {
	for _, v := range a.Volumes {
		probeName := "ship-owner-" + a.Name + "-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		out, err := combined("docker", "create", "--name", probeName, "-v", probeName+":"+v, "--entrypoint", "x", image)
		dir, derr := mountpoint(probeName)
		var st syscall.Stat_t
		serr := syscall.Stat(dir, &st)
		combined("docker", "rm", "-f", probeName)
		combined("docker", "volume", "rm", probeName)
		if err := errors.Join(err, derr, serr); err != nil {
			return &proto.Error{Code: proto.CodeContainer, Message: "cannot find out who should own " + v, Logs: tail(out, 5)}
		}
		if st.Uid == 0 && st.Gid == 0 {
			continue
		}
		root, err := openVolume(a, v)
		if err != nil {
			return err
		}
		progress("Giving the files in %s to the app's user (uid %d)", v, st.Uid)
		var names []string
		fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
			if err == nil && name != uploadDir {
				names = append(names, name)
			} else if name == uploadDir {
				return fs.SkipDir
			}
			return nil
		})
		sort.Strings(names)
		for _, n := range names {
			if err := root.Lchown(n, int(st.Uid), int(st.Gid)); err != nil && !errors.Is(err, fs.ErrNotExist) {
				root.Close()
				return err
			}
		}
		root.Close()
	}
	return nil
}
