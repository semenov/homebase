package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/restic"
)

// Backups are snapshots in a restic repository, one per app and night: the
// files in its backup paths, a dump of its Postgres database, its env and
// homebase's record of it. SQLite databases are first copied with SQLite's
// backup API; other files are read in place. The user's Mac copies the
// repository over SSH (`backup info` and `backup sftp`).
//
// A snapshot contains the app's folder in backupStage, with a manifest that
// tells where everything is, and the backup paths in the docker volumes.
const (
	backupDir       = stateDir + "/backup"
	backupRepoDir   = backupDir + "/repo"
	backupKeyFile   = backupDir + "/key"
	backupStage     = backupDir + "/stage"
	backupStateFile = backupDir + "/state.json"
	snapshotUnit    = "ship-snapshots"
	staleBackup     = 48 * time.Hour
	testEvery       = 7 * 24 * time.Hour

	kindNightly = "nightly"
	kindManual  = "manual"
	kindSafety  = "safety"
)

// manifest describes a snapshot.
type manifest struct {
	App        string      `json:"app"`
	ID         string      `json:"id"`
	Time       time.Time   `json:"time"`
	BaseDomain string      `json:"base_domain,omitempty"`
	Paths      []savedPath `json:"paths,omitempty"`
	SQLite     []savedDB   `json:"sqlite,omitempty"`
	Postgres   bool        `json:"postgres,omitempty"`
	Files      int         `json:"files"`
	Bytes      int64       `json:"bytes"`
}

// savedPath is a backup path. Source is where its files are in the snapshot.
type savedPath struct {
	Path   string `json:"path"` // in the container
	Volume string `json:"volume"`
	Rel    string `json:"rel"`
	Source string `json:"source"`
	// the volume's folder itself
	UID  int         `json:"uid"`
	GID  int         `json:"gid"`
	Mode fs.FileMode `json:"mode"`
}

// savedDB is a SQLite database: File is its copy, Source where it belongs.
type savedDB struct {
	Path   string `json:"path"`
	Source string `json:"source"`
	File   string `json:"file"`
}

// backupState is what status shows, by app ID.
type backupState struct {
	EnabledAt time.Time                     `json:"enabled_at"`
	RanAt     time.Time                     `json:"ran_at"` // the last nightly run
	Apps      map[string]*appBackups        `json:"apps"`
	Copies    map[string]proto.BackupCopied `json:"copies,omitempty"` // by machine
}

type appBackups struct {
	App       string     `json:"app"`
	Last      *time.Time `json:"last,omitempty"`
	Bytes     int64      `json:"bytes,omitempty"`
	Added     int64      `json:"added,omitempty"` // what the last one added to the repository
	Error     string     `json:"error,omitempty"`
	ErrorAt   *time.Time `json:"error_at,omitempty"`
	Tested    *time.Time `json:"tested,omitempty"`
	TriedTest *time.Time `json:"tried_test,omitempty"`
	TestError string     `json:"test_error,omitempty"`
}

func backupID(a *proto.App) string { return volumePrefix(a) }

func backupsEnabled() bool {
	_, err := os.Stat(backupStateFile)
	return err == nil
}

func readBackupState() *backupState {
	st := &backupState{}
	if b, err := os.ReadFile(backupStateFile); err == nil {
		json.Unmarshal(b, st)
	}
	if st.Apps == nil {
		st.Apps = map[string]*appBackups{}
	}
	if st.Copies == nil {
		st.Copies = map[string]proto.BackupCopied{}
	}
	return st
}

func updateBackupState(change func(*backupState)) error {
	f, err := os.OpenFile(backupStateFile+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	st := readBackupState()
	change(st)
	return writeJSON(backupStateFile, st)
}

func (st *backupState) app(a *proto.App) *appBackups {
	id := backupID(a)
	if st.Apps[id] == nil {
		st.Apps[id] = &appBackups{}
	}
	st.Apps[id].App = a.Name
	return st.Apps[id]
}

// lockBackups keeps backups, tests and restores from running at the same time.
func lockBackups() (func(), error) {
	f, err := os.OpenFile(filepath.Join(backupDir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		return nil, proto.Errf(proto.CodeLocked, "wait for it to finish and run the command again", "another backup or restore is running on the server")
	}
	return func() { f.Close() }, nil
}

func backupError(err error) error {
	var pe *proto.Error
	if err == nil || errors.As(err, &pe) {
		return err
	}
	e := &proto.Error{Code: proto.CodeBackup, Message: err.Error()}
	var re *restic.Error
	if errors.As(err, &re) {
		e.Message, e.Logs = "restic "+re.Op+" failed", tail(re.Output, 15)
	}
	return e
}

func openRepo() (*restic.Repo, error) {
	bin, err := restic.Ensure(backupDir+"/bin", progress)
	if err != nil {
		return nil, &proto.Error{Code: proto.CodeBackup, Message: "cannot install restic: " + err.Error()}
	}
	key, err := os.ReadFile(backupKeyFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil, proto.Errf(proto.CodeBackup, "turn them on with `homebase backup`", "backups are not set up on this server")
	}
	return &restic.Repo{Bin: bin, Path: backupRepoDir, Password: strings.TrimSpace(string(key)), Cache: backupDir + "/cache"}, err
}

// enableBackups creates the repository and the nightly timer. key is used for
// a new repository, so that a reinstalled server goes on with the Mac's key.
func enableBackups(key string) error {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return err
	}
	if _, err := os.Stat(backupKeyFile); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat(backupRepoDir + "/config"); err == nil {
			return proto.Errf(proto.CodeBackup, "put the key back into "+backupKeyFile+" (`homebase backup key` on the Mac that copies the backups)", "the key of the server's backups is gone")
		}
		if key == "" {
			key = randHex(16)
		}
		if err := writeFileAtomic(backupKeyFile, []byte(key+"\n"), 0o600); err != nil {
			return err
		}
	}
	repo, err := openRepo()
	if err != nil {
		return err
	}
	if !repo.Exists() {
		progress("Creating the backup repository")
		if _, err := repo.Run("init"); err != nil {
			return backupError(err)
		}
	}
	if !backupsEnabled() {
		if err := updateBackupState(func(st *backupState) { st.EnabledAt = time.Now().UTC() }); err != nil {
			return err
		}
	}
	return installSnapshotTimer()
}

func installSnapshotTimer() error {
	service := `# managed by homebase
[Unit]
Description=homebase: nightly backups
After=docker.service

[Service]
Type=oneshot
ExecStart=/usr/local/bin/shipd backup run --kind nightly
Nice=10
IOSchedulingPriority=7
`
	timer := `# managed by homebase
[Unit]
Description=homebase: nightly backups

[Timer]
OnCalendar=*-*-* 04:00:00
RandomizedDelaySec=10m
Persistent=true

[Install]
WantedBy=timers.target
`
	changed := false
	for name, content := range map[string]string{snapshotUnit + ".service": service, snapshotUnit + ".timer": timer} {
		p := filepath.Join(systemdDir, name)
		if b, err := os.ReadFile(p); err == nil && string(b) == content {
			continue
		}
		changed = true
		if err := writeFileAtomic(p, []byte(content), 0o644); err != nil {
			return err
		}
	}
	if _, err := output("systemctl", "is-active", snapshotUnit+".timer"); err == nil && !changed {
		return nil
	}
	combined("systemctl", "daemon-reload")
	if out, err := combined("systemctl", "enable", "--now", snapshotUnit+".timer"); err != nil {
		return errors.New(tail(out, 3))
	}
	return nil
}

// cleanBackupPaths checks backup paths and drops those inside another one.
func cleanBackupPaths(a *proto.App, paths []string) ([]string, error) {
	out := []string{}
	for _, p := range paths {
		if _, _, err := volumeFor(a, p); err != nil {
			return nil, err
		}
		out = append(out, path.Clean(p))
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return slices.DeleteFunc(slices.Clone(out), func(p string) bool {
		return slices.ContainsFunc(out, func(o string) bool { return strings.HasPrefix(p, o+"/") })
	}), nil
}

// backup: shipd backup enable|run|list|info|sftp|copied|test|restore
func cmdBackup(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: backup enable|run|list|test|restore [--app NAME]")
	}
	fs := newFlags("backup " + args[0])
	app := fs.String("app", "", "")
	kind := fs.String("kind", kindManual, "")
	snapshot := fs.String("snapshot", "", "")
	env := fs.Bool("env", false, "also restore the env of an app that is deployed")
	if err := parse(fs, args[1:]); err != nil {
		return nil, err
	}
	switch args[0] {
	case "enable": // the key for a new repository may be on stdin
		var in proto.BackupInfo
		json.NewDecoder(os.Stdin).Decode(&in)
		return map[string]bool{"enabled": true}, enableBackups(in.Key)
	case "sftp":
		return nil, serveSFTP()
	}
	repo, err := openRepo()
	if err != nil {
		return nil, err
	}
	switch args[0] {
	case "info":
		return proto.BackupInfo{Repo: backupRepoDir, Key: repo.Password}, nil
	case "list":
		list, err := repo.Snapshots()
		if err != nil {
			return nil, backupError(err)
		}
		out := []proto.Snapshot{}
		for _, s := range list {
			out = append(out, proto.Snapshot{ID: s.ID, App: s.Tag(restic.TagApp), AppID: s.AppID(), Kind: s.Tag(restic.TagKind), Time: s.Time.UTC(), Bytes: s.Bytes(), OnServer: true})
		}
		return map[string]any{"snapshots": out}, nil
	case "copied":
		var c proto.BackupCopied
		if err := json.NewDecoder(os.Stdin).Decode(&c); err != nil || c.Machine == "" {
			return nil, proto.Errf(proto.CodeUsage, "", "invalid report")
		}
		c.At = time.Now().UTC()
		return nil, updateBackupState(func(st *backupState) { st.Copies[c.Machine] = c })
	case "forget-machine":
		return nil, updateBackupState(func(st *backupState) { delete(st.Copies, *app) })
	}

	unlock, err := lockBackups()
	if err != nil {
		return nil, err
	}
	defer unlock()
	repo.Unlock()
	switch args[0] {
	case "run":
		return backupRun(repo, *app, *kind)
	case "test":
		a, err := loadApp(*app)
		if err != nil {
			a = &proto.App{Name: *app}
		}
		return testAndRecord(repo, a, *snapshot)
	case "restore":
		return backupRestore(repo, *app, *snapshot, *env)
	}
	return nil, proto.Errf(proto.CodeUsage, "", "unknown backup operation %q", args[0])
}

// serveSFTP turns into an SFTP server, through which the Mac reads the
// repository. (It is not read-only: restic puts a lock file into it.)
func serveSFTP() error {
	for _, p := range []string{"/usr/lib/openssh/sftp-server", "/usr/libexec/openssh/sftp-server", "/usr/lib/ssh/sftp-server", "/usr/libexec/sftp-server"} {
		if _, err := os.Stat(p); err == nil {
			return syscall.Exec(p, []string{p}, os.Environ())
		}
	}
	return proto.Errf(proto.CodeServerNotReady, "install openssh-sftp-server", "the server has no SFTP server")
}

// backupRun backs up one app, or all of them.
func backupRun(repo *restic.Repo, app, kind string) (any, error) {
	apps, err := listApps()
	if err != nil {
		return nil, err
	}
	if app != "" {
		a, err := loadApp(app)
		if err != nil {
			return nil, err
		}
		apps = []*proto.App{a}
	}
	os.RemoveAll(backupStage) // left by a run that was cut off
	done := []proto.Snapshot{}
	var failed []string
	var logs strings.Builder
	for _, a := range apps {
		progress("Backing up %s", a.Name)
		s, err := snapshotApp(repo, a, kind, nil)
		now := time.Now().UTC()
		updateBackupState(func(st *backupState) {
			r := st.app(a)
			if err != nil {
				r.Error, r.ErrorAt = err.Error(), &now
				return
			}
			r.Last, r.Bytes, r.Error, r.ErrorAt = &s.Time, s.Bytes, "", nil
		})
		if err != nil {
			progress("  %s failed: %v", a.Name, err)
			failed = append(failed, a.Name)
			fmt.Fprintf(&logs, "%s: %v\n", a.Name, err)
			var pe *proto.Error
			if errors.As(err, &pe) && pe.Logs != "" {
				logs.WriteString(pe.Logs + "\n")
			}
			continue
		}
		done = append(done, *s)
	}
	if err := repo.Retain(); err != nil {
		fmt.Fprintf(&logs, "removing old backups: %v\n", err)
		failed = append(failed, "removing old backups")
	}
	if kind == kindNightly {
		updateBackupState(func(st *backupState) { st.RanAt = time.Now().UTC() })
		testDue(repo, apps)
	}
	if len(failed) > 0 {
		return nil, &proto.Error{Code: proto.CodeBackup, Message: "backups failed: " + strings.Join(failed, ", "), Logs: strings.TrimSpace(logs.String())}
	}
	return map[string]any{"snapshots": done}, nil
}

// scan collects what is under a backup path.
type scan struct {
	files int
	bytes int64
	dbs   map[string]bool // SQLite databases
	skip  []string        // what restic must not read itself
}

var sqliteSidecars = []string{"-wal", "-shm", "-journal"}

func (s *scan) sidecar(p string) bool {
	for _, suffix := range sqliteSidecars {
		if base, ok := strings.CutSuffix(p, suffix); ok && s.dbs[base] {
			return true // a name sorts before the same name with a suffix, so the database was seen
		}
	}
	return false
}

func (s *scan) walk(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p != root {
				return nil // deleted meanwhile
			}
			return err
		}
		if d.IsDir() && d.Name() == uploadDir {
			s.skip = append(s.skip, p)
			return fs.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if s.sidecar(p) {
			s.skip = append(s.skip, p)
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return nil
		}
		s.files++
		s.bytes += fi.Size()
		if fi.Size() >= 512 && hasSQLiteHeader(p) {
			s.dbs[p] = true
			// all three, also if they don't exist yet
			s.skip = append(s.skip, p, p+sqliteSidecars[0], p+sqliteSidecars[1], p+sqliteSidecars[2])
		}
		return nil
	})
}

func hasSQLiteHeader(p string) bool {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer f.Close()
	b := make([]byte, len(sqliteMagic))
	n, _ := f.Read(b)
	return n == len(b) && string(b) == sqliteMagic
}

// volumeDir is the folder of the docker volume behind a container path.
func volumeDir(a *proto.App, volume string) (string, error) {
	root, err := openVolume(a, volume)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return filepath.EvalSymlinks(root.Name())
}

var globEscaper = strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`)

// diskFree returns the free space at a path.
func diskFree(p string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(p, &st) != nil {
		return 1 << 62
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func needSpace(need int64, what string) error {
	if free := diskFree(backupDir); need > free-diskReserve {
		return proto.Errf(proto.CodeBackup, "free some space or get a bigger disk", "not enough disk space on the server to %s: it needs %.1f GB, %.1f GB are free", what, float64(need)/1e9, float64(free)/1e9)
	}
	return nil
}

// snapshotApp takes one backup. A safety backup, taken before a restore, also
// has the extra paths, and is taken even if a database is damaged.
func snapshotApp(repo *restic.Repo, a *proto.App, kind string, extra []string) (*proto.Snapshot, error) {
	id := backupID(a)
	stage := filepath.Join(backupStage, id)
	defer os.RemoveAll(stage)
	if err := os.RemoveAll(stage); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return nil, err
	}
	paths, err := cleanBackupPaths(a, append(slices.Clone(a.BackupPaths), extra...))
	if err != nil {
		return nil, err
	}
	m := manifest{App: a.Name, ID: id, Time: time.Now().UTC()}
	if cfg, err := readServerConfig(); err == nil {
		m.BaseDomain = cfg.BaseDomain
	}
	for _, f := range []string{"app.json", "env", "db.json"} {
		b, err := os.ReadFile(filepath.Join(appDir(a.Name), f))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(stage, f), b, 0o600)
		}
		if err != nil {
			return nil, err
		}
	}

	// look at the files
	s := scan{dbs: map[string]bool{}}
	args := []string{"backup", "--host", "homebase", stage}
	for _, p := range paths {
		volume, rel, err := volumeFor(a, p)
		if err != nil {
			return nil, err
		}
		dir, err := volumeDir(a, volume)
		if err != nil {
			return nil, err
		}
		src := filepath.Join(dir, rel)
		if real, err := filepath.EvalSymlinks(src); errors.Is(err, os.ErrNotExist) {
			if kind == kindSafety {
				continue
			}
			return nil, proto.Errf(proto.CodeBackup, "see what is there with `homebase volume ls`, and fix `backup` under [deploy]", "the backup path %s does not exist", p)
		} else if err != nil || real != src {
			return nil, proto.Errf(proto.CodeBackup, "list the folder it points to", "the backup path %s is or contains a symbolic link", p)
		}
		sp := savedPath{Path: p, Volume: volume, Rel: rel, Source: src}
		var st syscall.Stat_t
		if err := syscall.Stat(dir, &st); err != nil {
			return nil, err
		}
		sp.UID, sp.GID, sp.Mode = int(st.Uid), int(st.Gid), fs.FileMode(st.Mode&0o777)
		m.Paths = append(m.Paths, sp)
		if err := s.walk(src); err != nil {
			return nil, err
		}
		if !s.dbs[src] {
			args = append(args, src)
		}
	}

	// copy the databases
	var dbBytes int64
	dbs := make([]string, 0, len(s.dbs))
	for p := range s.dbs {
		dbs = append(dbs, p)
		for _, f := range []string{p, p + "-wal"} {
			if fi, err := os.Lstat(f); err == nil {
				dbBytes += fi.Size()
			}
		}
	}
	slices.Sort(dbs)
	// the copy, and what the repository may grow by
	last := readBackupState().app(a)
	need := dbBytes + max(s.bytes/10, last.Added*5/4)
	if last.Last == nil {
		need = dbBytes + s.bytes
	}
	if err := needSpace(need, "back up "+a.Name); err != nil {
		return nil, err
	}
	for i, p := range dbs {
		db := savedDB{Source: p, File: filepath.Join(stage, "sqlite", strconv.Itoa(i)+".db")}
		// a stable name lets restic recognize the file
		for _, sp := range m.Paths {
			if p == sp.Source || strings.HasPrefix(p, sp.Source+"/") {
				db.Path = path.Join(sp.Path, strings.TrimPrefix(p, sp.Source))
				db.File = filepath.Join(stage, "sqlite", db.Path)
			}
		}
		progress("  Copying the SQLite database %s", db.Path)
		if err := stageSQLite(db.Source, db.File, kind == kindSafety); err != nil {
			return nil, proto.Errf(proto.CodeBackup, "", "%s: %v", db.Path, err)
		}
		m.SQLite = append(m.SQLite, db)
	}

	// dump Postgres: uncompressed, so that unchanged parts are stored only once
	if d, err := loadDB(a.Name); err != nil {
		return nil, err
	} else if d != nil {
		progress("  Dumping the Postgres database %s", d.Name)
		dump := filepath.Join(stage, "postgres.dump")
		if err := dumpDB(d.Name, dump); err != nil {
			return nil, err
		}
		if fi, err := os.Stat(dump); err == nil {
			s.bytes += fi.Size()
		}
		m.Postgres = true
	}
	m.Files, m.Bytes = s.files, s.bytes
	if err := writeJSON(filepath.Join(stage, "manifest.json"), m); err != nil {
		return nil, err
	}

	idTag := restic.TagID
	if kind == kindSafety {
		idTag = restic.TagSafety
	}
	for _, t := range []string{idTag + id, restic.TagApp + a.Name, restic.TagKind + kind, restic.TagBytes + strconv.FormatInt(m.Bytes, 10)} {
		args = append(args, "--tag", t)
	}
	for _, p := range s.skip {
		args = append(args, "--exclude", globEscaper.Replace(p))
	}
	res, err := repo.RunJSON(showProgress("stored"), args...)
	if err != nil {
		// files that were deleted while restic was reading are fine
		var re *restic.Error
		gone := errors.As(err, &re) && re.Code == 3 && res.SnapshotID != "" && len(res.Failed) > 0
		for _, msg := range res.Failed {
			gone = gone && strings.Contains(msg, "no such file")
		}
		if !gone {
			if res.SnapshotID != "" {
				repo.Run("forget", res.SnapshotID) // incomplete
			}
			return nil, backupError(err)
		}
	}
	if kind != kindSafety {
		updateBackupState(func(st *backupState) { st.app(a).Added = res.Added })
	}
	progress("  %s saved, %s new", humanSize(m.Bytes), humanSize(res.Added))
	return &proto.Snapshot{ID: res.SnapshotID, App: a.Name, AppID: id, Kind: kind, Time: time.Now().UTC(), Bytes: m.Bytes, OnServer: true}, nil
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
}

func showProgress(verb string) func(float64, int64) {
	return func(done float64, total int64) {
		progress("  %.0f%% of %s %s", done*100, humanSize(total), verb)
	}
}

// stageSQLite copies a database with its owner, mode and time. With damaged
// set it makes do with a plain copy if SQLite can't read it.
func stageSQLite(src, dst string, damaged bool) error {
	before, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !before.Mode().IsRegular() {
		return errors.New("not a regular file")
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	err = copySQLite(src, dst)
	if err == nil && !damaged {
		err = checkSQLite(dst, true)
	}
	if err != nil && damaged {
		os.Remove(dst)
		var out string
		if out, err = combined("cp", "--", src, dst); err != nil {
			err = errors.New(tail(out, 1))
		}
	}
	if err != nil {
		return err
	}
	st := before.Sys().(*syscall.Stat_t)
	return errors.Join(os.Chown(dst, int(st.Uid), int(st.Gid)), os.Chmod(dst, before.Mode().Perm()), os.Chtimes(dst, before.ModTime(), before.ModTime()))
}

func dumpDB(name, dst string) error {
	f, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	var stderr strings.Builder
	cmd := exec.Command("docker", "exec", pgContainer, "pg_dump", "-U", "postgres", "-Fc", "-Z0", name)
	cmd.Stdout, cmd.Stderr = f, &stderr
	if err := errors.Join(cmd.Run(), f.Close()); err != nil {
		return &proto.Error{Code: proto.CodeDatabase, Message: "pg_dump failed", Logs: tail(stderr.String(), 10)}
	}
	return nil
}

// backupStatus is what status shows about an app's backups, nil when the
// server has none.
func backupStatus(a *proto.App) *proto.BackupStatus {
	if !backupsEnabled() {
		return nil
	}
	return readBackupState().status(a, time.Now())
}

func (st *backupState) status(a *proto.App, now time.Time) *proto.BackupStatus {
	r := st.Apps[backupID(a)]
	if r == nil {
		r = &appBackups{}
	}
	s := &proto.BackupStatus{Last: r.Last, Bytes: r.Bytes, Error: r.Error, Tested: r.Tested}
	warn := func(format string, args ...any) { s.Warnings = append(s.Warnings, fmt.Sprintf(format, args...)) }
	for m, c := range st.Copies {
		if t, ok := c.Newest[backupID(a)]; ok && (s.Copied == nil || t.After(*s.Copied)) {
			s.Copied, s.CopiedTo = &t, m
		}
	}
	days := func(t time.Time) int { return int(now.Sub(t).Hours() / 24) }
	old := func(t time.Time) bool { return now.Sub(t) > staleBackup }
	ran := st.RanAt
	if ran.IsZero() {
		ran = st.EnabledAt
	}
	switch {
	case r.Last != nil && old(*r.Last):
		warn("The last good backup is %d days old.", days(*r.Last))
	case r.Last == nil && old(ran):
		warn("There is no backup yet, and the nightly run has not finished for %d days.", days(ran))
	}
	if r.Error != "" {
		warn("The last backup failed: %s", r.Error)
	}
	switch {
	case r.Last == nil:
	case s.Copied == nil && old(st.EnabledAt):
		warn("The backups are only on the server. Run `homebase backup` on the Mac that should keep copies.")
	case s.Copied != nil && old(*s.Copied) && !old(*r.Last):
		warn("The newest copy on %s is from %d days ago.", s.CopiedTo, days(*s.Copied))
	}
	if r.TestError != "" {
		warn("The last test restore failed: %s", r.TestError)
	}
	if a.BackupPaths == nil && len(a.Volumes) > 0 {
		list, _ := json.Marshal(a.Volumes)
		warn("The files in %s are not backed up. Set backup = %s (or [] for none) under [deploy] in homebase.toml and deploy.", strings.Join(a.Volumes, ", "), list)
	}
	return s
}
