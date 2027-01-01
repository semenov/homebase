package agent

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

func siteConfPath(cfg *serverConfig, file string) string {
	return filepath.Join(cfg.NginxDir, "ship-"+file+".conf")
}

func certPaths(domain string) (fullchain, key string) {
	dir := filepath.Join("/etc/letsencrypt/live", domain)
	return filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
}

func haveCert(domain string) bool {
	full, key := certPaths(domain)
	_, err1 := os.Stat(full)
	_, err2 := os.Stat(key)
	return err1 == nil && err2 == nil
}

var siteTmpl = template.Must(template.New("site").Parse(`# managed by ship: {{.What}} (do not edit, rewritten on every deploy)
{{define "proxy"}}
    client_max_body_size 100m;
{{- range .Locations}}

    location {{.Match}} {
{{- if .Redirect}}
        return 301 {{.Redirect}}$request_uri;
{{- else if not .Port}}
        return 404;
{{- else}}
{{- if .Password}}
        auth_basic "{{.App}}";
        auth_basic_user_file {{.Password}};
        proxy_set_header Authorization "";
{{- end}}
        proxy_pass http://127.0.0.1:{{.Port}};
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $ship_connection_upgrade;
        proxy_read_timeout 300s;
        proxy_send_timeout 300s;
{{- end}}
    }
{{- end}}
{{- end}}
server {
{{- range .HTTPListen}}
    listen {{.}};
{{- end}}
    server_name {{.Names}};

    location {{if .Shared}}^~ {{end}}/.well-known/acme-challenge/ {
        root {{.Webroot}};
    }
{{- if .TLS}}

    location / {
        return 301 https://$host$request_uri;
    }
{{- else}}
{{template "proxy" .}}
{{- end}}
}
{{- if .TLS}}

server {
{{- range .SSLListen}}
    listen {{.}};
{{- end}}
    server_name {{.Names}};

    ssl_certificate {{.Fullchain}};
    ssl_certificate_key {{.Key}};
{{- range .SSLOptions}}
    {{.}}
{{- end}}
{{template "proxy" .}}
}
{{- end}}
`))

type nginxLocation struct {
	Match string
	Port  int // 0: not found
	// Redirect is the address it leads to instead, without the path.
	Redirect string
	App      string
	// Password is the file with the password that visitors need, "" for none.
	Password string
}

// nginxPasswords has a file for each app whose site is closed with a password.
// It is outside the folders whose files nginx includes.
var nginxPasswords = "/etc/nginx/homebase-passwords"

func passwordFile(app string) string { return filepath.Join(nginxPasswords, app) }

func (l *nginxLocation) to(r siteRoute) {
	if r.to != "" {
		l.Redirect = "http://" + r.to
		if certCovers(r.to, []string{r.to}) {
			l.Redirect = "https://" + r.to
		}
		return
	}
	l.Port, l.App = r.port, r.app.Name
	if r.app.PasswordHash != "" {
		l.Password = passwordFile(r.app.Name)
	}
}

// nginxLocations are the locations of a site. nginx tries exact ones first and
// then regular expressions in order, like site.routes; a plain "location /v1/"
// would answer /v1 with a redirect.
func nginxLocations(s site) []nginxLocation {
	var out []nginxLocation
	for _, r := range s.routes {
		for _, p := range r.paths {
			match := "= " + p
			if isPrefix(p) {
				match = "~ ^" + regexp.QuoteMeta(strings.TrimSuffix(p, "*"))
			}
			l := nginxLocation{Match: match}
			l.to(r)
			out = append(out, l)
		}
	}
	last := nginxLocation{Match: "/"}
	if r := s.rest(); r != nil {
		last.to(*r)
	}
	return append(out, last)
}

// renderSite is a site's server blocks. cert is the name of its certificate,
// "" for plain http.
func renderSite(cfg *serverConfig, s site, cert string) []byte {
	full, key := certPaths(cert)
	what := "app " + s.file
	if s.shared {
		what = "domain " + s.names[0] + ", " + s.about()
	}
	var b bytes.Buffer
	siteTmpl.Execute(&b, map[string]any{
		"What": what, "Shared": s.shared, "Names": strings.Join(s.names, " "), "Locations": nginxLocations(s), "TLS": cert != "",
		"HTTPListen": cfg.HTTPListen, "SSLListen": cfg.SSLListen, "SSLOptions": cfg.SSLOptions,
		"Webroot": acmeWebroot, "Fullchain": full, "Key": key,
	})
	return b.Bytes()
}

// siteCert picks a site's certificate: the one named after its first name, or
// one an app on it already has, e.g. when the domain becomes shared. It returns
// "" if there is none, and whether the certificate covers all names.
func siteCert(s site) (cert string, covers bool) {
	candidates := []string{s.names[0]}
	for _, r := range s.routes {
		candidates = append(candidates, r.app.Domain)
	}
	for _, c := range candidates {
		if certCovers(c, s.names) {
			return c, true
		}
	}
	if haveCert(s.names[0]) {
		return s.names[0], false
	}
	for _, c := range candidates {
		if certCovers(c, s.names[:1]) {
			return c, false
		}
	}
	return "", false
}

// applyNginx writes a config file, validates the whole nginx config and reloads.
// If validation fails the previous file (or its absence) is restored, so a bad
// ship config can never take down the other sites on the server.
func applyNginx(path string, content []byte) error {
	if prev, err := os.ReadFile(path); err == nil && bytes.Equal(prev, content) {
		return nil
	}
	return applyFiles(map[string][]byte{path: content}, activateNginx)
}

func activateNginx() error {
	if out, err := combined("nginx", "-t"); err != nil {
		return &proto.Error{Code: proto.CodeProxy, Message: "nginx rejected the generated config; previous config restored", Logs: tail(out, 20)}
	}
	return reloadNginx()
}

// applyNginxSites writes the sites of the changed app and of the apps that
// share, or shared, a domain with it.
func applyNginxSites(cfg *serverConfig, sites []site, changed *proto.App, gone []string) error {
	related := []*proto.App{changed}
	for _, name := range append([]string{changed.Name}, gone...) {
		if was, err := loadApp(name); err == nil {
			related = append(related, was)
		}
	}
	touch := func(a *proto.App) bool {
		return slices.ContainsFunc(related, func(r *proto.App) bool { return a.Name == r.Name || onSameDomain(a, r) })
	}
	render := func(s site) []byte {
		cert, _ := siteCert(s)
		return renderSite(cfg, s, cert)
	}
	changes := siteChanges(sites, gone, func(f string) string { return siteConfPath(cfg, f) }, render, touch)
	if err := passwordChanges(changes, sites, append([]string{changed.Name}, gone...)); err != nil {
		return err
	}
	return applyFiles(changes, activateNginx)
}

// passwordChanges adds the password files of the named apps to changes.
func passwordChanges(changes map[string][]byte, sites []site, names []string) error {
	for _, name := range names {
		var want []byte // nil: no file
		for _, s := range sites {
			for _, r := range s.routes {
				if r.app.Name == name && r.app.PasswordHash != "" {
					want = []byte(proto.PasswordUser + ":" + r.app.PasswordHash + "\n")
				}
			}
		}
		file := passwordFile(name)
		old, err := os.ReadFile(file)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if bytes.Equal(old, want) {
			continue
		}
		if want != nil {
			if err := os.MkdirAll(nginxPasswords, 0o755); err != nil {
				return err
			}
		}
		changes[file] = want
	}
	return nil
}

func reloadNginx() error {
	out, err := combined("systemctl", "reload", "nginx")
	if err != nil {
		if out2, err2 := combined("nginx", "-s", "reload"); err2 != nil {
			return &proto.Error{Code: proto.CodeProxy, Message: fmt.Sprintf("nginx reload failed: %v", err2), Logs: tail(out+out2, 20)}
		}
	}
	// the reload is only a signal: for a moment the old workers still take
	// requests, for a container that is stopped next
	time.Sleep(time.Second)
	return nil
}

// nginxURL sets a.TLS and a.URL by the certificates there are.
func nginxURL(a *proto.App) {
	a.TLS = false
	sites, _ := nginxSites(a)
	for _, s := range sites {
		if cert, _ := siteCert(s); s.names[0] == a.Domain && cert != "" {
			a.TLS = true
		}
	}
	a.URL = "http://" + a.Domain
	if a.TLS {
		a.URL = "https://" + a.Domain
	}
}

// nginxSites are the sites a is on.
func nginxSites(a *proto.App) ([]site, error) {
	apps, err := routedApps(a.Name)
	if err != nil {
		return nil, err
	}
	if a.Current == nil { // being routed for the first time
		c := *a
		c.Current = &proto.Release{}
		a = &c
	}
	sites, err := planSites(append(apps, a))
	return slices.DeleteFunc(sites, func(s site) bool { return !s.has(a.Name) }), err
}

// nginxTLS obtains the certificates a's sites lack with certbot. The sites are
// already served over http, which certbot's challenge needs. Problems are
// warnings, not failures: the app stays reachable over http.
func nginxTLS(cfg *serverConfig, a *proto.App) []string {
	sites, err := nginxSites(a)
	if err != nil {
		return []string{"no TLS: " + err.Error()}
	}
	var warnings []string
	obtained := false
	for _, s := range sites {
		cert, covers := siteCert(s)
		if covers {
			continue
		}
		name := s.names[0]
		var reachable []string
		for _, d := range s.names {
			if ok, why := dnsPointsHere(d, cfg.PublicIP); ok {
				reachable = append(reachable, d)
			} else {
				warnings = append(warnings, fmt.Sprintf("no TLS for %s: %s; add an A record %s → %s and redeploy", d, why, d, cfg.PublicIP))
			}
		}
		if len(reachable) > 0 && reachable[0] == name {
			progress("Requesting TLS certificate for %s", strings.Join(reachable, ", "))
			if err := obtainCert(name, reachable); err != nil {
				warnings = append(warnings, "no TLS: certbot failed: "+err.Error())
			} else {
				obtained = true
				a.CertByShip = a.CertByShip || name == a.Domain
				continue
			}
		}
		if cert != "" {
			warnings = append(warnings, "the certificate of "+cert+" does not cover all aliases")
		}
	}
	if obtained {
		if err := func() error {
			unlock, err := lockProxy()
			if err != nil {
				return err
			}
			defer unlock()
			return route(cfg, a, a.Current.HostPort)
		}(); err != nil {
			warnings = append(warnings, "no TLS: "+err.Error())
		}
	}
	nginxURL(a)
	if a.PasswordHash != "" && !a.TLS {
		warnings = append(warnings, "without HTTPS the site's password goes over the network unencrypted")
	}
	return warnings
}

// certCovers reports whether the certificate named domain is valid for every name.
func certCovers(domain string, names []string) bool {
	if !haveCert(domain) {
		return false
	}
	full, _ := certPaths(domain)
	b, err := os.ReadFile(full)
	if err != nil {
		return false
	}
	block, _ := pem.Decode(b)
	if block == nil {
		return false
	}
	c, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	for _, n := range names {
		if c.VerifyHostname(n) != nil {
			return false
		}
	}
	return true
}

func dnsPointsHere(domain, ip string) (bool, string) {
	if ip == "" {
		return true, ""
	}
	addrs, err := net.LookupHost(domain)
	if err != nil || len(addrs) == 0 {
		return false, domain + " does not resolve"
	}
	if !slices.Contains(addrs, ip) {
		return false, fmt.Sprintf("%s resolves to %s, not to this server", domain, strings.Join(addrs, ", "))
	}
	return true, ""
}

// obtainCert gets one certificate, named after domain, for names.
func obtainCert(domain string, names []string) error {
	if err := os.MkdirAll(acmeWebroot, 0o755); err != nil {
		return err
	}
	args := []string{"certonly", "--webroot", "-w", acmeWebroot, "--cert-name", domain}
	for _, n := range names {
		args = append(args, "-d", n)
	}
	args = append(args, "--non-interactive", "--agree-tos", "--keep-until-expiring", "--expand",
		"--deploy-hook", "systemctl reload nginx")
	if entries, _ := os.ReadDir("/etc/letsencrypt/accounts"); len(entries) == 0 {
		args = append(args, "--register-unsafely-without-email")
	}
	out, err := combined("certbot", args...)
	if err != nil {
		return errors.New(tail(out, 5))
	}
	return nil
}

// nginxDropCert deletes the certificate homebase got for an app that is gone,
// unless another app on the same domain still uses it.
func nginxDropCert(cfg *serverConfig, a *proto.App) {
	if !a.CertByShip {
		return
	}
	full, _ := certPaths(a.Domain)
	confs, _ := filepath.Glob(filepath.Join(cfg.NginxDir, "*"))
	for _, f := range confs {
		if b, err := os.ReadFile(f); err == nil && bytes.Contains(b, []byte(full)) {
			return
		}
	}
	progress("Deleting certificate for %s", a.Domain)
	combined("certbot", "delete", "--cert-name", a.Domain, "--non-interactive")
}
