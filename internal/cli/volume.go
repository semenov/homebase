package cli

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/transfer"
)

func volumeCmd() *cobra.Command {
	c := &cobra.Command{
		Use:     "volume",
		Aliases: []string{"volumes"},
		Short:   "Files in the deployed app's volumes: push, ls, pull",
		Long: `Copies files between this machine and the app's persistent volumes on the server, over
SSH. Paths on the server are the ones the app sees (volumes = ["/data"] under [deploy]).

  homebase volume ls [/data/...]              what is there
  homebase volume push FILE|FOLDER /data/...  upload
  homebase volume pull /data/... [LOCAL]      download

push works before the first deploy, so an app can start with its data in place.

Big files are fine: both directions show progress, reconnect when the connection drops, and
continue where they stopped when you run the same command again. Files are checked with a
checksum and appear in the volume only when they are complete.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return volumeLs("") },
	}
	ls := &cobra.Command{Use: "ls [/data/...]", Aliases: []string{"list"}, Short: "List the volumes, or the files at a path", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error { return volumeLs(firstArg(args)) }}

	var restart bool
	push := &cobra.Command{Use: "push FILE|FOLDER /data/...", Short: "Upload a file or the contents of a folder", Args: cobra.ExactArgs(2),
		Long: `Uploads a file or a folder into a volume of the deployed app.

  homebase volume push films.db /data/films.db   as that file
  homebase volume push films.db /data/           into that folder
  homebase volume push ./data /data              the folder's contents, into /data

Works before the first deploy; the volume must be listed in homebase.toml:

  [deploy]
  volumes = ["/data"]

Files that are already there (same size and time) are skipped, others are replaced; nothing
is deleted. After an interruption run the same command again: it continues.

A SQLite database the app has open can't be replaced under it. With --restart the app is
stopped once everything is uploaded, the files are swapped and it starts again.`,
		RunE: func(cmd *cobra.Command, args []string) error { return volumePush(args[0], args[1], restart) }}
	push.Flags().BoolVar(&restart, "restart", false, "stop the app for a moment while the files are replaced")

	var force bool
	pull := &cobra.Command{Use: "pull /data/... [LOCAL]", Short: "Download a file or a folder", Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return volumePull(args[0], firstArg(args[1:]), force)
		}}
	pull.Flags().BoolVarP(&force, "force", "f", false, "replace local files")
	c.AddCommand(ls, push, pull)
	return c
}

type volumeListing struct {
	App     string             `json:"app"`
	Path    string             `json:"path"`
	Volumes []string           `json:"volumes"`
	Files   []proto.VolumeFile `json:"files"`
}

func volumeLs(p string) error {
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	var l volumeListing
	if err := r.Agent(nil, &l, "volume", "list", "--app", app, "--path", p); err != nil {
		return err
	}
	emit(l, func(u *UI) {
		u.Head(strings.ToUpper("volume") + "  " + u.p.dim(strings.TrimSpace(app+" "+p)+" on "+r.Target))
		if len(l.Files) == 0 {
			if p == "" {
				u.Line("    " + u.p.dim(`no volumes: add volumes = ["/data"] under [deploy] in homebase.toml`))
			} else {
				u.Line("    " + u.p.dim("empty"))
			}
			return
		}
		for _, f := range l.Files {
			size, name := humanBytes(f.Size), f.Path
			if f.Dir {
				name += "/"
				if p != "" {
					size = ""
				}
			}
			when := ""
			if !f.Mtime.IsZero() {
				when = f.Mtime.Local().Format("2006-01-02 15:04")
			}
			u.Line(fmt.Sprintf("    %10s  %-16s  %s", size, u.p.dim(when), u.p.blue(name)))
		}
	})
	return nil
}

// ---- push -----------------------------------------------------------------

// scanLocal lists what a push uploads: the file itself, or everything in a
// folder.
func scanLocal(local string) (files []proto.PushFile, dir bool, warnings []string, err error) {
	fi, err := os.Stat(local)
	if err != nil {
		return nil, false, nil, errf(CodeUsage, "", "%v", err)
	}
	entry := func(rel string, fi fs.FileInfo) proto.PushFile {
		return proto.PushFile{Rel: rel, Size: fi.Size(), Mtime: fi.ModTime().UTC(), Mode: uint32(fi.Mode().Perm())}
	}
	if !fi.IsDir() {
		if !fi.Mode().IsRegular() {
			return nil, false, nil, errf(CodeUsage, "", "%s is not a regular file", local)
		}
		// recent changes of a SQLite database are in its write-ahead log
		if wal, err := os.Stat(local + "-wal"); err == nil && wal.Size() > 0 {
			return nil, false, nil, errf(CodeUsage, fmt.Sprintf("stop the program that uses it, or run: sqlite3 %s 'PRAGMA wal_checkpoint(TRUNCATE)'", shellQuote(local)),
				"%s has changes that are not in the file yet (they are in %s-wal)", local, filepath.Base(local))
		}
		return []proto.PushFile{entry("", fi)}, false, nil, nil
	}
	skipped := 0
	err = filepath.WalkDir(local, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || d.Name() == ".DS_Store" || strings.HasSuffix(d.Name(), "-shm") {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			skipped++
			return nil
		}
		rel, err := filepath.Rel(local, p)
		if err != nil {
			return err
		}
		files = append(files, entry(filepath.ToSlash(rel), fi))
		if strings.HasSuffix(p, "-wal") && fi.Size() > 0 {
			warnings = append(warnings, fmt.Sprintf("%s: a program may be writing to this database; if it is, stop it and push again", strings.TrimSuffix(rel, "-wal")))
		}
		return nil
	})
	if err != nil {
		return nil, false, nil, errf(CodeUsage, "", "%v", err)
	}
	if skipped > 0 {
		warnings = append(warnings, fmt.Sprintf("%d links or special files were left out", skipped))
	}
	if len(files) == 0 {
		return nil, false, nil, errf(CodeUsage, "", "%s has no files", local)
	}
	return files, true, warnings, nil
}

func volumePush(local, dest string, restart bool) error {
	files, dir, warnings, err := scanLocal(local)
	if err != nil {
		return err
	}
	cfg, proj, projDir, err := currentProject()
	if err != nil {
		return err
	}
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	target := []string{"--app", app, "--path", dest}
	begin := append([]string{"volume", "begin"}, target...)
	if dir {
		begin = append(begin, "--dir")
	}
	// before the first deploy the server doesn't know the app's volumes
	if proj != nil && proj.Deploy != nil && projectApp(cfg, projDir, proj) == app {
		for _, v := range proj.Deploy.Volumes {
			begin = append(begin, "--volume", v)
		}
	}
	abs, err := filepath.Abs(local)
	if err != nil {
		return err
	}
	list, _ := json.Marshal(proto.PushPlan{Dest: filepath.Base(abs), Files: files})
	var total int64
	for _, f := range files {
		total += f.Size
	}
	step("Uploading %s (%s) to %s", plural(len(files), "file"), humanBytes(total), app)

	pr := newProgress("Uploading", total)
	defer pr.Stop()
	var plan proto.PushPlan
	err = withRetries(pr, func() error {
		plan = proto.PushPlan{}
		if err := r.Agent(bytes.NewReader(list), &plan, begin...); err != nil {
			return err
		}
		var have int64
		send := false
		for _, f := range plan.Files {
			if f.State == "" {
				have += f.Offset
				send = true
			} else {
				have += f.Size
			}
		}
		pr.Set(have)
		if !send {
			return nil
		}
		return sendFiles(r, local, &plan, target, pr)
	})
	pr.Stop()
	if err != nil {
		return err
	}

	b, _ := json.Marshal(proto.PushPlan{Files: plan.Files})
	commit := []string{"volume", "commit", "--app", app, "--path", plan.Dest}
	if restart {
		commit = append(commit, "--restart")
	}
	var res struct {
		App       string   `json:"app"`
		Dest      string   `json:"dest"`
		Written   int      `json:"written"`
		Replaced  int      `json:"replaced"`
		Unchanged int      `json:"unchanged"`
		Restarted bool     `json:"restarted"`
		Running   bool     `json:"running"`
		Bytes     int64    `json:"bytes"`
		Warnings  []string `json:"warnings,omitempty"`
	}
	if err := r.Agent(bytes.NewReader(b), &res, commit...); err != nil {
		return err
	}
	res.Bytes, res.Warnings = total, warnings
	emit(res, func(u *UI) {
		if res.Written == 0 {
			u.OK("%s is up to date", res.Dest)
		} else {
			u.OK("%s is in place", res.Dest)
		}
		what := plural(res.Written, "file") + " written"
		if res.Replaced > 0 {
			what += fmt.Sprintf(" (%d replaced)", res.Replaced)
		}
		if res.Unchanged > 0 {
			what += fmt.Sprintf(", %d already there", res.Unchanged)
		}
		u.KV("Files", what+u.p.dim(" · "+humanBytes(total)+", checksums match"))
		u.KV("App", app+u.p.dim(" on "+r.Target))
		warnLines(u, res.Warnings)
		if res.Replaced > 0 && res.Running && !res.Restarted {
			u.Hint("If the app keeps these files open, restart it:", "homebase restart --prod")
		}
	})
	return nil
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// sendFiles streams the files of the plan that the server doesn't have.
func sendFiles(r *Remote, local string, plan *proto.PushPlan, target []string, p *progressBar) error {
	pr, pw := io.Pipe()
	sendErr := make(chan error, 1)
	go func() {
		w := transfer.NewWriter(pw)
		err := func() error {
			for _, f := range plan.Files {
				if f.State != "" {
					continue
				}
				if err := sendOne(w, filepath.Join(local, filepath.FromSlash(f.Rel)), f, p); err != nil {
					w.Fail("cancelled")
					return err
				}
			}
			return w.Close()
		}()
		pw.Close()
		sendErr <- err
	}()
	err := r.Agent(pr, nil, append([]string{"volume", "recv"}, target...)...)
	pr.CloseWithError(errors.New("connection closed"))
	if serr := <-sendErr; serr != nil {
		var e *Error
		if errors.As(serr, &e) { // a problem with the local file, not the connection
			return e
		}
	}
	return err
}

func sendOne(w *transfer.Writer, name string, f proto.PushFile, p *progressBar) error {
	changed := errf(CodeUsage, "stop what writes to it and run the command again", "%s changed while it was being uploaded", name)
	file, err := os.Open(name)
	if err != nil {
		return errf(CodeUsage, "", "%v", err)
	}
	defer file.Close()
	same := func() bool {
		fi, err := file.Stat()
		return err == nil && fi.Size() == f.Size && fi.ModTime().Equal(f.Mtime)
	}
	if !same() {
		return changed
	}
	if err := w.Send(transfer.Header{ID: f.ID, Offset: f.Offset, Size: f.Size}, &checkedFile{file, same}, p.Add); err != nil {
		if errors.Is(err, transfer.ErrChanged) {
			return changed
		}
		var pe *fs.PathError
		if errors.As(err, &pe) {
			return errf(CodeUsage, "", "%v", err)
		}
		return err
	}
	return nil
}

// checkedFile fails the read of the end of a file that changed since the
// transfer began, so the end frame is never sent for a mix of two versions.
type checkedFile struct {
	*os.File
	same func() bool
}

func (c *checkedFile) ReadAt(b []byte, off int64) (int, error) {
	n, err := c.File.ReadAt(b, off)
	if !c.same() {
		return 0, io.EOF // Send reports ErrChanged
	}
	return n, err
}

// ---- pull -----------------------------------------------------------------

func volumePull(remote, local string, force bool) error {
	r, app, err := prodTarget()
	if err != nil {
		return err
	}
	var l volumeListing
	if err := r.Agent(nil, &l, "volume", "list", "--app", app, "--path", remote, "--recursive"); err != nil {
		return err
	}
	remote = path.Clean(remote)
	single := len(l.Files) == 1 && l.Files[0].Path == remote && !l.Files[0].Dir
	if local == "" {
		local = path.Base(remote)
	} else if fi, err := os.Stat(local); err == nil && fi.IsDir() && single {
		local = filepath.Join(local, path.Base(remote))
	}

	var items []pullItem
	var total int64
	unchanged := 0
	for _, f := range l.Files {
		to := local
		if !single {
			rel := strings.TrimPrefix(f.Path, remote+"/")
			if !filepath.IsLocal(filepath.FromSlash(rel)) {
				return errf(CodeInternal, "", "unexpected file name from the server: %q", f.Path)
			}
			to = filepath.Join(local, filepath.FromSlash(rel))
		}
		if f.Dir {
			if err := os.MkdirAll(to, 0o755); err != nil {
				return errf(CodeUsage, "", "%v", err)
			}
			continue
		}
		total += f.Size
		if fi, err := os.Stat(to); err == nil {
			if fi.Size() == f.Size && fi.ModTime().Equal(f.Mtime) {
				unchanged++
				continue
			}
			if !force {
				return errf(CodeUsage, "pass --force to replace it, or another local path", "%s already exists and is different", to)
			}
		}
		h := fnv.New64a()
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d", r.Target, f.Path, f.Size, f.Mtime.UnixNano())
		id := hex.EncodeToString(h.Sum(nil))
		items = append(items, pullItem{f, to, to + "." + id + ".homebase-part", id})
	}
	if len(l.Files) == 0 {
		return errf(CodeUsage, "", "%s is empty", remote)
	}
	var missing int64
	for _, it := range items {
		missing += it.Size
	}
	step("Downloading %s (%s) from %s", plural(len(items), "file"), humanBytes(missing), app)
	pr := newProgress("Downloading", total)
	defer pr.Stop()
	err = withRetries(pr, func() error {
		return pullOnce(r, app, remote, items, total-missing, pr)
	})
	pr.Stop()
	if err != nil {
		return err
	}
	var warnings []string
	for _, it := range items {
		if strings.HasSuffix(it.Path, "-wal") && it.Size > 0 {
			warnings = append(warnings, "The app has the SQLite database "+strings.TrimSuffix(it.Path, "-wal")+" open. Copies of a database in use can be inconsistent: check it with PRAGMA integrity_check.")
		}
	}
	emit(map[string]any{"app": app, "path": remote, "local": local, "files": len(items), "unchanged": unchanged, "bytes": total, "warnings": warnings}, func(u *UI) {
		u.OK("Downloaded %s", remote)
		u.KV("To", short(local))
		u.KV("Files", fmt.Sprintf("%d", len(items)+unchanged)+u.p.dim(" · "+humanBytes(total)+", checksums match"))
		warnLines(u, warnings)
	})
	return nil
}

// pullItem is a file to download. It arrives in part, which stays when the
// connection drops, so that the next attempt goes on from there.
type pullItem struct {
	proto.VolumeFile
	local, part, id string
}

// pullOnce downloads what is still missing of items. have is the size of the
// files that were there before.
func pullOnce(r *Remote, app, remote string, items []pullItem, have int64, pr *progressBar) error {
	byID := map[string]pullItem{}
	var want []proto.PullFile
	for _, it := range items {
		if fi, err := os.Stat(it.local); err == nil && fi.Size() == it.Size && fi.ModTime().Equal(it.Mtime) {
			have += it.Size
			continue
		}
		var off int64
		if fi, err := os.Stat(it.part); err == nil && fi.Size() <= it.Size {
			off = fi.Size()
		}
		have += off
		byID[it.id] = it
		want = append(want, proto.PullFile{Path: it.Path, ID: it.id, Offset: off, Size: it.Size})
	}
	pr.Set(have)
	if len(want) == 0 {
		return nil
	}
	b, _ := json.Marshal(want)
	cmd := r.command(r.shipd("volume", "send", "--app", app, "--path", remote))
	cmd.Stdin = bytes.NewReader(b)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	recvErr := receiveFiles(out, byID, pr)
	if recvErr != nil {
		cmd.Process.Kill()
	}
	werr := cmd.Wait()
	if recvErr == nil {
		return nil
	}
	if errors.Is(recvErr, io.ErrUnexpectedEOF) { // the stream broke
		if e := sshError(werr, stderr.String()); e != nil && e != werr {
			return e
		}
		return &Error{Code: proto.CodeSSH, Message: "the connection was lost", Logs: strings.TrimSpace(stderr.String())}
	}
	return recvErr
}

// receiveFiles stores the files shipd sends, by their IDs.
func receiveFiles(from io.Reader, byID map[string]pullItem, pr *progressBar) error {
	in := transfer.NewReader(from)
	fail := func(b []byte) error {
		var e Error
		if json.Unmarshal(b, &e) != nil || e.Message == "" {
			return errf(CodeInternal, "", "the server cancelled the download")
		}
		return &e
	}
	for {
		h, err := in.Next(fail)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		it, ok := byID[h.ID]
		if !ok {
			return errf(CodeInternal, "", "the server sent a file nobody asked for")
		}
		if err := os.MkdirAll(filepath.Dir(it.local), 0o755); err != nil {
			return errf(CodeUsage, "", "%v", err)
		}
		f, err := os.OpenFile(it.part, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return errf(CodeUsage, "", "%v", err)
		}
		err = in.Receive(h, f, pr.Add, fail)
		f.Close()
		if errors.Is(err, transfer.ErrChecksum) {
			os.Remove(it.part)
			return errf(proto.CodeUpload, "run the command again", "%s was damaged on the way (its checksum differs)", it.Path)
		}
		if err != nil {
			return err
		}
		if err := errors.Join(os.Chtimes(it.part, it.Mtime, it.Mtime), os.Rename(it.part, it.local)); err != nil {
			return errf(CodeUsage, "", "%v", err)
		}
	}
}

// ---- progress and retries -------------------------------------------------

const giveUpAfter = 10 * time.Minute

// withRetries runs a transfer again when the connection drops, as long as it
// gets further within giveUpAfter.
func withRetries(p *progressBar, transfer func() error) error {
	lastDone, lastMoved := int64(-1), time.Now()
	for wait := time.Second; ; wait = min(wait*2, 30*time.Second) {
		err := transfer()
		var e *Error
		if err == nil || !errors.As(err, &e) || e.Code != proto.CodeSSH && e.Code != proto.CodeLocked {
			return err
		}
		if d := p.done.Load(); d > lastDone {
			lastDone, lastMoved, wait = d, time.Now(), time.Second
		}
		if time.Since(lastMoved) > giveUpAfter || lastDone <= 0 && e.Code == proto.CodeSSH && time.Since(lastMoved) > time.Minute {
			e.Hint = "run the same command again: it continues where it stopped"
			return e
		}
		p.Note("%s; trying again", e.Message)
		time.Sleep(wait)
	}
}

// progressBar shows how far a transfer is: a live line on a terminal,
// otherwise (agents, logs) a line now and then.
type progressBar struct {
	verb  string
	total int64
	done  atomic.Int64
	base  atomic.Int64 // what was there when the current attempt started
	start atomic.Int64
	quit  chan struct{}
	over  chan struct{}
}

func newProgress(verb string, total int64) *progressBar {
	p := &progressBar{verb: verb, total: total, quit: make(chan struct{}), over: make(chan struct{})}
	p.start.Store(time.Now().UnixNano())
	every := 10 * time.Second
	if errPalette.on {
		every = 200 * time.Millisecond
	}
	go func() {
		defer close(p.over)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-p.quit:
				if errPalette.on {
					fmt.Fprint(os.Stderr, "\r\033[K")
				}
				return
			case <-t.C:
				if errPalette.on {
					fmt.Fprintf(os.Stderr, "\r\033[K  %s %s", errPalette.blue("→"), p.line())
				} else {
					detail("%s", p.line())
				}
			}
		}
	}()
	return p
}

// Set is called when a transfer starts or continues with n bytes in place.
func (p *progressBar) Set(n int64) {
	p.done.Store(n)
	p.base.Store(n)
	p.start.Store(time.Now().UnixNano())
}

func (p *progressBar) Add(n int64) { p.done.Add(n) }

func (p *progressBar) line() string {
	done := p.done.Load()
	s := p.verb + " " + humanBytes(done) + " of " + humanBytes(p.total)
	if p.total > 0 {
		s = fmt.Sprintf("%s %3d%%  %s of %s", p.verb, done*100/p.total, humanBytes(done), humanBytes(p.total))
	}
	secs := time.Since(time.Unix(0, p.start.Load())).Seconds()
	if moved := done - p.base.Load(); moved > 0 && secs > 1 {
		rate := float64(moved) / secs
		left := time.Duration(float64(p.total-done)/rate) * time.Second
		s += fmt.Sprintf("  %s/s  %s left", humanBytes(int64(rate)), left)
	} else if done > 0 && done < p.total {
		s += "  checking what is already there"
	}
	return s
}

// Note prints a line above the progress.
func (p *progressBar) Note(format string, a ...any) {
	if errPalette.on {
		fmt.Fprint(os.Stderr, "\r\033[K")
	}
	detail("%s", fmt.Sprintf(format, a...)+fmt.Sprintf(" (%s of %s done)", humanBytes(p.done.Load()), humanBytes(p.total)))
}

func (p *progressBar) Stop() {
	select {
	case <-p.quit:
	default:
		close(p.quit)
	}
	<-p.over
}
