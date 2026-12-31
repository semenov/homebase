package cli

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/semenov/homebase/internal/agentbin"
	"github.com/semenov/homebase/internal/proto"
)

const agentPath = "/usr/local/bin/shipd"

// Remote talks to one server over the system ssh client, so ~/.ssh/config,
// keys and ssh-agent all work as usual. Connections are multiplexed.
type Remote struct {
	Target string
	Arch   string
	sudo   string
}

func sshArgs(target string, extra ...string) []string {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=15",
		"-o", "ServerAliveInterval=15",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=/tmp/homebase-ssh-%C",
		"-o", "ControlPersist=60",
		target,
	}
	return append(args, extra...)
}

// shipd is the shell command that runs shipd on the server.
func (r *Remote) shipd(args ...string) string { return r.sudo + agentPath + " " + shellJoin(args) }

func (r *Remote) command(remoteCmd string) *exec.Cmd {
	return exec.Command("ssh", sshArgs(r.Target, remoteCmd)...)
}

func sshError(err error, stderr string) error {
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 255 {
		return &proto.Error{Code: proto.CodeSSH, Message: "ssh connection failed", Hint: "check that `ssh <server>` works without a password prompt", Logs: strings.TrimSpace(stderr)}
	}
	return err
}

// Connect checks the connection and installs or updates shipd, homebase's
// helper on the server, if needed.
func Connect(target string) (*Remote, error) {
	r := &Remote{Target: target}
	var stderr bytes.Buffer
	cmd := r.command("uname -m; id -u; sha256sum " + agentPath + " 2>/dev/null || true")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, sshError(err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) < 2 {
		return nil, proto.Errf(proto.CodeSSH, "", "unexpected response from server: %q", out)
	}
	switch strings.TrimSpace(lines[0]) {
	case "x86_64", "amd64":
		r.Arch = "amd64"
	case "aarch64", "arm64":
		r.Arch = "arm64"
	default:
		return nil, proto.Errf(proto.CodeServerNotReady, "", "unsupported server architecture %q", lines[0])
	}
	if strings.TrimSpace(lines[1]) != "0" {
		r.sudo = "sudo -n "
	}
	bin, err := agentbin.Get(r.Arch)
	if err != nil {
		return nil, &proto.Error{Code: proto.CodeInternal, Message: err.Error()}
	}
	sum := sha256.Sum256(bin)
	if len(lines) >= 3 && strings.HasPrefix(lines[2], hex.EncodeToString(sum[:])) {
		return r, nil
	}
	step("Installing homebase's helper (shipd) on %s", target)
	// a name of its own: another homebase may be doing the same right now
	up := r.command(r.sudo + "sh -c 'f=" + agentPath + ".new.$$; cat > $f && chmod 755 $f && mv $f " + agentPath + " || { rm -f $f; exit 1; }'")
	up.Stdin = bytes.NewReader(bin)
	stderr.Reset()
	up.Stderr = &stderr
	if err := up.Run(); err != nil {
		if e := sshError(err, stderr.String()); e != err {
			return nil, e
		}
		return nil, &proto.Error{Code: proto.CodeServerNotReady, Message: "cannot install homebase's helper (shipd) on the server", Hint: "connect as root or a user with passwordless sudo", Logs: stderr.String()}
	}
	return r, nil
}

// connectAsIs connects without installing or updating shipd.
func connectAsIs(target string) (*Remote, error) {
	r := &Remote{Target: target}
	var stderr bytes.Buffer
	cmd := r.command("id -u")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, sshError(err, stderr.String())
	}
	if strings.TrimSpace(string(out)) != "0" {
		r.sudo = "sudo -n "
	}
	return r, nil
}

// Agent runs a shipd command. Progress lines are forwarded to stderr; the
// JSON result is decoded into out (if non-nil).
func (r *Remote) Agent(stdin io.Reader, out any, args ...string) error {
	cmd := r.command(r.shipd(args...))
	cmd.Stdin = stdin
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	pr, pw := io.Pipe()
	cmd.Stderr = pw
	done := make(chan string)
	go func() {
		var captured strings.Builder
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			captured.WriteString(line + "\n")
			if !strings.HasPrefix(line, "  ") {
				step("%s", line)
			} else {
				detail("%s", strings.TrimSpace(line))
			}
		}
		io.Copy(io.Discard, pr)
		done <- captured.String()
	}()
	runErr := cmd.Run()
	pw.Close()
	stderr := <-done

	var resp proto.Response
	if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
		if runErr != nil {
			return sshError(runErr, stderr)
		}
		return proto.Errf(proto.CodeInternal, "", "invalid response from the server's helper (shipd): %q", stdout.String())
	}
	if !resp.OK {
		return resp.Error
	}
	if out != nil && resp.Data != nil {
		return json.Unmarshal(resp.Data, out)
	}
	return nil
}

// Stream runs a shipd command with stdout/stderr attached to the terminal (used for logs).
func (r *Remote) Stream(args ...string) error {
	cmd := r.command(r.shipd(args...))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

// Interactive runs a shipd command with a terminal allocated (for psql).
func (r *Remote) Interactive(args ...string) error {
	cmd := exec.Command("ssh", sshArgs(r.Target, "-t", r.shipd(args...))...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// Download copies a remote file to a local path.
func (r *Remote) Download(remotePath, localPath string) error {
	f, err := os.OpenFile(localPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cmd := r.command(r.sudo + "cat " + shellQuote(remotePath))
	cmd.Stdout = f
	err = cmd.Run()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(localPath)
	}
	return err
}

// LoadImage pipes `docker save` output into `docker load` on the server.
func (r *Remote) LoadImage(image string) error {
	save := exec.Command("docker", "save", image)
	pack := exec.Command("gzip", "-1")
	load := r.command("gzip -dc | " + r.sudo + "docker load -q")
	var saveErr, loadErr bytes.Buffer
	save.Stderr, load.Stderr = &saveErr, &loadErr
	errs, err := runPipe(save, pack, load)
	if err != nil {
		return err
	}
	// The end of the pipe comes first: when it fails, the others fail too, only
	// because nobody reads from them any more. But if the start failed, the
	// server got half an image.
	serr, gerr, lerr := errs[0], errs[1], errs[2]
	switch {
	case serr != nil && !brokenPipe(serr, saveErr.String()):
		return &proto.Error{Code: proto.CodeUpload, Message: "docker save failed", Logs: saveErr.String()}
	case lerr != nil:
		if e := sshError(lerr, loadErr.String()); e != lerr {
			return e
		}
		return &proto.Error{Code: proto.CodeUpload, Message: "docker load on the server failed", Logs: loadErr.String()}
	case gerr != nil:
		return &proto.Error{Code: proto.CodeUpload, Message: "gzip failed: " + gerr.Error()}
	case serr != nil:
		return &proto.Error{Code: proto.CodeUpload, Message: "docker save failed", Logs: saveErr.String()}
	}
	return nil
}

// brokenPipe tells whether a command ended only because what it writes to did.
func brokenPipe(err error, stderr string) bool {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() && ws.Signal() == syscall.SIGPIPE {
			return true
		}
	}
	return strings.Contains(stderr, "broken pipe")
}

// runPipe runs commands with each one's output going into the next, and returns
// how each ended. They are connected directly: this process keeps no end of a
// pipe open, so when one dies, its neighbours notice instead of waiting forever.
func runPipe(cmds ...*exec.Cmd) ([]error, error) {
	var ends []*os.File
	closeEnds := func() {
		for _, f := range ends {
			f.Close()
		}
		ends = nil
	}
	defer closeEnds()
	for i := range len(cmds) - 1 {
		pr, pw, err := os.Pipe()
		if err != nil {
			return nil, err
		}
		ends = append(ends, pr, pw)
		cmds[i].Stdout, cmds[i+1].Stdin = pw, pr
	}
	for i, c := range cmds {
		if err := c.Start(); err != nil {
			closeEnds()
			for _, started := range cmds[:i] {
				started.Process.Kill()
				started.Wait()
			}
			return nil, err
		}
	}
	closeEnds()
	errs := make([]error, len(cmds))
	for i, c := range cmds {
		errs[i] = c.Wait()
	}
	return errs, nil
}

// PublicIP resolves the server address as seen by DNS (used for sslip.io domains
// and DNS checks). Returns "" if it can't be determined.
func PublicIP(target string) string {
	host := target
	if out, err := exec.Command("ssh", "-G", target).Output(); err == nil {
		for _, line := range strings.Split(string(out), "\n") {
			if h, ok := strings.CutPrefix(line, "hostname "); ok {
				host = strings.TrimSpace(h)
				break
			}
		}
	} else if i := strings.LastIndex(host, "@"); i >= 0 {
		host = host[i+1:]
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return ""
	}
	for _, ip := range ips {
		if ip4 := ip.To4(); ip4 != nil {
			return ip4.String()
		}
	}
	return ""
}

func shellJoin(args []string) string {
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_./:=@,+", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// StreamLogs is Stream for commands that write plain output and, when they
// fail, the JSON error: that one is returned instead of printed.
func (r *Remote) StreamLogs(args ...string) error {
	cmd := r.command(r.shipd(args...))
	out := &logWriter{w: os.Stdout}
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &stderr
	err := cmd.Run()
	if err == nil {
		return nil
	}
	var resp proto.Response
	if json.Unmarshal(out.held, &resp) == nil && resp.Error != nil {
		return resp.Error
	}
	os.Stdout.Write(out.held)
	if e := sshError(err, stderr.String()); e != err {
		return e
	}
	return proto.Errf(proto.CodeInternal, "", "could not read the logs: %v", err)
}

// logWriter passes output through, but holds back what looks like shipd's
// JSON error.
type logWriter struct {
	w       io.Writer
	held    []byte
	started bool
}

func (l *logWriter) Write(b []byte) (int, error) {
	if !l.started && len(l.held) == 0 && !bytes.HasPrefix(b, []byte(`{"ok":false`)) {
		l.started = true
	}
	if l.started {
		return l.w.Write(b)
	}
	l.held = append(l.held, b...)
	return len(b), nil
}
