package agent

import (
	"bytes"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

const (
	caddyfile    = "/etc/caddy/Caddyfile"
	caddyShipDir = "/etc/caddy/ship"
	caddyImport  = "import " + caddyShipDir + "/*.caddy"
)

func caddyConfPath(file string) string {
	return filepath.Join(caddyShipDir, file+".caddy")
}

// renderCaddySite is one site block. An app's own has its domain and aliases,
// so Caddy gets a certificate for each name (or uses a wildcard one that
// covers it) and every name reaches the same container. A shared domain's sends
// each app its paths; they reach it unchanged.
func renderCaddySite(s site) []byte {
	if !s.shared {
		return []byte(fmt.Sprintf("# managed by homebase: app %s (do not edit, rewritten on every deploy)\n%s {\n%s}\n",
			s.file, strings.Join(s.names, ", "), caddyRoute(s.routes[0])))
	}
	indent := func(s string) string {
		return "\t\t" + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n\t\t") + "\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# managed by homebase: domain %s, %s (do not edit, rewritten on every deploy)\n%s {\n", s.names[0], s.about(), strings.Join(s.names, ", "))
	b.WriteString("\troute {\n") // keeps the order below; Caddy would sort handles its own way
	for i, r := range s.routes {
		if r.paths == nil {
			continue
		}
		matcher := fmt.Sprintf("@%s_%d", r.app.Name, i+1)
		fmt.Fprintf(&b, "\t\t%s path %s\n\t\thandle %s {\n%s\t\t}\n", matcher, strings.Join(r.paths, " "), matcher, indent(caddyRoute(r)))
	}
	if r := s.rest(); r != nil {
		fmt.Fprintf(&b, "\t\t# everything else: %s\n\t\thandle {\n%s\t\t}\n", r.app.Name, indent(caddyRoute(*r)))
	} else {
		b.WriteString("\t\thandle {\n\t\t\trespond \"Not found\" 404\n\t\t}\n")
	}
	b.WriteString("\t}\n}\n")
	return []byte(b.String())
}

// streamCloseDelay keeps WebSockets and other streams open across a config
// reload. Every deploy reloads Caddy, which by default closes all upgraded
// connections of the old config, e.g. every app's WebSockets. Caddy still
// closes them once the delay is over, so it is long: connections end on their
// own (or when their app is redeployed, which stops the old container).
const streamCloseDelay = "24h"

// caddyRoute are the directives that lead to an app.
func caddyRoute(r siteRoute) string {
	if r.to != "" {
		return "\tredir https://" + r.to + "{uri} permanent\n"
	}
	auth, options := "", ""
	if caddyAtLeast(2, 7) { // stream_close_delay is new in Caddy 2.7
		options = "\t\tstream_close_delay " + streamCloseDelay + "\n"
	}
	if hash := r.app.PasswordHash; hash != "" {
		directive := "basic_auth"
		if !caddyAtLeast(2, 8) {
			directive = "basicauth" // its name before 2.8
		}
		auth = fmt.Sprintf("\t%s {\n\t\t%s %s\n\t}\n", directive, proto.PasswordUser, hash)
		options += "\t\theader_up -Authorization\n" // the app would take it for a login of its own
	}
	if options != "" {
		options = " {\n" + options + "\t}"
	}
	return fmt.Sprintf("%s\treverse_proxy 127.0.0.1:%d%s\n", auth, r.port, options)
}

var (
	caddyVersionOnce sync.Once
	caddyMajor       int
	caddyMinor       int
	caddyVersionRe   = regexp.MustCompile(`^v?(\d+)\.(\d+)`)
)

func caddyAtLeast(major, minor int) bool {
	caddyVersionOnce.Do(func() {
		out, _ := output("caddy", "version")
		if m := caddyVersionRe.FindStringSubmatch(strings.TrimSpace(out)); m != nil {
			caddyMajor, _ = strconv.Atoi(m[1])
			caddyMinor, _ = strconv.Atoi(m[2])
		}
	})
	return caddyMajor > major || caddyMajor == major && caddyMinor >= minor
}

// applyCaddySites brings the site files up to date with one reload: those of
// the changed app, and those of the other apps when the way homebase renders
// them changed (e.g. after an update).
func applyCaddySites(sites []site, changed *proto.App, gone []string) error {
	routed := func(a *proto.App) bool {
		if changed != nil && (a.Name == changed.Name || onSameDomain(a, changed)) {
			return true
		}
		// other apps only if they are routed now
		for _, f := range append([]string{a.Name}, sharedFiles(a)...) {
			if _, err := os.Stat(caddyConfPath(f)); err == nil {
				return true
			}
		}
		return false
	}
	return applyFiles(siteChanges(sites, gone, caddyConfPath, renderCaddySite, routed), reloadCaddy)
}

// sharedFiles are the names of the files a's domains have when shared.
func sharedFiles(a *proto.App) []string {
	files := siteNames(a)
	for i, d := range files {
		files[i] = sharedPrefix + d
	}
	return files
}

// syncSites brings every site up to date.
func syncSites(cfg *serverConfig) error {
	unlock, err := lockProxy()
	if err != nil {
		return err
	}
	defer unlock()
	apps, err := routedApps()
	if err != nil {
		return err
	}
	return applySites(cfg, apps, nil, nil)
}

// ensureCaddyfile makes the main Caddyfile import ship's per-app files. A stock
// Caddyfile (the package's welcome page on :80) is replaced; a custom one gets
// the import line appended.
func ensureCaddyfile() error {
	if err := os.MkdirAll(caddyShipDir, 0o755); err != nil {
		return err
	}
	b, err := os.ReadFile(caddyfile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if bytes.Contains(b, []byte(caddyImport)) {
		return nil
	}
	var next []byte
	if len(b) == 0 || bytes.Contains(b, []byte("/usr/share/caddy")) {
		next = []byte("# ship apps (one file per app in " + caddyShipDir + ")\n" + caddyImport + "\n")
	} else {
		next = append(bytes.TrimRight(b, "\n"), []byte("\n\n# ship apps\n"+caddyImport+"\n")...)
	}
	return applyCaddy(caddyfile, next)
}

// applyCaddy writes a config file and reloads Caddy. Caddy loads the new config
// atomically; if it is rejected the old config keeps running and the file is
// restored, so a bad route never affects other sites.
func applyCaddy(path string, content []byte) error {
	if prev, err := os.ReadFile(path); err == nil && bytes.Equal(prev, content) {
		return nil
	}
	return applyFiles(map[string][]byte{path: content}, reloadCaddy)
}

func reloadCaddy() error {
	out, err := combined("caddy", "reload", "--config", caddyfile, "--adapter", "caddyfile")
	if err != nil {
		return &proto.Error{Code: proto.CodeProxy, Message: "caddy rejected the config; previous config restored", Logs: tail(out, 20)}
	}
	return nil
}

// caddyTLS sets a.URL and a.TLS, waiting up to a minute for certificates
// that are new. Names without one yet become warnings.
func caddyTLS(cfg *serverConfig, a *proto.App) []string {
	a.URL = "https://" + a.Domain
	var warnings []string
	deadline := time.Now().Add(60 * time.Second)
	for i, d := range siteNames(a) {
		ok := haveValidTLS(d, 2*time.Second)
		if !ok {
			progress("Waiting for the TLS certificate of %s", d)
			ok = waitTLS(d, time.Until(deadline))
		}
		if i == 0 {
			a.TLS = ok
		}
		if !ok {
			w := "TLS certificate for " + d + " is not ready yet; Caddy keeps retrying in the background"
			if ok, why := dnsPointsHere(d, cfg.PublicIP); !ok {
				w += fmt.Sprintf(" (%s; add an A record %s → %s)", why, d, cfg.PublicIP)
			}
			warnings = append(warnings, w)
		}
	}
	return warnings
}

func waitTLS(domain string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if haveValidTLS(domain, 3*time.Second) {
			return true
		}
		time.Sleep(2 * time.Second)
	}
	return false
}

// haveValidTLS checks that the local Caddy serves a publicly trusted certificate for domain.
func haveValidTLS(domain string, timeout time.Duration) bool {
	d := &net.Dialer{Timeout: timeout}
	conn, err := tls.DialWithDialer(d, "tcp", "127.0.0.1:443", &tls.Config{ServerName: domain})
	if err != nil {
		return false
	}
	conn.Close()
	return true
}

// removeNginxShipConfs deletes nginx configs written by ship (after switching to Caddy).
func removeNginxShipConfs(dir string) {
	matches, _ := filepath.Glob(filepath.Join(dir, "ship-*.conf"))
	for _, m := range matches {
		if b, err := os.ReadFile(m); err == nil && strings.HasPrefix(string(b), "# managed by ship") {
			os.Remove(m)
		}
	}
}
