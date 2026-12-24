package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/semenov/homebase/internal/proto"
)

// Older versions published dev servers from Macs here ("shares"): each Mac
// kept a reverse SSH tunnel open to a port on this server, and the proxy
// routed https://<name>.<dev domain> into it. Shares are gone, since a dev
// server runs on the Mac as its user and must not be reachable from the
// internet. dropShares removes what they left behind.

const (
	sharesDir   = stateDir + "/shares"
	tunnelsFile = stateDir + "/tunnels.json"
)

var ssPIDRe = regexp.MustCompile(`pid=(\d+)`)

// dropShares removes the routes, records and tunnel sessions of shares. It is
// cheap when there is nothing to remove, so shipd runs it before every command.
func dropShares() {
	_, errShares := os.Stat(sharesDir)
	_, errTunnels := os.Stat(tunnelsFile)
	leftovers, _ := filepath.Glob(filepath.Join(caddyShipDir, "_dev-*.caddy"))
	if errors.Is(errShares, os.ErrNotExist) && errors.Is(errTunnels, os.ErrNotExist) && len(leftovers) == 0 {
		return
	}
	progress("Removing the shares of older homebase versions")
	if cfg, err := loadServer(""); err == nil {
		if unlock, err := lockProxy(); err == nil {
			defer unlock()
		}
		entries, _ := os.ReadDir(sharesDir)
		for _, e := range entries {
			var sh struct {
				Name       string `json:"name"`
				Host       string `json:"host"`
				CertByShip bool   `json:"cert_by_ship"`
			}
			b, err := os.ReadFile(filepath.Join(sharesDir, e.Name()))
			if err != nil || json.Unmarshal(b, &sh) != nil || sh.Name == "" {
				continue
			}
			unroute(cfg, &proto.App{Name: "_dev-" + sh.Name, Domain: sh.Host, CertByShip: sh.CertByShip})
		}
	}
	// routes whose record is gone already
	if leftovers, _ = filepath.Glob(filepath.Join(caddyShipDir, "_dev-*.caddy")); len(leftovers) > 0 {
		for _, f := range leftovers {
			os.Remove(f)
		}
		reloadCaddy()
	}
	var tunnels map[string]struct {
		Port int `json:"port"`
	}
	if b, err := os.ReadFile(tunnelsFile); err == nil && json.Unmarshal(b, &tunnels) == nil {
		for _, t := range tunnels {
			closeTunnel(t.Port)
		}
	}
	os.RemoveAll(sharesDir)
	for _, f := range []string{tunnelsFile, tunnelsFile + ".lock"} {
		os.Remove(f)
	}
}

// closeTunnel ends the sshd session that a Mac's tunnel holds port with.
func closeTunnel(port int) {
	out, _ := output("ss", "-ltnpH", "sport = :"+strconv.Itoa(port))
	// the session process is "sshd-session" since OpenSSH 9.8
	if m := ssUserRe.FindStringSubmatch(out); m == nil || !strings.HasPrefix(m[1], "sshd") {
		return
	}
	if m := ssPIDRe.FindStringSubmatch(out); m != nil {
		if pid, _ := strconv.Atoi(m[1]); pid > 1 {
			syscall.Kill(pid, syscall.SIGTERM)
		}
	}
}
