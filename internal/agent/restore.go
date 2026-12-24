package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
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

// unpacked is a snapshot in a temporary docker volume. It is a volume so that
// its files are on the same disk as the app's and can be moved there.
type unpacked struct {
	manifest
	id    string
	name  string // of the volume
	dir   string
	stage string
	db    string // temporary Postgres database, if one was loaded
}

func (u *unpacked) remove() {
	if u.db != "" {
		psql(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE);`, u.db))
	}
	combined("docker", "volume", "rm", "-f", u.name)
}

// in returns where a path of the snapshot was unpacked to.
func (u *unpacked) in(p string) string { return filepath.Join(u.dir, p) }

const restoreLabel = "ship.restore"

// findSnapshot picks the snapshot with the given ID, or the app's newest.
func findSnapshot(repo *restic.Repo, a *proto.App, id string) (*restic.Snapshot, error) {
	list, err := repo.Snapshots()
	if err != nil {
		return nil, backupError(err)
	}
	for i := len(list) - 1; i >= 0; i-- {
		s := list[i]
		if id != "" && strings.HasPrefix(s.ID, id) || id == "" && !s.Safety() && s.AppID() == backupID(a) {
			return &s, nil
		}
	}
	return nil, proto.Errf(proto.CodeNotFound, "see `homebase backup ls`", "there is no such backup of %q on the server", a.Name)
}

// unpack restores a snapshot into a temporary volume, puts the SQLite copies
// in their places and checks them.
func unpack(repo *restic.Repo, s *restic.Snapshot) (_ *unpacked, err error) {
	if old, _ := output("docker", "volume", "ls", "-q", "--filter", "label="+restoreLabel); old != "" {
		combined("docker", append([]string{"volume", "rm", "-f"}, strings.Fields(old)...)...) // of one that was cut off
	}
	if err := needSpace(s.Bytes(), "unpack the backup"); err != nil {
		return nil, err
	}
	u := &unpacked{id: s.ID, name: "ship-restore-" + randHex(4)}
	if out, err := combined("docker", "volume", "create", "--label", restoreLabel+"=1", u.name); err != nil {
		return nil, &proto.Error{Code: proto.CodeContainer, Message: "cannot create a temporary volume", Logs: tail(out, 5)}
	}
	defer func() {
		if err != nil {
			u.remove()
		}
	}()
	dir, err := output("docker", "volume", "inspect", "--format", "{{.Mountpoint}}", u.name)
	if err != nil {
		return nil, err
	}
	u.dir = strings.TrimSpace(dir)
	progress("Unpacking the backup of %s (%s)", s.Time.UTC().Format("2006-01-02 15:04 UTC"), humanSize(s.Bytes()))
	if _, err := repo.RunJSON(showProgress("unpacked"), "restore", s.ID, "--target", u.dir, "--verify"); err != nil {
		return nil, backupError(err)
	}
	found, _ := filepath.Glob(filepath.Join(u.dir, backupStage, "*", "manifest.json"))
	if len(found) != 1 {
		return nil, proto.Errf(proto.CodeBackup, "", "the backup has no manifest")
	}
	u.stage = filepath.Dir(found[0])
	b, err := os.ReadFile(found[0])
	if err == nil {
		err = json.Unmarshal(b, &u.manifest)
	}
	if err != nil {
		return nil, err
	}

	root, err := os.OpenRoot(u.dir) // links in the app's files must not lead out of it
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel := func(p string) string { return strings.TrimPrefix(path.Clean(p), "/") }
	for _, db := range u.SQLite {
		progress("Checking %s", db.Path)
		if err := checkSQLite(u.in(db.File), false); err != nil {
			return nil, proto.Errf(proto.CodeBackup, "restore another one: homebase backup ls", "%s in this backup: %v", db.Path, err)
		}
		if err := root.MkdirAll(path.Dir(rel(db.Source)), 0o755); err != nil {
			return nil, err
		}
		if err := root.Rename(rel(db.File), rel(db.Source)); err != nil {
			return nil, err
		}
	}
	for _, p := range u.Paths {
		if _, err := root.Lstat(rel(p.Source)); err != nil {
			return nil, proto.Errf(proto.CodeBackup, "", "%s is missing in the backup", p.Path)
		}
	}
	return u, nil
}

// loadDump loads the snapshot's Postgres dump into a temporary database.
// Without an owner, objects belong to postgres.
func (u *unpacked) loadDump(owner string) (int, error) {
	f, err := os.Open(filepath.Join(u.stage, "postgres.dump"))
	if err != nil {
		return 0, err
	}
	defer f.Close()
	progress("Loading the Postgres dump into a temporary database")
	name := "restore_" + randHex(6)
	if _, err := psql(fmt.Sprintf(`CREATE DATABASE "%[1]s"; REVOKE ALL ON DATABASE "%[1]s" FROM PUBLIC;`, name)); err != nil {
		return 0, err
	}
	u.db = name
	args := []string{"exec", "-i", pgContainer, "pg_restore", "-U", "postgres", "-d", name, "--exit-on-error"}
	if owner == "" {
		args = append(args, "--no-owner", "--no-acl")
	} else if _, err := psql(fmt.Sprintf(`ALTER DATABASE "%s" OWNER TO "%s";`, name, owner)); err != nil {
		return 0, err
	}
	var out bytes.Buffer
	cmd := exec.Command("docker", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = f, &out, &out
	if err := cmd.Run(); err != nil {
		return 0, &proto.Error{Code: proto.CodeDatabase, Message: "the Postgres dump could not be loaded", Logs: tail(out.String(), 10)}
	}
	n, err := output("docker", "exec", pgContainer, "psql", "-U", "postgres", "-d", name, "-Atc", "SELECT count(*) FROM pg_stat_user_tables")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(n))
}

// ---- test ------------------------------------------------------------------

// testBackup unpacks a backup as a restore would, checks it and removes it.
func testBackup(repo *restic.Repo, a *proto.App, id string) (*proto.BackupCheck, error) {
	s, err := findSnapshot(repo, a, id)
	if err != nil {
		return nil, err
	}
	u, err := unpack(repo, s)
	if err != nil {
		return nil, err
	}
	defer u.remove()
	res := &proto.BackupCheck{App: u.App, Snapshot: s.ID}
	for _, p := range u.Paths {
		err := filepath.WalkDir(u.in(p.Source), func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				fi, err := d.Info()
				if err != nil {
					return err
				}
				res.Files++
				res.Bytes += fi.Size()
			}
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	if u.Files > 0 && res.Files == 0 {
		return nil, proto.Errf(proto.CodeBackup, "", "the backup should have %d files, but has none", u.Files)
	}
	for _, db := range u.SQLite {
		res.SQLite = append(res.SQLite, db.Path)
	}
	if _, err := os.Stat(filepath.Join(u.stage, "app.json")); err != nil {
		return nil, proto.Errf(proto.CodeBackup, "", "homebase's record of the app is missing in the backup")
	}
	if u.Postgres {
		if res.Tables, err = u.loadDump(""); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func testAndRecord(repo *restic.Repo, a *proto.App, id string) (*proto.BackupCheck, error) {
	res, err := testBackup(repo, a, id)
	if _, known := readBackupState().Apps[backupID(a)]; known {
		now := time.Now().UTC()
		updateBackupState(func(st *backupState) {
			r := st.app(a)
			r.TriedTest = &now
			if r.TestError = ""; err != nil {
				r.TestError = err.Error()
			} else {
				r.Tested = &now
			}
		})
	}
	return res, err
}

// testDue tests the newest backup of every app once a week.
func testDue(repo *restic.Repo, apps []*proto.App) {
	st := readBackupState()
	for _, a := range apps {
		r := st.Apps[backupID(a)]
		if r == nil || r.Last == nil || r.TriedTest != nil && r.TestError == "" && time.Since(*r.TriedTest) < testEvery {
			continue
		}
		progress("Testing the backup of %s", a.Name)
		if _, err := testAndRecord(repo, a, ""); err != nil {
			progress("  failed: %v", err)
		}
	}
}

// ---- restore ---------------------------------------------------------------

// backupRestore puts a backup in place of the app's data. Everything is
// unpacked and checked first; the app stops only while files are moved.
func backupRestore(repo *restic.Repo, name, id string, withEnv bool) (any, error) {
	// finish also when the connection drops
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	if err := checkAppName(name); err != nil {
		return nil, err
	}
	a, err := loadApp(name)
	var pe *proto.Error
	isNew := errors.As(err, &pe) && pe.Code == proto.CodeNotFound
	if err != nil && !isNew {
		return nil, err
	}
	if isNew {
		if owner := dataOwner(name); owner != "" {
			return nil, renamedError(name, owner)
		}
		a = &proto.App{Name: name}
	}
	s, err := findSnapshot(repo, a, id)
	if err != nil {
		return nil, err
	}
	u, err := unpack(repo, s)
	if err != nil {
		return nil, err
	}
	defer u.remove()
	if isNew {
		if a, err = u.record(name); err != nil {
			return nil, err
		}
	}
	unlock, err := lockApp(name)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if !isNew { // as of the lock
		if a, err = loadApp(name); err != nil {
			return nil, err
		}
	}
	hadVolumes := len(a.Volumes)
	for _, p := range u.Paths {
		if err := addVolumes(a, []string{p.Volume}); err != nil {
			return nil, err
		}
	}

	// the database, next to the one in use
	env, _, err := readEnv(filepath.Join(u.stage, "env"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var d *proto.Database
	if u.Postgres {
		if err := ensurePostgres(); err != nil {
			return nil, err
		}
		if d, err = u.ensureRole(a.Name, env); err != nil {
			return nil, err
		}
		if _, err := u.loadDump(d.User); err != nil {
			return nil, err
		}
	}

	res := map[string]any{"app": a.Name, "snapshot": s.ID, "time": s.Time.UTC(), "paths": u.paths(), "postgres": u.Postgres, "new": isNew, "deployed": a.Current != nil}
	if !isNew {
		progress("Saving the present state first")
		var now []string
		for _, p := range u.Paths {
			now = append(now, p.Path)
		}
		safety, err := snapshotApp(repo, a, kindSafety, now)
		if err != nil {
			return nil, err
		}
		res["safety_snapshot"] = safety.ID
	}

	// no job may start while files are moved
	for _, j := range a.Jobs {
		unlock, ok := lockJob(a.Name, j.Name)
		if !ok {
			return nil, proto.Errf(proto.CodeLocked, "wait for it, or stop it with `homebase job stop "+j.Name+"`", "the job %q is running and may be using the files", j.Name)
		}
		defer unlock()
	}
	if a.Current != nil {
		progress("Stopping the app")
		if out, err := combined("docker", "stop", "-t", "30", a.Current.Container); err != nil {
			return nil, &proto.Error{Code: proto.CodeContainer, Message: "cannot stop the app", Logs: tail(out, 5)}
		}
	}
	progress("Putting the data in place")
	err = u.install(a, d)
	if err == nil && (isNew || withEnv) {
		err = u.installEnv(a.Name, env, isNew)
		res["env"] = true
	}
	if err == nil && (isNew || len(a.Volumes) != hadVolumes) {
		a.UpdatedAt = time.Now().UTC()
		err = saveApp(a)
	}
	if a.Current != nil {
		progress("Starting the app")
		if out, serr := combined("docker", "start", a.Current.Container); serr != nil && err == nil {
			err = &proto.Error{Code: proto.CodeContainer, Message: "the backup is restored, but the app did not start", Logs: tail(out, 10)}
		}
		if err == nil {
			err = waitRestarted(a)
		}
	}
	if err != nil {
		if sid, ok := res["safety_snapshot"].(string); ok && errors.As(err, &pe) {
			pe.Hint = strings.TrimPrefix(pe.Hint+"; go back to the state before with `homebase backup restore "+a.Name+" --at "+sid[:8]+" --yes`", "; ")
		}
		return nil, err
	}
	return res, nil
}

func (u *unpacked) paths() []string {
	out := []string{}
	for _, p := range u.Paths {
		out = append(out, p.Path)
	}
	return out
}

// record is homebase's record for an app that this server doesn't have: the
// saved one without its releases. The next deploy completes it.
func (u *unpacked) record(name string) (*proto.App, error) {
	b, err := os.ReadFile(filepath.Join(u.stage, "app.json"))
	if err != nil {
		return nil, err
	}
	var a proto.App
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, err
	}
	if p := volumePrefix(&a); p != name {
		a.VolumePrefix = p
	}
	a.Name = name
	a.Current, a.Previous, a.Jobs, a.Seeded, a.CertByShip = nil, nil, nil, false, false
	// the other server's default domain, or one another app has by now
	base := ""
	if cfg, err := readServerConfig(); err == nil {
		base = cfg.BaseDomain
	}
	if u.BaseDomain != base && a.Domain == u.App+"."+u.BaseDomain || a.Domain != "" && checkDomainFree(&a, a.Domain) != nil {
		a.Domain, a.URL = "", ""
	}
	a.Aliases = slices.DeleteFunc(a.Aliases, func(d string) bool { return checkDomainFree(&a, d) != nil })
	return &a, nil
}

// ensureRole returns the app's database, creating the one from the backup, with
// its user, on a server that doesn't have it.
func (u *unpacked) ensureRole(app string, env map[string]string) (*proto.Database, error) {
	d, err := loadDB(app)
	if err != nil || d != nil {
		return d, err
	}
	b, err := os.ReadFile(filepath.Join(u.stage, "db.json"))
	if err != nil {
		return nil, err
	}
	d = &proto.Database{}
	if err := json.Unmarshal(b, d); err != nil {
		return nil, err
	}
	link, err := url.Parse(env["DATABASE_URL"])
	pw := ""
	if err == nil && link.User != nil {
		pw, _ = link.User.Password()
	}
	ident := func(s string) bool { return appNameRe.MatchString(strings.ReplaceAll(s, "_", "-")) }
	if pw == "" || strings.ContainsAny(pw, `'\`) || !ident(d.Name) || !ident(d.User) {
		return nil, proto.Errf(proto.CodeDatabase, "", "the backup's DATABASE_URL has no usable password")
	}
	n, err := psql(fmt.Sprintf("SELECT count(*) FROM pg_database WHERE datname = '%s';", d.Name))
	if err != nil {
		return nil, err
	}
	if n != "0" {
		return nil, proto.Errf(proto.CodeDatabase, "", "database %q already exists in the shared Postgres but is not linked to this app", d.Name)
	}
	if n, err = psql(fmt.Sprintf("SELECT count(*) FROM pg_roles WHERE rolname = '%s';", d.User)); err != nil {
		return nil, err
	}
	verb := "CREATE"
	if n != "0" {
		verb = "ALTER"
	}
	if _, err := psql(fmt.Sprintf(`%s ROLE "%s" LOGIN PASSWORD '%s';`, verb, d.User, pw)); err != nil {
		return nil, err
	}
	d.Host, d.CreatedAt = pgContainer, time.Now().UTC()
	return d, nil
}

// install moves the unpacked files and database to where the app has them.
// When something fails, what was moved is moved back.
func (u *unpacked) install(a *proto.App, d *proto.Database) (err error) {
	type move struct{ from, to string }
	var done []move
	rename := func(from, to string) error {
		if err := os.Rename(from, to); err != nil {
			return err
		}
		done = append(done, move{from, to})
		return nil
	}
	defer func() {
		if err != nil {
			for i := len(done) - 1; i >= 0; i-- {
				err = errors.Join(err, os.Rename(done[i].to, done[i].from))
			}
		}
	}()
	for i, p := range u.Paths {
		dir, err := volumeDir(a, p.Volume)
		if err != nil {
			return err
		}
		if entries, err := os.ReadDir(dir); err == nil && len(entries) == 0 {
			// a new volume: the app's user must be able to write to it
			if err := errors.Join(os.Chown(dir, p.UID, p.GID), os.Chmod(dir, p.Mode)); err != nil {
				return err
			}
		}
		aside := filepath.Join(u.dir, "before", strconv.Itoa(i))
		if err := os.MkdirAll(aside, 0o700); err != nil {
			return err
		}
		src, dst := u.in(p.Source), filepath.Join(dir, p.Rel)
		if p.Rel != "." {
			root, err := os.OpenRoot(dir)
			if err != nil {
				return err
			}
			err = mkdirs(root, path.Dir(p.Rel), p.UID, p.GID)
			root.Close()
			if err != nil {
				return err
			}
			if real, err := filepath.EvalSymlinks(filepath.Dir(dst)); err != nil || real != filepath.Dir(dst) {
				return proto.Errf(proto.CodeBackup, "", "%s goes through a symbolic link", p.Path)
			}
			if _, err := os.Lstat(dst); err == nil {
				if err := rename(dst, filepath.Join(aside, "old")); err != nil {
					return err
				}
			}
			// a write-ahead log belongs to the database that was there
			for _, s := range sqliteSidecars {
				if _, err := os.Lstat(dst + s); err == nil && slices.ContainsFunc(u.SQLite, func(db savedDB) bool { return db.Source == p.Source }) {
					if err := rename(dst+s, filepath.Join(aside, "old"+s)); err != nil {
						return err
					}
				}
			}
			if err := rename(src, dst); err != nil {
				return err
			}
			continue
		}
		// the volume itself: its folder stays, everything in it changes
		for _, step := range []move{{dst, aside}, {src, dst}} {
			entries, err := os.ReadDir(step.from)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if e.Name() == uploadDir {
					continue
				}
				if err := rename(filepath.Join(step.from, e.Name()), filepath.Join(step.to, e.Name())); err != nil {
					return err
				}
			}
		}
		if err := errors.Join(os.Chown(dst, p.UID, p.GID), os.Chmod(dst, p.Mode)); err != nil {
			return err
		}
	}
	if d == nil {
		return nil
	}
	n, err := psql(fmt.Sprintf("SELECT count(*) FROM pg_database WHERE datname = '%s';", d.Name))
	if err != nil {
		return err
	}
	old := "before_" + randHex(6)
	sql := fmt.Sprintf("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname IN ('%s', '%s');\nBEGIN;\n", d.Name, u.db)
	if n != "0" {
		sql += fmt.Sprintf("ALTER DATABASE \"%s\" RENAME TO \"%s\";\n", d.Name, old)
	}
	sql += fmt.Sprintf("ALTER DATABASE \"%s\" RENAME TO \"%s\";\nCOMMIT;", u.db, d.Name)
	if _, err := psql(sql); err != nil {
		return err
	}
	u.db = ""
	if n != "0" {
		u.db = old // dropped in the end
	}
	if cur, _ := loadDB(a.Name); cur == nil {
		if err := os.MkdirAll(appDir(a.Name), 0o700); err != nil {
			return err
		}
		return writeJSON(dbFile(a.Name), d)
	}
	return nil
}

// installEnv writes the backup's env. An app that is deployed keeps its
// DATABASE_URL: its database has the password in it.
func (u *unpacked) installEnv(app string, env map[string]string, isNew bool) error {
	file, err := ensureEnvFile(app)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(u.stage, "env"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || isNew {
		return errors.Join(err, writeFileAtomic(file, b, 0o600))
	}
	cur, _, err := readEnv(file)
	if err != nil {
		return err
	}
	_, order, err := readEnv(filepath.Join(u.stage, "env"))
	if err != nil {
		return err
	}
	if v, ok := cur["DATABASE_URL"]; ok {
		if _, had := env["DATABASE_URL"]; !had {
			order = append(order, "DATABASE_URL")
		}
		env["DATABASE_URL"] = v
	}
	return writeEnv(file, env, order)
}
