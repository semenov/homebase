package cli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/restic"
)

// The offsite copy is a third one, for when the server and this Mac are both
// gone: a restic repository on any other machine that can be reached over SSH.
// This Mac writes it from its own copies. So the server has no access to it,
// and the machine needs no homebase, only SFTP. It never sees the key.
type offsite struct {
	Host    string     `json:"host"`                 // user@host or a name in ~/.ssh/config
	Dir     string     `json:"dir"`                  // relative to the home folder there, or absolute
	Limit   float64    `json:"limit_mbit,omitempty"` // megabits per second
	Copied  *time.Time `json:"copied,omitempty"`
	Checked *time.Time `json:"checked,omitempty"`
}

// offsiteReserve stays free on the other machine, which has its own work to do.
const offsiteReserve = 1 << 30

func offsiteCmd() *cobra.Command {
	c := &cobra.Command{Use: "offsite", Short: "Keep a third copy of the backups on another machine", Args: cobra.NoArgs,
		Long: `Keeps one more copy of the backups on another machine, in case the server and this Mac are
both lost. It can be any machine that you reach with SSH without a password; homebase needn't be
there, and it needs no root. This Mac sends new backups there right after copying them from the server.

  homebase backup offsite on user@host[:FOLDER]   start, and copy everything there now
  homebase backup offsite                         where it is and what it has
  homebase backup offsite off                     stop; what is there stays
  homebase backup offsite fetch user@host[:FOLDER] -s root@SERVER
                                                  bring the copies of SERVER's backups back to this
                                                  machine; asks for the key. Then restore as usual

FOLDER is homebase-backups/SERVER in the home folder there, unless you name another. On a slow line,
"on --limit-mbit 4" leaves room for others; an interrupted copy goes on where it stopped. The copy is
encrypted like the others. The key is not there, so keep it in a password manager
(homebase backup key): with the server and this Mac gone, it can't be read without it.`,
		RunE: func(cmd *cobra.Command, args []string) error { return runOffsite() }}
	var limit float64
	on := &cobra.Command{Use: "on USER@HOST[:FOLDER]", Short: "Start keeping a copy there", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runOffsiteOn(args[0], limit, cmd.Flags().Changed("limit-mbit"))
		}}
	on.Flags().Float64Var(&limit, "limit-mbit", 0, "use at most this many megabits per second (0: no limit)")
	off := &cobra.Command{Use: "off", Short: "Stop copying there; what is there stays", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return runOffsiteOff() }}
	fetch := &cobra.Command{Use: "fetch USER@HOST[:FOLDER]", Short: "Bring the copies back to this machine", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return runOffsiteFetch(args[0]) }}
	c.AddCommand(on, off, fetch)
	return c
}

var (
	offsiteHost = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@-]*$`)
	offsiteDir  = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`) // goes through a shell and into restic's repository name
)

func parseOffsite(addr, server string) (*offsite, error) {
	host, dir, _ := strings.Cut(addr, ":")
	dir = strings.TrimPrefix(dir, "~/")
	if dir == "" {
		dir = "homebase-backups/" + hostOf(server)
	}
	if !offsiteHost.MatchString(host) || !offsiteDir.MatchString(dir) || strings.HasPrefix(dir, "-") || filepath.Clean(dir) == "/" || filepath.Clean(dir) == "." {
		return nil, errf(CodeUsage, "like backup@203.0.113.20, or backup@203.0.113.20:/srv/copies; for another port, name the host in ~/.ssh/config", "%q is not a machine and a folder", addr)
	}
	if hostOf(host) == hostOf(server) {
		return nil, errf(CodeUsage, "name a machine that is somewhere else", "%s is the server whose backups these are", host)
	}
	return &offsite{Host: host, Dir: filepath.Clean(dir)}, nil
}

func (o *offsite) String() string { return o.Host + ":" + o.Dir }

// repo is the repository there, with the program and key of like.
func (o *offsite) repo(like *restic.Repo) *restic.Repo {
	return &restic.Repo{Bin: like.Bin, Cache: like.Cache, Password: like.Password, Path: "sftp:homebase:" + o.Dir,
		Options: []string{sftpCommand(o.Host, "-s", "sftp")}, Limit: int(math.Ceil(o.Limit * 1e6 / 8 / 1024))}
}

// free asks how much space there is, -1 if the machine won't say: an account
// may be allowed nothing but SFTP. It also shows whether SSH works at all.
func (o *offsite) free() (int64, error) {
	script := `d=` + shellQuote(o.Dir) + `; while [ ! -e "$d" ]; do d=$(dirname "$d"); done; df -Pk "$d"`
	var stdout, stderr bytes.Buffer
	cmd := exec.Command("ssh", sshArgs(o.Host, script)...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if e := sshError(err, stderr.String()); e != err {
			return 0, errf(proto.CodeSSH, "check that `ssh "+o.Host+"` works without a password prompt", "cannot reach %s: %s", o.Host, lastLines(stderr.String(), 1))
		}
	}
	return parseDF(stdout.String()), nil
}

func parseDF(out string) int64 {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	f := strings.Fields(lines[len(lines)-1])
	if len(lines) < 2 || len(f) < 6 {
		return -1
	}
	kb, err := strconv.ParseInt(f[3], 10, 64)
	if err != nil {
		return -1
	}
	return kb << 10
}

func (o *offsite) needSpace(need int64) error {
	free, err := o.free()
	if err == nil && free >= 0 && free < need+offsiteReserve {
		err = errf(proto.CodeBackup, "free some space there, or choose another machine", "not enough disk space on %s: %s are free, and %s must stay free", o.Host, humanBytes(free), humanBytes(offsiteReserve))
		if need > 0 {
			err = errf(proto.CodeBackup, "choose another machine", "not enough disk space on %s: the copy needs %s, and %s of %s must stay free", o.Host, humanBytes(need), humanBytes(offsiteReserve), humanBytes(free))
		}
	}
	return err
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// pushOffsite sends the backups in this machine's copies that the offsite one
// lacks. r, the server, is told about it; nil if it can't be reached.
func (v *vault) pushOffsite(r *Remote) (int, error) {
	unlock, err := v.lock(".offsite")
	if err != nil {
		return 0, err
	}
	defer unlock()
	if v.Offsite == nil { // turned off meanwhile
		return 0, nil
	}
	return v.pushTo(r, v.Offsite)
}

// pushTo is pushOffsite for a place that need not be v's yet. It becomes that
// when there is a repository, so that a first copy that is cut off goes on at night.
func (v *vault) pushTo(r *Remote, o *offsite) (int, error) {
	here, err := v.repo()
	if err != nil {
		return 0, err
	}
	have, err := here.Snapshots()
	if err != nil {
		return 0, backupErr(err)
	}
	if err := o.needSpace(0); err != nil {
		return 0, err
	}
	there := o.repo(here)
	created, err := there.Created()
	if err != nil {
		return 0, offsiteErr(o, err)
	}
	both := *there
	both.FromPath, both.FromPassword = here.Path, here.Password
	if !created {
		if v.Offsite != nil && v.Offsite.String() == o.String() && o.Copied != nil {
			return 0, errf(proto.CodeBackup, "if the disk there is mounted and it is really gone, start over with `homebase backup offsite on "+o.String()+"`", "the copies in %s are gone", o)
		}
		if err := o.needSpace(dirSize(v.Dir)); err != nil {
			return 0, err
		}
		step("Creating %s", o)
		if _, err := both.Run("init", "--copy-chunker-params"); err != nil {
			return 0, offsiteErr(o, err)
		}
	}
	if v.Offsite != o {
		if err := v.update(func(n *vault) { n.Offsite = o }); err != nil {
			return 0, err
		}
	}
	there.Unlock()
	got, err := there.Snapshots()
	if err != nil {
		return 0, offsiteErr(o, err)
	}
	list := make([]proto.Snapshot, len(have))
	for i := range have {
		list[i] = have[i].Info()
	}
	ids, size := missing(got, list)
	if len(ids) > 0 {
		step("Copying %d backups to %s %s", len(ids), o, errPalette.dim("(of "+humanBytes(size)+", only what is new)"))
		if err := copySnapshots(&both, ids); err != nil {
			return 0, err
		}
		if err := there.Retain(); err != nil {
			return 0, offsiteErr(o, err)
		}
		if got, err = there.Snapshots(); err != nil {
			return 0, offsiteErr(o, err)
		}
	}
	checked := o.Checked
	if checked == nil || time.Since(*checked) > 7*24*time.Hour {
		step("Checking the copies on %s", o.Host)
		if _, err := there.Run("check", "--read-data-subset", "5%"); err != nil {
			return 0, offsiteErr(o, err)
		}
		now := time.Now().UTC()
		checked = &now
	}
	now := time.Now().UTC()
	o.Copied, o.Checked = &now, checked
	if err := v.update(func(n *vault) { n.Offsite = o }); err != nil {
		return 0, err
	}
	if r == nil {
		return len(ids), nil
	}
	return len(ids), reportCopies(r, proto.BackupCopied{Machine: hostOf(o.Host), Offsite: true}, got)
}

func offsiteErr(o *offsite, err error) error {
	var re *restic.Error
	if errors.As(err, &re) && re.Code == restic.ExitWrongKey {
		return errf(proto.CodeBackup, "name another folder, or move that one away", "%s has backups with another key", o)
	}
	return backupErr(err)
}

// offsiteVault is this machine's copies of the server's backups. It doesn't
// need the server.
func offsiteVault() (*vault, error) {
	cfg, proj, _, err := currentProject()
	if err != nil {
		return nil, err
	}
	server, err := resolveServer(cfg, proj.Settings())
	if err != nil {
		return nil, err
	}
	return openVault(server), nil
}

func (v *vault) connectOrWarn() *Remote {
	r, err := connectAsIs(v.Server)
	if err != nil {
		step("Cannot reach %s, so its status won't show this: %v", v.Server, err)
		return nil
	}
	return r
}

func runOffsiteOn(addr string, limit float64, limitSet bool) error {
	if limit < 0 {
		return errf(CodeUsage, "", "--limit-mbit can't be negative")
	}
	v, err := offsiteVault()
	if err != nil {
		return err
	}
	o, err := parseOffsite(addr, v.Server)
	if err != nil {
		return err
	}
	if !v.exists() {
		return errf(proto.CodeBackup, "run `homebase backup --all` first", "this machine has no copies of the backups of %s, and it sends its own", v.Server)
	}
	unlock, err := v.lock(".offsite")
	if err != nil {
		return err
	}
	defer unlock()
	r := v.connectOrWarn()
	old := v.Offsite
	if o.Limit = limit; !limitSet && old != nil && old.String() == o.String() {
		o.Limit = old.Limit
	}
	if _, err := v.pushTo(r, o); err != nil {
		if v.Offsite == o {
			var e *Error
			if errors.As(err, &e) && e.Hint == "" {
				e.Hint = "what has arrived stays; the nightly copy goes on with it, or run this again"
			}
		}
		return err
	}
	if old != nil && hostOf(old.Host) != hostOf(o.Host) && r != nil {
		r.Agent(nil, nil, "backup", "forget-machine", "--app", hostOf(old.Host))
	}
	emit(map[string]any{"server": v.Server, "offsite": o, "nightly_copies": v.Nightly}, func(u *UI) {
		u.OK("The backups are also on %s", o.Host)
		u.KV("Folder", o.Dir)
		if v.Nightly {
			u.KV("Updated", "with every copy to this Mac"+u.p.dim(" · every night at 5"))
		} else {
			u.Hint("Nothing is copied at night yet. To turn that on:", "homebase backup")
		}
		if old != nil && old.String() != o.String() {
			u.KV("Kept", old.String()+u.p.dim(" · no longer updated"))
		}
		u.Hint("It is encrypted, and without the server and this Mac only the key opens it. Put it into your password manager:", "homebase backup key")
	})
	return nil
}

func runOffsiteOff() error {
	v, err := offsiteVault()
	if err != nil {
		return err
	}
	unlock, err := v.lock(".offsite")
	if err != nil {
		return err
	}
	defer unlock()
	o := v.Offsite
	if o != nil {
		if err := v.update(func(n *vault) { n.Offsite = nil }); err != nil {
			return err
		}
		if r := v.connectOrWarn(); r != nil {
			if err := r.Agent(nil, nil, "backup", "forget-machine", "--app", hostOf(o.Host)); err != nil {
				return err
			}
		}
	}
	emit(map[string]any{"stopped": o != nil, "offsite": o}, func(u *UI) {
		if o == nil {
			u.Off("There is no offsite copy")
			return
		}
		u.Off("Backups are no longer copied to %s", o.Host)
		u.KV("Kept", o.String())
	})
	return nil
}

func runOffsite() error {
	v, err := offsiteVault()
	if err != nil {
		return err
	}
	o := v.Offsite
	if o == nil {
		emit(map[string]any{"server": v.Server, "offsite": nil}, func(u *UI) {
			u.Off("There is no offsite copy of the backups of %s", v.Server)
			u.Hint("To keep one on another machine:", "homebase backup offsite on user@host")
		})
		return nil
	}
	free, err := o.free()
	if err != nil {
		return err
	}
	here, err := v.repo()
	if err != nil {
		return err
	}
	got, err := o.repo(here).Snapshots()
	if err != nil {
		return offsiteErr(o, err)
	}
	res := map[string]any{"server": v.Server, "offsite": o, "snapshots": len(got)}
	if len(got) > 0 {
		res["newest"] = got[len(got)-1].Time.UTC()
	}
	if free >= 0 {
		res["free_bytes"] = free
	}
	emit(res, func(u *UI) {
		u.OK("The backups of %s are also on %s", v.Server, o.Host)
		u.KV("Folder", o.Dir)
		if len(got) > 0 {
			u.KV("Backups", strconv.Itoa(len(got))+u.p.dim(" · the newest from "+got[len(got)-1].Time.Local().Format("Mon 2006-01-02 15:04")))
		}
		if o.Copied != nil {
			u.KV("Updated", ago(*o.Copied)+" ago")
		}
		if free >= 0 {
			u.KV("Free there", humanBytes(free))
		}
	})
	return nil
}

// readKey takes the key from stdin; typed, it isn't shown.
func readKey() (string, error) {
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		step("The key of the backups (`homebase backup key` showed it):")
		stty := func(arg string) {
			c := exec.Command("stty", arg)
			c.Stdin = os.Stdin
			c.Run()
		}
		stty("-echo")
		defer stty("echo")
	}
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	if line = strings.TrimSpace(line); line == "" {
		return "", errf(CodeUsage, "it is in your password manager if you put it there; give it on standard input", "the backups can't be read without their key")
	}
	return line, nil
}

// runOffsiteFetch rebuilds this machine's copies from the offsite ones.
func runOffsiteFetch(addr string) error {
	v, err := offsiteVault()
	if err != nil {
		return err
	}
	o, err := parseOffsite(addr, v.Server)
	if err != nil {
		return err
	}
	unlock, err := v.lock("")
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := o.free(); err != nil {
		return err
	}
	here, err := v.repo()
	if err != nil {
		return err
	}
	if here.Password == "" {
		if here.Exists() {
			return errf(proto.CodeBackup, "put it back into "+short(v.keyPath())+", or move "+short(v.Dir)+" away", "the key of the backups in %s is gone", short(v.Dir))
		}
		if here.Password, err = readKey(); err != nil {
			return err
		}
	}
	there := o.repo(here)
	created, err := there.Created()
	if err == nil && !created {
		return errf(proto.CodeNotFound, "the folder is named after the server the backups are of (-s); give another as "+o.Host+":FOLDER", "there are no backups in %s", o)
	}
	var got []restic.Snapshot
	if err == nil {
		got, err = there.Snapshots()
	}
	var re *restic.Error
	if errors.As(err, &re) && re.Code == restic.ExitWrongKey {
		return errf(proto.CodeBackup, "", "this is not the key of the backups in %s", o)
	} else if err != nil {
		return backupErr(err)
	}
	if v.key() == "" {
		if err := writePrivate(v.keyPath(), []byte(here.Password+"\n")); err != nil {
			return err
		}
	}
	both := *here
	both.FromPath, both.FromPassword, both.Options = there.Path, there.Password, there.Options
	if !here.Exists() {
		step("Creating %s", short(v.Dir))
		if err := os.MkdirAll(v.Dir, 0o700); err != nil {
			return err
		}
		if _, err := both.Run("init", "--copy-chunker-params"); err != nil {
			return backupErr(err)
		}
	}
	here.Unlock()
	have, err := here.Snapshots()
	if err != nil {
		return backupErr(err)
	}
	known := map[string]bool{}
	for _, s := range have {
		i := s.Info()
		known[i.Key()] = true
	}
	var ids []string
	apps := map[string]bool{}
	for _, s := range got {
		i := s.Info()
		apps[i.App] = true
		if !known[i.Key()] {
			ids = append(ids, s.ID)
		}
	}
	if len(ids) > 0 {
		step("Copying %d backups from %s to %s", len(ids), o, short(v.Dir))
		if err := copySnapshots(&both, ids); err != nil {
			return err
		}
	}
	if err := v.update(func(*vault) {}); err != nil {
		return err
	}
	emit(map[string]any{"server": v.Server, "dir": v.Dir, "copied": len(ids), "apps": len(apps)}, func(u *UI) {
		u.OK("The backups of %s are on this machine", v.Server)
		u.KV("Folder", short(v.Dir))
		u.KV("Backups", strconv.Itoa(len(got))+u.p.dim(" · of "+strconv.Itoa(len(apps))+" apps"))
		u.Hint("To bring an app back on a new server:", "homebase backup restore APP -s root@new-server --from "+v.Server+" --yes")
	})
	return nil
}

// reportCopies tells the server which backups a machine has, for its status.
func reportCopies(r *Remote, rep proto.BackupCopied, have []restic.Snapshot) error {
	rep.Newest = map[string]time.Time{}
	for _, s := range have {
		if !s.Safety() {
			rep.Newest[s.AppID()] = s.Time.UTC() // oldest first
		}
	}
	b, _ := json.Marshal(rep)
	return r.Agent(bytes.NewReader(b), nil, "backup", "copied")
}
