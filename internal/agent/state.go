package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/semenov/homebase/internal/proto"
)

// Where shipd keeps its records. They are set together, so that tests can use
// another folder.
var (
	stateDir   string
	appsDir    string // a folder per app: app.json, env, db.json, jobs/
	serverFile string

	pgAdminFile string
	backupsDir  string // database dumps by `homebase db backup`

	backupDir       string // the restic repository and what belongs to it
	backupRepoDir   string
	backupKeyFile   string
	backupStage     string
	backupStateFile string

	sharesDir   string
	tunnelsFile string
)

func init() { setStateDir("/var/lib/ship") }

func setStateDir(dir string) {
	stateDir = dir
	appsDir = dir + "/apps"
	serverFile = dir + "/server.json"
	pgAdminFile = dir + "/postgres.json"
	backupsDir = dir + "/backups"
	backupDir = dir + "/backup"
	backupRepoDir = backupDir + "/repo"
	backupKeyFile = backupDir + "/key"
	backupStage = backupDir + "/stage"
	backupStateFile = backupDir + "/state.json"
	sharesDir = dir + "/shares"
	tunnelsFile = dir + "/tunnels.json"
}

func appDir(name string) string  { return filepath.Join(appsDir, name) }
func appLock(name string) string { return filepath.Join(appDir(name), "lock") }

func loadApp(name string) (*proto.App, error) {
	if err := checkAppName(name); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(appDir(name), "app.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, proto.Errf(proto.CodeNotFound, "run `homebase ls` to see deployed apps", "app %q is not deployed on this server", name)
	}
	if err != nil {
		return nil, err
	}
	var a proto.App
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("cannot read the record of app %q: %w", name, err)
	}
	return &a, nil
}

func isNotFound(err error) bool {
	var pe *proto.Error
	return errors.As(err, &pe) && pe.Code == proto.CodeNotFound
}

// loadOrNew loads an app, or starts the record of a new one. Any other problem
// with the record is an error: it must not be replaced by an empty one.
func loadOrNew(name string) (a *proto.App, isNew bool, err error) {
	a, err = loadApp(name)
	if !isNotFound(err) {
		return a, false, err
	}
	if owner := dataOwner(name); owner != "" {
		return nil, false, renamedError(name, owner)
	}
	return &proto.App{Name: name, HealthPath: "/"}, true, nil
}

func saveApp(a *proto.App) error {
	a.Redirects = slices.DeleteFunc(slices.Clone(a.Redirects), func(d string) bool { return !redirects(a, d) }) // no longer aliases
	dir := appDir(a.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeJSON(filepath.Join(dir, "app.json"), a)
}

// readApps loads the records of all apps, except the named ones. One that
// can't be read is an error.
func readApps(except ...string) ([]*proto.App, error) { return eachApp(false, except) }

// listApps is readApps without the records that can't be read.
func listApps() ([]*proto.App, error) { return eachApp(true, nil) }

func eachApp(skipBroken bool, except []string) ([]*proto.App, error) {
	entries, err := os.ReadDir(appsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var apps []*proto.App
	for _, e := range entries {
		if !e.IsDir() || slices.Contains(except, e.Name()) {
			continue
		}
		a, err := loadApp(e.Name())
		if err == nil {
			apps = append(apps, a)
		} else if !skipBroken && !isNotFound(err) { // a folder without a record is an app that was never deployed
			return nil, err
		}
	}
	return apps, nil
}

// ---- files -----------------------------------------------------------------

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b, 0o600)
}

// writeFileAtomic replaces a file: others see the old or the new content, also
// after a power failure, and when two write at once.
func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	// the leading dot keeps it out of the globs with which proxies include files
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Chmod(mode), f.Sync(), f.Close()); err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// ---- locks -----------------------------------------------------------------

const (
	waitTurn = syscall.LOCK_EX
	tryOnly  = syscall.LOCK_EX | syscall.LOCK_NB
	tryRead  = syscall.LOCK_SH | syscall.LOCK_NB // fails only if somebody holds it alone
)

// errLocked is what lockFile returns when it may not wait.
var errLocked = errors.New("locked")

// lockFile takes the lock on a file, creating it. The func releases it; calling
// it again does nothing. So does the end of the process.
func lockFile(path string, how int) (func(), error) {
	for {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, err
		}
		for {
			if err = syscall.Flock(int(f.Fd()), how); err != syscall.EINTR {
				break
			}
		}
		if err != nil {
			f.Close()
			if err == syscall.EWOULDBLOCK {
				err = errLocked
			}
			return nil, err
		}
		// whoever had it may have deleted the file with its folder (destroy,
		// rename): then somebody else can lock a new one
		mine, err1 := f.Stat()
		now, err2 := os.Stat(path)
		if err1 == nil && err2 == nil && os.SameFile(mine, now) {
			return func() { f.Close() }, nil
		}
		f.Close()
	}
}

// lockServer takes a lock shared by all apps on the server, waiting for its
// turn.
func lockServer(file string) (func(), error) {
	return lockFile(filepath.Join(stateDir, file), waitTurn)
}

// lockApp serializes mutating operations on one app. What is saved under it must
// come from a record that was loaded under it: see takeApp.
func lockApp(name string) (func(), error) {
	unlock, err := lockFile(appLock(name), tryOnly)
	if err == errLocked {
		err = proto.Errf(proto.CodeLocked, "wait for the other deploy to finish and retry", "another operation on %q is in progress", name)
	}
	return unlock, err
}

// takeApp locks an app that exists and loads its record.
func takeApp(name string) (*proto.App, func(), error) {
	if _, err := loadApp(name); err != nil { // before the lock creates a folder for it
		return nil, nil, err
	}
	unlock, err := lockApp(name)
	if err != nil {
		return nil, nil, err
	}
	a, err := loadApp(name)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return a, unlock, nil
}
