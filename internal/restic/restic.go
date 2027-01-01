// Package restic runs restic, which stores homebase's backups encrypted and
// without duplicates. It uses its own pinned copy of the program, on the server
// and on the Mac, so the two always understand each other.
package restic

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

const Version = "0.20.0"

// sums are the SHA-256 checksums of the official release files.
var sums = map[string]string{
	"darwin_amd64": "21f0070ef2bc6f3da2e33c070628e3e026e5237ba5fcddb1f9e0e8cabdd809d5",
	"darwin_arm64": "0962c515acd9fb6937a658e9d8505200f72a6a0c6a2d334c0290b8002377dfb7",
	"linux_amd64":  "0ccd9fa7885074a24603b051e01bf9bd8b5e45d6a1791e9d9887e9e9372107f7",
	"linux_arm64":  "1188daded239bccb5952a01d2ad33e77a0d3dc34f9d9fc1e7fdda618d44938ef",
}

// How many backups are kept.
const (
	KeepDaily   = 7
	KeepWeekly  = 4
	KeepMonthly = 6
	keepSafety  = "30d"
)

// Tags on a snapshot. id is the app's first name, which a rename doesn't change.
const (
	TagID     = "id:"
	TagApp    = "app:"
	TagKind   = "kind:" // nightly | manual | safety
	TagBytes  = "bytes:"
	TagSafety = "safety:" // instead of id: on the copy taken before a restore
)

// Ensure returns the path of restic in dir, downloading it the first time.
func Ensure(dir string, say func(string, ...any)) (string, error) {
	bin := filepath.Join(dir, "restic-"+Version)
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	sum, ok := sums[platform]
	if !ok {
		return "", fmt.Errorf("there is no restic for %s", platform)
	}
	say("Downloading restic %s, which stores the backups", Version)
	client := &http.Client{Timeout: 5 * time.Minute}
	resp, err := client.Get("https://github.com/restic/restic/releases/download/v" + Version + "/restic_" + Version + "_" + platform + ".bz2")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("downloading restic: %s", resp.Status)
	}
	packed, err := io.ReadAll(io.LimitReader(resp.Body, 200<<20))
	if err != nil {
		return "", fmt.Errorf("downloading restic: %w", err)
	}
	if got := sha256.Sum256(packed); hex.EncodeToString(got[:]) != sum {
		return "", errors.New("the downloaded restic has the wrong checksum")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".restic-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, bzip2.NewReader(bytes.NewReader(packed)))
	if err = errors.Join(err, f.Chmod(0o755), f.Close()); err != nil {
		return "", err
	}
	return bin, os.Rename(f.Name(), bin)
}

// Repo is a repository. From* name another one to copy from.
type Repo struct {
	Bin, Path, Password, Cache string
	FromPath, FromPassword     string
	Options                    []string // -o key=value
	Limit                      int      // KiB/s to and from another machine; 0: none
}

// Cmd prepares a restic command.
func (r *Repo) Cmd(args ...string) *exec.Cmd {
	wait := "30m"
	if args[0] == "forget" || args[0] == "prune" {
		wait = "1m" // they need the repository for themselves, and can be done next time
	}
	for _, o := range r.Options {
		args = append(args, "-o", o)
	}
	if r.Limit > 0 {
		n := strconv.Itoa(r.Limit)
		args = append(args, "--limit-upload", n, "--limit-download", n)
	}
	cmd := exec.Command(r.Bin, append(args, "--retry-lock", wait, "--cache-dir", r.Cache)...)
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "RESTIC_") {
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "RESTIC_REPOSITORY="+r.Path, "RESTIC_PASSWORD="+r.Password)
	if r.FromPath != "" {
		cmd.Env = append(cmd.Env, "RESTIC_FROM_REPOSITORY="+r.FromPath, "RESTIC_FROM_PASSWORD="+r.FromPassword)
	}
	return cmd
}

// Error is a failed restic command with what it printed.
type Error struct {
	Op, Output string
	Code       int
}

func (e *Error) Error() string {
	return fmt.Sprintf("restic %s failed: %s", e.Op, lastLine(e.Output))
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndex(s, "\n")+1:]
}

// Run runs a command and returns its stdout.
func (r *Repo) Run(args ...string) ([]byte, error) {
	cmd := r.Cmd(args...)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return out.Bytes(), &Error{Op: args[0], Output: errOut.String(), Code: cmd.ProcessState.ExitCode()}
	}
	return out.Bytes(), nil
}

// message is a line of restic's --json output.
type message struct {
	Type       string  `json:"message_type"`
	Percent    float64 `json:"percent_done"`
	TotalBytes int64   `json:"total_bytes"`
	SnapshotID string  `json:"snapshot_id"`
	DataAdded  int64   `json:"data_added_packed"`
	Item       string  `json:"item"`
	Error      struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Result is the outcome of RunJSON.
type Result struct {
	SnapshotID string
	Added      int64             // bytes added to the repository
	Failed     map[string]string // files that could not be read or written
}

// RunJSON runs `backup` or `restore`, reporting progress (0..1) now and then.
// Files that failed are in the result, also when it returns an error.
func (r *Repo) RunJSON(progress func(done float64, total int64), args ...string) (*Result, error) {
	cmd := r.Cmd(append(args, "--json")...)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	res := &Result{Failed: map[string]string{}}
	var other strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		last := time.Now()
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64<<10), 16<<20)
		for sc.Scan() {
			var m message
			if json.Unmarshal(sc.Bytes(), &m) != nil || m.Type == "" {
				other.WriteString(sc.Text() + "\n")
				continue
			}
			switch m.Type {
			case "status":
				if progress != nil && time.Since(last) > 10*time.Second {
					last = time.Now()
					progress(m.Percent, m.TotalBytes)
				}
			case "error":
				res.Failed[m.Item] = m.Error.Message
			case "exit_error":
				other.WriteString(sc.Text() + "\n")
			case "summary":
				res.SnapshotID, res.Added = m.SnapshotID, m.DataAdded
			}
		}
		io.Copy(io.Discard, pr)
	}()
	err := cmd.Run()
	pw.Close()
	<-done
	if err != nil {
		for item, msg := range res.Failed {
			other.WriteString(item + ": " + msg + "\n")
		}
		return res, &Error{Op: args[0], Output: other.String(), Code: cmd.ProcessState.ExitCode()}
	}
	return res, nil
}

// Exists tells whether a local repository has been created.
func (r *Repo) Exists() bool {
	_, err := os.Stat(filepath.Join(r.Path, "config"))
	return err == nil
}

// Created is Exists for a repository on another machine.
func (r *Repo) Created() (bool, error) {
	_, err := r.Run("cat", "config")
	var e *Error
	if errors.As(err, &e) && e.Code == exitNoRepo {
		return false, nil
	}
	return err == nil, err
}

// Snapshot is one backup of one app.
type Snapshot struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Tags     []string  `json:"tags"`
	Original string    `json:"original,omitempty"`
}

func (s *Snapshot) Tag(prefix string) string {
	for _, t := range s.Tags {
		if v, ok := strings.CutPrefix(t, prefix); ok {
			return v
		}
	}
	return ""
}

// AppID is the app a snapshot belongs to, also for one taken before a restore.
func (s *Snapshot) AppID() string {
	if id := s.Tag(TagID); id != "" {
		return id
	}
	return s.Tag(TagSafety)
}

func (s *Snapshot) Safety() bool { return s.Tag(TagSafety) != "" }

func (s *Snapshot) Bytes() int64 {
	n, _ := strconv.ParseInt(s.Tag(TagBytes), 10, 64)
	return n
}

// Info describes it for homebase. Where it is, the caller knows.
func (s *Snapshot) Info() proto.Snapshot {
	return proto.Snapshot{ID: s.ID, App: s.Tag(TagApp), AppID: s.AppID(), Kind: s.Tag(TagKind), Time: s.Time.UTC(), Bytes: s.Bytes()}
}

// Snapshots lists all snapshots, oldest first.
func (r *Repo) Snapshots() ([]Snapshot, error) {
	out, err := r.Run("snapshots", "--json")
	if err != nil {
		return nil, err
	}
	var list []Snapshot
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Time.Before(list[j].Time) })
	return list, nil
}

// Unlock removes the locks of programs that are gone: at once if they ran on
// this machine, otherwise after half an hour.
func (r *Repo) Unlock() { r.Run("unlock") }

// Retain drops the snapshots that are past their time, app by app, and frees
// their space. It leaves that for the next time when the repository is in use,
// like when the Mac is copying from it.
func (r *Repo) Retain() error {
	r.Unlock()
	err := r.retain()
	var e *Error
	if errors.As(err, &e) && e.Code == exitLocked {
		return nil
	}
	return err
}

// restic's exit codes
const (
	exitNoRepo   = 10
	exitLocked   = 11
	ExitWrongKey = 12
)

func (r *Repo) retain() error {
	before, err := r.Snapshots()
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, s := range before {
		tag, keep := TagID+s.Tag(TagID), []string{"--keep-daily", strconv.Itoa(KeepDaily), "--keep-weekly", strconv.Itoa(KeepWeekly), "--keep-monthly", strconv.Itoa(KeepMonthly)}
		if s.Safety() {
			tag, keep = TagSafety+s.Tag(TagSafety), []string{"--keep-last", "1", "--keep-within", keepSafety}
		}
		if s.AppID() == "" || seen[tag] {
			continue
		}
		seen[tag] = true
		if _, err := r.Run(append([]string{"forget", "--tag", tag, "--group-by", ""}, keep...)...); err != nil {
			return err
		}
	}
	after, err := r.Snapshots()
	if err != nil || len(after) == len(before) {
		return err
	}
	_, err = r.Run("prune", "--max-unused", "10%")
	return err
}
