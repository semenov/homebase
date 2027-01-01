package cli

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/launchd"
	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/restic"
)

// The server backs up its apps every night into a restic repository. This Mac
// keeps a repository of its own per server and copies new backups into it
// (restic checks what it copies, so damage on the server doesn't spread).
const backupLabel = "dev.homebase.backup"

func backupCmd() *cobra.Command {
	var all, serverOnly bool
	c := &cobra.Command{
		Use:   "backup",
		Short: "Back up the deployed apps: files, databases and env; restore them",
		Long: `The server backs up every app each night: its Postgres database, its env, homebase's
record of it, and the files listed in homebase.toml:

  [deploy]
  backup = ["/data"]        # paths in volumes; leave out what can be rebuilt

This Mac then copies the backups over SSH into ~/Backups/homebase. They are encrypted, and
only what changed is stored. Kept are the last 7 days, 4 weeks and 6 months that have one.
SQLite databases are copied with SQLite's own backup function, so they can be in use.

  homebase backup                 back up this folder's app now (elsewhere, or with --all: every
                                  app) and copy it here; the first time also turns the nightly
                                  backups and copies on
  homebase backup ls [APP]        the backups, on the server and here
  homebase backup restore [APP] [--at DATE] --yes
                                  put a backup in place of the app's files and database
  homebase backup test [APP]      unpack one into a temporary volume and check it; the server
                                  does this weekly
  homebase backup key             the key: keep it in a password manager, too
  homebase backup offsite         a third copy on another machine: on, off, fetch
  homebase backup off             stop copying to this Mac; the copies stay`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runBackup(all, serverOnly) },
	}
	c.Flags().BoolVar(&all, "all", false, "every app on the server")
	c.Flags().BoolVar(&serverOnly, "server-only", false, "don't copy the backups to this machine")

	ls := &cobra.Command{Use: "ls [APP]", Aliases: []string{"list"}, Short: "The backups, on the server and on this machine", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runBackupList(firstArg(args)) }}

	var at, from string
	var yes, env bool
	restore := &cobra.Command{Use: "restore [APP]", Short: "Put a backup in place of the app's files and database", Args: cobra.MaximumNArgs(1),
		Long: `Replaces the files in the backed-up paths and the Postgres database with those of a backup.
It is unpacked and checked first, and the present state is saved as a backup of its own; the
app stops only while the files are swapped. The app keeps its env, unless --env is given.

On a server that doesn't have the app (a new one, say), this brings back its files, database
and env, also from the copies on this machine. Then run ` + "`homebase deploy`" + `.

--at takes a date (2026-12-18: the last backup up to the end of that day), a date and time
("2026-12-18 14:00"), or an ID from ` + "`homebase backup ls`" + `. The default is the newest backup.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runRestore(firstArg(args), at, from, env, yes)
		}}
	restore.Flags().StringVar(&at, "at", "", "date, date and time, or ID of the backup (default: the newest)")
	restore.Flags().StringVar(&from, "from", "", "take it from this machine's copies of another server (user@host)")
	restore.Flags().BoolVar(&env, "env", false, "also restore the env of an app that is deployed")
	restore.Flags().BoolVarP(&yes, "yes", "y", false, "confirm")

	var testAt string
	test := &cobra.Command{Use: "test [APP]", Short: "Unpack a backup into a temporary volume and check it", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runBackupTest(firstArg(args), testAt) }}
	test.Flags().StringVar(&testAt, "at", "", "date, date and time, or ID of the backup (default: the newest)")

	key := &cobra.Command{Use: "key", Short: "Print the key the backups are encrypted with", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runBackupKey() }}
	off := &cobra.Command{Use: "off", Short: "Stop copying backups to this Mac; the copies stay", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runBackupOff() }}
	// what the launch agent runs
	pull := &cobra.Command{Use: "pull", Short: "Copy new backups to this machine", Args: cobra.NoArgs, Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error { return pullAll() }}
	c.AddCommand(ls, restore, test, key, offsiteCmd(), off, pull)
	return c
}

// ---- this machine's copies -------------------------------------------------

// vault is this machine's repository with the copies of a server's backups.
type vault struct {
	Server  string     `json:"server"`
	Dir     string     `json:"dir"`
	Nightly bool       `json:"nightly"` // copied by the launch agent
	Copied  *time.Time `json:"copied,omitempty"`
	Checked *time.Time `json:"checked,omitempty"`
	Offsite *offsite   `json:"offsite,omitempty"` // a third copy

	path string // of this record; the key is next to it
}

func vaultsDir() string { return filepath.Join(filepath.Dir(config.Path()), "backup") }

func hostOf(server string) string {
	h := server[strings.LastIndex(server, "@")+1:]
	return strings.Map(func(r rune) rune {
		if r == '/' || r == ':' || r == os.PathSeparator {
			return '_'
		}
		return r
	}, h)
}

func openVault(server string) *vault {
	v := &vault{path: filepath.Join(vaultsDir(), hostOf(server)+".json")}
	if b, err := os.ReadFile(v.path); err == nil {
		json.Unmarshal(b, v)
	}
	v.Server = server
	if v.Dir == "" {
		base := os.Getenv("HOMEBASE_BACKUPS")
		if base == "" {
			home, _ := os.UserHomeDir()
			base = filepath.Join(home, "Backups", "homebase")
		}
		v.Dir = filepath.Join(base, hostOf(server))
	}
	return v
}

func vaults() []*vault {
	files, _ := filepath.Glob(filepath.Join(vaultsDir(), "*.json"))
	var out []*vault
	for _, f := range files {
		var v vault
		if b, err := os.ReadFile(f); err == nil && json.Unmarshal(b, &v) == nil && v.Server != "" {
			out = append(out, openVault(v.Server))
		}
	}
	return out
}

func (v *vault) save() error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writePrivate(v.path, b)
}

func writePrivate(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (v *vault) keyPath() string { return strings.TrimSuffix(v.path, ".json") + ".key" }

func (v *vault) key() string {
	b, _ := os.ReadFile(v.keyPath())
	return strings.TrimSpace(string(b))
}

func (v *vault) exists() bool { return v.key() != "" && (&restic.Repo{Path: v.Dir}).Exists() }

func (v *vault) repo() (*restic.Repo, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	cache = filepath.Join(cache, "homebase")
	bin, err := restic.Ensure(cache, func(f string, a ...any) { step(f, a...) })
	if err != nil {
		return nil, errf(proto.CodeBackup, "", "cannot install restic: %v", err)
	}
	return &restic.Repo{Bin: bin, Path: v.Dir, Password: v.key(), Cache: filepath.Join(cache, "restic")}, nil
}

// lock keeps others from changing the copies, here or in the offsite place:
// what is "" or ".offsite". The two don't wait for each other, as a first copy
// over a slow line takes hours; restic has locks of its own. v is read again.
func (v *vault) lock(what string) (func(), error) {
	if err := os.MkdirAll(vaultsDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(strings.TrimSuffix(v.path, ".json")+what+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		f.Close()
		if what != "" {
			return nil, errf(proto.CodeLocked, "it goes on in the background; see `homebase backup offsite`", "the backups of %s are being copied to the other machine already", v.Server)
		}
		return nil, errf(proto.CodeLocked, "it goes on in the background; see `homebase backup ls`", "the backups of %s are being copied already", v.Server)
	}
	*v = *openVault(v.Server)
	return func() { f.Close() }, nil
}

// update changes v's record, keeping what others have changed in it meanwhile.
func (v *vault) update(change func(*vault)) error {
	if err := os.MkdirAll(vaultsDir(), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(strings.TrimSuffix(v.path, ".json")+".record.lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	now := openVault(v.Server)
	change(now)
	if err := now.save(); err != nil {
		return err
	}
	*v = *now
	return nil
}

func backupErr(err error) error {
	var re *restic.Error
	if !errors.As(err, &re) {
		return err
	}
	e := errf(proto.CodeBackup, "", "restic %s failed", re.Op)
	e.Logs = lastLines(re.Output, 15)
	return e
}

// serverRepo adds the server's repository to repo, to copy from it.
func serverRepo(r *Remote, repo *restic.Repo) (*restic.Repo, error) {
	var in proto.BackupInfo
	if err := r.Agent(nil, &in, "backup", "info"); err != nil {
		return nil, err
	}
	both := *repo
	both.FromPath, both.FromPassword = "sftp:homebase:"+in.Repo, in.Key
	both.Options = []string{sftpOption(r)}
	return &both, nil
}

// sftpOption makes restic reach the server as homebase does, also through
// sudo. A connection of its own, as it may be in use for long.
func sftpOption(r *Remote) string { return sftpCommand(r.Target, r.shipd("backup", "sftp")) }

func sftpCommand(host string, command ...string) string {
	args := append([]string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "-o", "ServerAliveInterval=15", "-o", "ControlMaster=no", "-o", "ControlPath=none",
		host}, command...)
	for i, a := range args {
		args[i] = "'" + a + "'" // none has quotes
	}
	return "sftp.command=" + strings.Join(args, " ")
}

// copySnapshots runs `restic copy`, again when the connection drops: what has
// arrived is not copied twice.
func copySnapshots(repo *restic.Repo, ids []string) error {
	var err error
	for try := 0; try < 6; try++ {
		if try > 0 {
			step("The copy stopped (%v), trying again", err)
			time.Sleep(time.Duration(try*10) * time.Second)
			repo.Unlock()
			(&restic.Repo{Bin: repo.Bin, Cache: repo.Cache, Path: repo.FromPath, Password: repo.FromPassword, Options: repo.Options}).Unlock()
		}
		if !jsonOut && errPalette.on { // restic shows its progress
			cmd := repo.Cmd(append([]string{"copy"}, ids...)...)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = os.Stderr, &out
			if err = cmd.Run(); err != nil {
				err = &restic.Error{Op: "copy", Output: out.String()}
			}
		} else {
			_, err = repo.Run(append([]string{"copy"}, ids...)...)
		}
		if err == nil {
			return nil
		}
	}
	return backupErr(err)
}

// pull copies the server's new backups to this machine.
func (v *vault) pull(r *Remote) (int, error) {
	unlock, err := v.lock("")
	if err != nil {
		return 0, err
	}
	defer unlock()
	var on struct {
		Snapshots []proto.Snapshot `json:"snapshots"`
	}
	if err := r.Agent(nil, &on, "backup", "list"); err != nil {
		return 0, err
	}
	if v.key() == "" {
		if (&restic.Repo{Path: v.Dir}).Exists() {
			return 0, errf(proto.CodeBackup, "put it back into "+short(v.keyPath())+", or move "+short(v.Dir)+" away to start over", "the key of the backups in %s is gone", short(v.Dir))
		}
		var in proto.BackupInfo
		if err := r.Agent(nil, &in, "backup", "info"); err != nil {
			return 0, err
		}
		if err := writePrivate(v.keyPath(), []byte(in.Key+"\n")); err != nil {
			return 0, err
		}
	}
	repo, err := v.repo()
	if err != nil {
		return 0, err
	}
	both, err := serverRepo(r, repo)
	if err != nil {
		return 0, err
	}
	if !repo.Exists() {
		step("Creating %s", short(v.Dir))
		if err := os.MkdirAll(v.Dir, 0o700); err != nil {
			return 0, err
		}
		if _, err := both.Run("init", "--copy-chunker-params"); err != nil {
			return 0, backupErr(err)
		}
	}
	repo.Unlock()
	have, err := repo.Snapshots()
	if err != nil {
		return 0, backupErr(err)
	}
	ids, bytes := missing(have, on.Snapshots)
	if len(ids) > 0 {
		step("Copying %d backups to %s %s", len(ids), short(v.Dir), errPalette.dim("(of "+humanBytes(bytes)+", only what is new)"))
		if err := copySnapshots(both, ids); err != nil {
			return 0, err
		}
		if err := repo.Retain(); err != nil {
			return 0, backupErr(err)
		}
	}
	checked := v.Checked
	if checked == nil || time.Since(*checked) > 7*24*time.Hour {
		step("Checking the copies")
		if _, err := repo.Run("check", "--read-data-subset", "5%"); err != nil {
			return 0, backupErr(err)
		}
		now := time.Now().UTC()
		checked = &now
	}
	if have, err = repo.Snapshots(); err != nil {
		return 0, backupErr(err)
	}
	now := time.Now().UTC()
	if err := v.update(func(n *vault) { n.Copied, n.Checked = &now, checked }); err != nil {
		return 0, err
	}
	return len(ids), reportCopies(r, proto.BackupCopied{Machine: machineName()}, have)
}

// missing returns the backups in list that a repository with have needs, and
// their size. An older one that it lacks was there and has been dropped.
func missing(have []restic.Snapshot, list []proto.Snapshot) (ids []string, bytes int64) {
	known, newest := map[string]bool{}, map[string]time.Time{}
	for _, s := range have {
		i := s.Info()
		known[i.Key()] = true
		if !s.Safety() && s.Time.After(newest[s.AppID()]) {
			newest[s.AppID()] = s.Time.UTC()
		}
	}
	for _, s := range list {
		if known[s.Key()] || !s.Time.After(newest[s.AppID]) {
			continue
		}
		ids = append(ids, s.ID)
		bytes += s.Bytes
	}
	return ids, bytes
}

func machineName() string {
	if out, err := exec.Command("scutil", "--get", "ComputerName").Output(); err == nil && len(strings.TrimSpace(string(out))) > 0 {
		return strings.TrimSpace(string(out))
	}
	h, _ := os.Hostname()
	return cmp.Or(h, "this machine")
}

// pullAll is the launch agent's run. It must not install shipd: an older
// homebase on this Mac would then replace a newer one on the server, at night.
func pullAll() error {
	var failed []string
	for _, v := range vaults() {
		if !v.Nightly {
			continue
		}
		err := v.pullQuietly()
		now := time.Now().Format("2006-01-02 15:04:05")
		if err == nil {
			fmt.Printf("%s %s: ok\n", now, v.Server)
			continue
		}
		fmt.Printf("%s %s: %v\n", now, v.Server, err)
		var e *Error
		if errors.As(err, &e) && e.Logs != "" {
			fmt.Println(e.Logs)
		}
		failed = append(failed, v.Server)
		old := func(t *time.Time) bool { return t == nil || time.Since(*t) > 48*time.Hour }
		text := ""
		switch {
		case old(v.Copied):
			text = "No new copy for over 2 days."
		case v.Offsite != nil && old(v.Offsite.Copied):
			text = "No new offsite copy for over 2 days."
		}
		if text != "" {
			exec.Command("osascript", "-e", `display notification "`+text+` See ~/Library/Logs/homebase/backup.log" with title "homebase: backups are not copied"`).Run()
		}
	}
	if len(failed) > 0 {
		return errf(proto.CodeBackup, "", "not copied: %s", strings.Join(failed, ", "))
	}
	return nil
}

func (v *vault) pullQuietly() error {
	var r *Remote
	var err error
	for try := 0; try < 10; try++ { // the Mac may have just woken up, without a network yet
		if try > 0 {
			time.Sleep(30 * time.Second)
		}
		if r, err = connectAsIs(v.Server); err == nil {
			break
		}
	}
	if err == nil {
		_, err = v.pull(r)
	} else {
		r = nil
	}
	if v.Offsite == nil {
		return err
	}
	// also when the server is down: what this Mac has goes there
	if _, oerr := v.pushOffsite(r); oerr != nil {
		if err != nil {
			return errors.Join(err, oerr)
		}
		return oerr
	}
	return err
}

func installBackupAgent() error {
	exe, err := stableExecutable()
	if err != nil {
		return err
	}
	job := &launchd.Job{
		Label:   backupLabel,
		Args:    []string{"/usr/bin/caffeinate", "-i", exe, "backup", "pull"},
		LogPath: logPath("backup"),
		// after the server's backup at 4; the later runs are for when one fails
		// or the Mac was off, and do nothing when there is nothing new
		Hours: []int{5, 8, 12, 16, 20},
		Env:   map[string]string{},
	}
	for _, k := range []string{"HOMEBASE_CONFIG", "HOMEBASE_BACKUPS"} {
		if p := os.Getenv(k); p != "" {
			job.Env[k] = p
		}
	}
	if err := launchd.Start(job); err != nil {
		return errf(CodeLaunchd, "", "schedule the copies: %v", err)
	}
	return nil
}

// ---- commands --------------------------------------------------------------

// backupTarget is prodTarget with the app as an argument. Without one, outside
// of a project folder, the app is "".
func backupTarget(app string) (*Remote, string, error) {
	if app != "" {
		flagApp = app
	}
	cfg, proj, dir, err := currentProject()
	if err != nil {
		return nil, "", err
	}
	var d *config.Deploy
	if proj != nil {
		d = proj.Deploy
	}
	name := flagApp
	if name == "" && d != nil {
		if name, err = appName(cfg, dir, proj); err != nil {
			return nil, "", err
		}
	}
	server, err := resolveServer(cfg, d)
	if err != nil {
		return nil, "", err
	}
	r, err := Connect(server)
	return r, name, err
}

func needApp(app string) error {
	if app == "" {
		return errf(CodeUsage, "name it, or run this in its project folder", "which app?")
	}
	return nil
}

func runBackup(all, serverOnly bool) error {
	r, app, err := backupTarget("")
	if err != nil {
		return err
	}
	if all {
		app = ""
	}
	v := openVault(r.Target)
	b, _ := json.Marshal(proto.BackupInfo{Key: v.key()})
	if err := r.Agent(strings.NewReader(string(b)), nil, "backup", "enable"); err != nil {
		return err
	}
	var res struct {
		Snapshots []proto.Snapshot `json:"snapshots"`
		Copied    bool             `json:"copied"`
		Dir       string           `json:"dir,omitempty"`
		Nightly   bool             `json:"nightly_copies"`
		NewKey    bool             `json:"new_key,omitempty"`
		Offsite   string           `json:"offsite,omitempty"`
		Warnings  []string         `json:"warnings,omitempty"`
	}
	args := []string{"backup", "run"}
	if app != "" {
		args = append(args, "--app", app)
	}
	runErr := r.Agent(nil, &res, args...)
	var e *Error
	if runErr != nil && (!errors.As(runErr, &e) || e.Code != proto.CodeBackup || app != "") {
		return runErr
	}
	if !serverOnly { // also when one app failed
		first := v.key() == ""
		if _, err := v.pull(r); err != nil {
			return err
		}
		res.Copied, res.Dir, res.NewKey = true, v.Dir, first
		if runtime.GOOS == "darwin" {
			if !v.Nightly || !launchd.Get(backupLabel).Loaded {
				if err := installBackupAgent(); err != nil {
					return err
				}
				if err := v.update(func(n *vault) { n.Nightly = true }); err != nil {
					return err
				}
			}
		}
		res.Nightly = v.Nightly
		if v.Offsite != nil {
			if _, err := v.pushOffsite(r); err != nil { // the backup is made and here; the next copy tries again
				res.Warnings = append(res.Warnings, fmt.Sprintf("The copy on %s is not up to date: %v", v.Offsite.Host, err))
			} else {
				res.Offsite = v.Offsite.String()
			}
		}
	}
	if runErr != nil {
		return runErr
	}
	emit(res, func(u *UI) {
		what := fmt.Sprintf("%d apps", len(res.Snapshots))
		if len(res.Snapshots) == 1 {
			what = res.Snapshots[0].App
		}
		u.OK("Backed up %s", what)
		if len(res.Snapshots) == 1 {
			u.KV("Backup", res.Snapshots[0].ID[:8]+u.p.dim(" · "+humanBytes(res.Snapshots[0].Bytes)))
		}
		u.KV("Server", r.Target+u.p.dim(" · every night at 4"))
		if res.Copied {
			when := ""
			if res.Nightly {
				when = " · every night at 5"
			}
			u.KV("Copy", short(v.Dir)+u.p.dim(when))
		}
		if res.Offsite != "" {
			u.KV("Offsite", res.Offsite)
		}
		warnLines(u, res.Warnings)
		if res.NewKey {
			u.Hint("The backups are encrypted. Put the key into your password manager, too:", "homebase backup key")
		}
	})
	return nil
}

// allSnapshots merges the backups on the server and on this machine, newest first.
func allSnapshots(r *Remote, v *vault) ([]proto.Snapshot, error) {
	var on struct {
		Snapshots []proto.Snapshot `json:"snapshots"`
	}
	serverErr := r.Agent(nil, &on, "backup", "list")
	list := on.Snapshots
	if v.exists() {
		have, err := localSnapshots(v)
		if err != nil {
			return nil, err
		}
		byKey := map[string]int{}
		for i, s := range list {
			byKey[s.Key()] = i
		}
		for _, s := range have {
			if i, ok := byKey[s.Key()]; ok {
				list[i].OnMac = true
				continue
			}
			list = append(list, s)
		}
	} else if serverErr != nil {
		return nil, serverErr
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Time.After(list[j].Time) })
	return list, nil
}

// ofApp keeps the backups of an app, also those from before it was renamed.
func ofApp(list []proto.Snapshot, app string) []proto.Snapshot {
	ids := map[string]bool{}
	for _, s := range list {
		if s.App == app {
			ids[s.AppID] = true
		}
	}
	var out []proto.Snapshot
	for _, s := range list {
		if ids[s.AppID] {
			out = append(out, s)
		}
	}
	return out
}

// pickSnapshot finds the backup --at means in a list that is newest first.
func pickSnapshot(list []proto.Snapshot, at string) (*proto.Snapshot, error) {
	var regular []proto.Snapshot
	for _, s := range list {
		if s.Kind != "safety" {
			regular = append(regular, s)
		}
	}
	if at == "" {
		if len(regular) == 0 {
			return nil, errf(proto.CodeNotFound, "see `homebase backup ls`", "there is no backup")
		}
		return &regular[0], nil
	}
	var limit time.Time
	if t, err := time.ParseInLocation("2006-01-02", at, time.Local); err == nil {
		limit = t.AddDate(0, 0, 1)
	} else {
		for _, layout := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "2006-01-02 15:04:05", time.RFC3339} {
			if t, err := time.ParseInLocation(layout, at, time.Local); err == nil {
				limit = t.Add(time.Second)
				break
			}
		}
	}
	if limit.IsZero() {
		var found []*proto.Snapshot
		for i := range list {
			if len(at) >= 4 && strings.HasPrefix(list[i].ID, at) {
				found = append(found, &list[i])
			}
		}
		if len(found) == 1 {
			return found[0], nil
		}
		return nil, errf(CodeUsage, `use a date like 2026-12-18 or "2026-12-18 14:00", or an ID from `+"`homebase backup ls`", "there is no backup %q", at)
	}
	for i := range regular {
		if regular[i].Time.Before(limit) {
			return &regular[i], nil
		}
	}
	hint := "see `homebase backup ls`"
	if len(regular) > 0 {
		hint = "the oldest is from " + regular[len(regular)-1].Time.Local().Format("2006-01-02 15:04")
	}
	return nil, errf(proto.CodeNotFound, hint, "there is no backup from %s or before", at)
}

func runBackupList(arg string) error {
	r, app, err := backupTarget(arg)
	if err != nil {
		return err
	}
	list, err := allSnapshots(r, openVault(r.Target))
	if err != nil {
		return err
	}
	if app != "" {
		list = ofApp(list, app)
	}
	emit(map[string]any{"app": app, "snapshots": append([]proto.Snapshot{}, list...)}, func(u *UI) {
		u.Head("BACKUPS  " + u.p.dim(cmp.Or(app, "all apps")+" on "+r.Target))
		if len(list) == 0 {
			u.Line("    " + u.p.dim("none yet: homebase backup"))
			return
		}
		nameW := 0
		for _, s := range list {
			nameW = max(nameW, len(s.App))
		}
		for _, s := range list {
			where := "server and here"
			switch {
			case !s.OnServer:
				where = "here"
			case !s.OnMac:
				where = "server"
			}
			note := ""
			if s.Kind == "safety" {
				note = " · before a restore"
			}
			name := ""
			if app == "" {
				name = fmt.Sprintf("%-*s  ", nameW, s.App)
			} else if s.App != app {
				note += " · as " + s.App
			}
			u.Line(fmt.Sprintf("    %s  %s%s  %s", u.p.blue(s.ID[:8]), name, s.Time.Local().Format("Mon 2006-01-02 15:04"), u.p.dim(fmt.Sprintf("%9s · %s%s", humanBytes(s.Bytes), where, note))))
		}
	})
	return nil
}

// ensureOnServer copies a backup that only this machine has to the server.
func ensureOnServer(r *Remote, v *vault, s *proto.Snapshot) (string, error) {
	if s.OnServer {
		return s.ID, nil
	}
	b, _ := json.Marshal(proto.BackupInfo{Key: v.key()})
	if err := r.Agent(strings.NewReader(string(b)), nil, "backup", "enable"); err != nil {
		return "", err
	}
	local, err := v.repo()
	if err != nil {
		return "", err
	}
	var in proto.BackupInfo
	if err := r.Agent(nil, &in, "backup", "info"); err != nil {
		return "", err
	}
	step("Copying the backup from this machine to the server %s", errPalette.dim("("+humanBytes(s.Bytes)+" unpacked)"))
	to := &restic.Repo{Bin: local.Bin, Cache: local.Cache, Path: "sftp:homebase:" + in.Repo, Password: in.Key,
		FromPath: local.Path, FromPassword: local.Password, Options: []string{sftpOption(r)}}
	if err := copySnapshots(to, []string{s.ID}); err != nil {
		return "", err
	}
	var on struct {
		Snapshots []proto.Snapshot `json:"snapshots"`
	}
	if err := r.Agent(nil, &on, "backup", "list"); err != nil {
		return "", err
	}
	for _, o := range on.Snapshots {
		if o.AppID == s.AppID && o.Time.Equal(s.Time) {
			return o.ID, nil
		}
	}
	return "", errf(CodeInternal, "", "the backup did not arrive on the server")
}

// findBackup looks for an app's backup on the server and in this machine's
// copies; for a server that has none, also in the copies of other servers.
func findBackup(r *Remote, app, at, from string) (*vault, *proto.Snapshot, error) {
	if from != "" {
		v := openVault(from)
		if !v.exists() {
			return nil, nil, errf(proto.CodeNotFound, "", "this machine has no copies of backups of %s", from)
		}
		list, err := localSnapshots(v)
		if err != nil {
			return nil, nil, err
		}
		s, err := pickSnapshot(ofApp(list, app), at)
		return v, s, err
	}
	v := openVault(r.Target)
	list, err := allSnapshots(r, v)
	if err == nil {
		if list = ofApp(list, app); len(list) > 0 {
			s, err := pickSnapshot(list, at)
			return v, s, err
		}
		err = errf(proto.CodeNotFound, "see `homebase backup ls`; `homebase backup` takes one", "there is no backup of %q", app)
	}
	var others []string
	for _, o := range vaults() {
		if o.path != v.path && o.exists() {
			if l, lerr := localSnapshots(o); lerr == nil && len(ofApp(l, app)) > 0 {
				others = append(others, o.Server)
			}
		}
	}
	if len(others) > 0 {
		return nil, nil, errf(proto.CodeNotFound, "to take it from this machine's copies, add --from "+others[0], "%s has no backup of %q, but there are copies from %s", r.Target, app, strings.Join(others, ", "))
	}
	return nil, nil, err
}

// localSnapshots lists this machine's copies, newest first.
func localSnapshots(v *vault) ([]proto.Snapshot, error) {
	repo, err := v.repo()
	if err != nil {
		return nil, err
	}
	have, err := repo.Snapshots()
	if err != nil {
		return nil, backupErr(err)
	}
	var list []proto.Snapshot
	for i := len(have) - 1; i >= 0; i-- {
		s := have[i].Info()
		s.OnMac = true
		list = append(list, s)
	}
	return list, nil
}

func runRestore(arg, at, from string, env, yes bool) error {
	r, app, err := backupTarget(arg)
	if err != nil {
		return err
	}
	if err := needApp(app); err != nil {
		return err
	}
	v, s, err := findBackup(r, app, at, from)
	if err != nil {
		return err
	}
	when := s.Time.Local().Format("Mon 2006-01-02 15:04")
	if !yes {
		again := "homebase backup restore " + app + " --at " + s.ID[:8]
		if from != "" {
			again += " --from " + from
		}
		if env {
			again += " --env"
		}
		return errf(proto.CodeConfirm, "run it again with --yes: "+again+" --yes",
			"this replaces the files and the database of %q on %s with the backup of %s (%s)", app, r.Target, when, humanBytes(s.Bytes))
	}
	id, err := ensureOnServer(r, v, s)
	if err != nil {
		return err
	}
	args := []string{"backup", "restore", "--app", app, "--snapshot", id}
	if env {
		args = append(args, "--env")
	}
	var res struct {
		App      string    `json:"app"`
		Snapshot string    `json:"snapshot"`
		Time     time.Time `json:"time"`
		Paths    []string  `json:"paths"`
		Postgres bool      `json:"postgres"`
		Env      bool      `json:"env"`
		New      bool      `json:"new"`
		Deployed bool      `json:"deployed"`
		Safety   string    `json:"safety_snapshot,omitempty"`
	}
	if err := r.Agent(nil, &res, args...); err != nil {
		return err
	}
	if res.Env && res.Deployed {
		if err := r.Agent(nil, nil, "restart", "--app", app, "--by", whoami()); err != nil { // a container gets its env when it is created
			return err
		}
	}
	emit(res, func(u *UI) {
		u.OK("Restored %s", app)
		u.KV("Backup", s.ID[:8]+u.p.dim(" · "+when))
		var what []string
		what = append(what, res.Paths...)
		if res.Postgres {
			what = append(what, "Postgres database")
		}
		if res.Env {
			what = append(what, "env")
		}
		u.KV("Restored", cmp.Or(strings.Join(what, ", "), "nothing: the backup has only the env, which --env restores"))
		if res.Safety != "" {
			u.KV("Before", res.Safety[:8]+u.p.dim(" · the state before; kept for 30 days"))
		}
		if !res.Deployed {
			u.Hint("The server has no release of it yet. In the project folder:", "homebase deploy")
		}
	})
	return nil
}

func runBackupTest(arg, at string) error {
	r, app, err := backupTarget(arg)
	if err != nil {
		return err
	}
	if err := needApp(app); err != nil {
		return err
	}
	v, s, err := findBackup(r, app, at, "")
	if err != nil {
		return err
	}
	id, err := ensureOnServer(r, v, s)
	if err != nil {
		return err
	}
	var res proto.BackupCheck
	if err := r.Agent(nil, &res, "backup", "test", "--app", app, "--snapshot", id); err != nil {
		return err
	}
	emit(res, func(u *UI) {
		u.OK("The backup of %s can be restored", app)
		u.KV("Backup", s.ID[:8]+u.p.dim(" · "+s.Time.Local().Format("Mon 2006-01-02 15:04")))
		u.KV("Files", fmt.Sprintf("%d", res.Files)+u.p.dim(" · "+humanBytes(res.Bytes)))
		for _, db := range res.SQLite {
			u.KV("SQLite", db+u.p.dim(" · integrity check passed"))
		}
		if res.Tables > 0 {
			u.KV("Postgres", fmt.Sprintf("%d tables", res.Tables)+u.p.dim(" · loaded into a temporary database"))
		}
	})
	return nil
}

func runBackupKey() error {
	cfg, proj, _, err := currentProject()
	if err != nil {
		return err
	}
	server, err := resolveServer(cfg, proj.Settings())
	if err != nil {
		return err
	}
	v := openVault(server)
	key := v.key() // also when the server is gone
	if key == "" {
		r, err := Connect(server)
		if err != nil {
			return err
		}
		var in proto.BackupInfo
		if err := r.Agent(nil, &in, "backup", "info"); err != nil {
			return err
		}
		key = in.Key
	}
	emit(map[string]string{"server": server, "key": key, "dir": v.Dir}, func(u *UI) {
		u.Line("    " + u.p.bold(key))
		u.gap()
		u.Para("The backups of %s can't be read without this key. It is in %s and on the server; keep it in a password manager, too. "+
			"The copies are a restic repository, so `restic -r %s restore` with this key as the password also works without homebase.", server, short(v.keyPath()), short(v.Dir))
	})
	return nil
}

func runBackupOff() error {
	list := vaults()
	n := 0
	for _, v := range list {
		if v.Nightly {
			n++
			if err := v.update(func(n *vault) { n.Nightly = false }); err != nil {
				return err
			}
		}
	}
	if runtime.GOOS == "darwin" {
		if err := launchd.Remove(backupLabel); err != nil {
			return errf(CodeLaunchd, "", "%v", err)
		}
	}
	emit(map[string]any{"stopped": n > 0}, func(u *UI) {
		u.Off("Backups are no longer copied to this Mac")
		for _, v := range list {
			u.KV("Kept", short(v.Dir))
			if v.Offsite != nil {
				u.KV("Kept", v.Offsite.String()+u.p.dim(" · no longer updated either"))
			}
		}
		u.Para("The server goes on backing up every night.")
	})
	return nil
}

// ---- status ----------------------------------------------------------------

// backupLines shows in status how an app's backups are doing.
func backupLines(u *UI, st *proto.AppStatus) {
	b := st.Backup
	if b == nil {
		if st.Database != nil || len(st.Volumes) > 0 {
			u.KV("Backup", u.p.dim("off · turn on with homebase backup"))
		}
		return
	}
	if b.Last == nil {
		u.KV("Backup", u.p.dim("none yet · runs every night"))
		return
	}
	s := " · " + humanBytes(b.Bytes)
	if b.Copied != nil {
		s += " · copy on " + b.CopiedTo + " from " + ago(*b.Copied) + " ago"
	}
	if b.Offsite != nil {
		s += " · on " + b.OffsiteOn + " from " + ago(*b.Offsite) + " ago"
	}
	if b.Tested != nil {
		s += " · tested " + ago(*b.Tested) + " ago"
	}
	u.KV("Backup", ago(*b.Last)+" ago"+u.p.dim(s))
}
