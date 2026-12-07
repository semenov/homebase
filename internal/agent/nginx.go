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
	"slices"
	"strings"
	"text/template"

	"github.com/semenov/homebase/internal/proto"
)

func siteConfPath(cfg *serverConfig, app string) string {
	return filepath.Join(cfg.NginxDir, "ship-"+app+".conf")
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

var siteTmpl = template.Must(template.New("site").Parse(`# managed by ship: app {{.App}} (do not edit, rewritten on every deploy)
{{define "proxy"}}
    client_max_body_size 100m;

    location / {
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
    }
{{- end}}
server {
{{- range .HTTPListen}}
    listen {{.}};
{{- end}}
    server_name {{.Names}};

    location /.well-known/acme-challenge/ {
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

// renderSite is the app's server blocks for its domain and aliases. With
// tls they use one certificate, named after the domain.
func renderSite(cfg *serverConfig, a *proto.App, port int, tls bool) []byte {
	full, key := certPaths(a.Domain)
	var b bytes.Buffer
	siteTmpl.Execute(&b, map[string]any{
		"App": a.Name, "Names": strings.Join(siteNames(a), " "), "Port": port, "TLS": tls,
		"HTTPListen": cfg.HTTPListen, "SSLListen": cfg.SSLListen, "SSLOptions": cfg.SSLOptions,
		"Webroot": acmeWebroot, "Fullchain": full, "Key": key,
	})
	return b.Bytes()
}

// applyNginx writes a config file, validates the whole nginx config and reloads.
// If validation fails the previous file (or its absence) is restored, so a bad
// ship config can never take down the other sites on the server.
func applyNginx(path string, content []byte) error {
	prev, prevErr := os.ReadFile(path)
	if prevErr == nil && bytes.Equal(prev, content) {
		return nil
	}
	if err := writeFileAtomic(path, content, 0o644); err != nil {
		return err
	}
	if out, err := combined("nginx", "-t"); err != nil {
		if prevErr == nil {
			writeFileAtomic(path, prev, 0o644)
		} else {
			os.Remove(path)
		}
		return &proto.Error{Code: proto.CodeProxy, Message: "nginx rejected the generated config; previous config restored", Logs: tail(out, 20)}
	}
	return reloadNginx()
}

func removeNginx(path string) error {
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return reloadNginx()
}

func reloadNginx() error {
	out, err := combined("systemctl", "reload", "nginx")
	if err != nil {
		if out2, err2 := combined("nginx", "-s", "reload"); err2 != nil {
			return &proto.Error{Code: proto.CodeProxy, Message: fmt.Sprintf("nginx reload failed: %v", err2), Logs: tail(out+out2, 20)}
		}
	}
	return nil
}

// nginxRoute points the app's domain and aliases at hostPort, obtaining a
// certificate for them with certbot if needed. TLS problems are warnings, not
// failures: the app stays reachable over http.
func nginxRoute(cfg *serverConfig, a *proto.App, hostPort int) ([]string, error) {
	path := siteConfPath(cfg, a.Name)
	names := siteNames(a)
	var warnings []string
	a.TLS = certCovers(a.Domain, names)
	if !a.TLS {
		// every name must be served before certbot's http challenge; with a
		// certificate that lacks a new alias, keep https for the others
		had := haveCert(a.Domain)
		progress("Configuring nginx for %s://%s", map[bool]string{true: "https", false: "http"}[had], strings.Join(names, ", "))
		if err := applyNginx(path, renderSite(cfg, a, hostPort, had)); err != nil {
			return nil, err
		}
		var reachable []string
		for _, d := range names {
			if ok, why := dnsPointsHere(d, cfg.PublicIP); ok {
				reachable = append(reachable, d)
			} else {
				warnings = append(warnings, fmt.Sprintf("no TLS for %s: %s; add an A record %s → %s and redeploy", d, why, d, cfg.PublicIP))
			}
		}
		if len(reachable) > 0 && reachable[0] == a.Domain {
			progress("Requesting TLS certificate for %s", strings.Join(reachable, ", "))
			if err := obtainCert(a.Domain, reachable); err != nil {
				warnings = append(warnings, "no TLS: certbot failed: "+err.Error())
			} else {
				a.TLS, a.CertByShip = true, true
			}
		}
		if !a.TLS && had {
			a.TLS = true
			warnings = append(warnings, "the certificate of "+a.Domain+" does not cover all aliases")
		}
	}
	if a.TLS {
		progress("Configuring nginx for https://%s", strings.Join(names, ", "))
		if err := applyNginx(path, renderSite(cfg, a, hostPort, true)); err != nil {
			return nil, err
		}
	}
	a.URL = "http://" + a.Domain
	if a.TLS {
		a.URL = "https://" + a.Domain
	}
	return warnings, nil
}

// nginxRename moves the app's server blocks from the old name's file to n's.
// The new domain needs a certificate first, so unlike with Caddy, https on
// the old domain can pause while certbot runs.
func nginxRename(cfg *serverConfig, oldName string, n *proto.App) ([]string, error) {
	oldPath := siteConfPath(cfg, oldName)
	oldContent, oldErr := os.ReadFile(oldPath)
	if oldErr == nil {
		if err := os.Remove(oldPath); err != nil {
			return nil, err
		}
	}
	n.CertByShip = false
	warnings, err := nginxRoute(cfg, n, n.Current.HostPort)
	if err != nil && oldErr == nil {
		os.Remove(siteConfPath(cfg, n.Name))
		writeFileAtomic(oldPath, oldContent, 0o644)
		reloadNginx()
	}
	return warnings, err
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

func nginxUnroute(cfg *serverConfig, a *proto.App) error {
	if err := removeNginx(siteConfPath(cfg, a.Name)); err != nil {
		return err
	}
	if a.CertByShip {
		progress("Deleting certificate for %s", a.Domain)
		combined("certbot", "delete", "--cert-name", a.Domain, "--non-interactive")
	}
	return nil
}
