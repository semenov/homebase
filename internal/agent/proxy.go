package agent

import (
	"slices"
	"strings"

	"github.com/semenov/homebase/internal/proto"
)

const (
	proxyCaddy = "caddy"
	proxyNginx = "nginx"
)

// route points the app's domains (or its paths on them) at hostPort through the
// server's reverse proxy, in one reload. gone are old names of the app. The
// caller holds lockProxy until it has saved the app, and then calls routeTLS.
func route(cfg *serverConfig, a *proto.App, hostPort int, gone ...string) error {
	apps, err := routedApps(append(gone, a.Name)...)
	if err != nil {
		return err
	}
	now := *a
	now.Current = &proto.Release{HostPort: hostPort}
	if cfg.proxy() == proxyCaddy {
		if err := ensureCaddyfile(); err != nil {
			return err
		}
	}
	what := ""
	if len(a.Paths) > 0 {
		what = " (" + strings.Join(a.Paths, ", ") + ")"
	}
	progress("Routing %s%s → 127.0.0.1:%d", strings.Join(siteNames(a), ", "), what, hostPort)
	if err := applySites(cfg, append(apps, &now), a, gone); err != nil {
		return err
	}
	if cfg.proxy() == proxyCaddy {
		a.URL = "https://" + a.Domain
	} else {
		nginxURL(a)
	}
	return nil
}

// routeTLS makes sure the app's domains have certificates and sets a.TLS and
// a.URL. Problems are returned as warnings. It can take a while, so it runs
// without lockProxy, once the app is saved.
func routeTLS(cfg *serverConfig, a *proto.App) []string {
	if cfg.proxy() == proxyCaddy {
		return caddyTLS(cfg, a)
	}
	return nginxTLS(cfg, a)
}

// unroute removes the app from the proxy. The caller holds lockProxy until it
// has saved the app without its release.
func unroute(cfg *serverConfig, a *proto.App) error {
	apps, err := routedApps(a.Name)
	if err != nil {
		return err
	}
	if err := applySites(cfg, apps, a, []string{a.Name}); err != nil {
		return err
	}
	if cfg.proxy() == proxyNginx {
		nginxDropCert(cfg, a)
	}
	return nil
}

// applySites writes the sites of apps. changed is the app this is about, nil to
// bring everything up to date.
func applySites(cfg *serverConfig, apps []*proto.App, changed *proto.App, gone []string) error {
	sites, err := planSites(apps)
	if err != nil {
		return err
	}
	if cfg.proxy() == proxyCaddy {
		return applyCaddySites(sites, changed, gone)
	}
	return applyNginxSites(cfg, sites, changed, gone)
}

// reroute re-applies the routes of all apps, e.g. after switching proxies.
func reroute(cfg *serverConfig) {
	apps, _ := listApps()
	for _, a := range apps {
		if err := rerouteApp(cfg, a.Name); err != nil {
			progress("  failed: %v", err)
		}
	}
}

func rerouteApp(cfg *serverConfig, name string) error {
	unlock, err := lockFile(appLock(name), waitTurn) // a deploy may be going on
	if err != nil {
		return err
	}
	defer unlock()
	a, err := loadApp(name)
	if isNotFound(err) || err == nil && (a.Current == nil || a.Private) {
		return nil
	}
	if err == nil {
		progress("Re-routing %s", a.Name)
		if a.PasswordHash != "" {
			err = hashPassword(cfg, a) // the proxies want different ones
		}
		if err == nil {
			_, err = routeAndSave(cfg, a)
		}
	}
	return err
}

// routeAndSave routes an app to its current release and saves it.
func routeAndSave(cfg *serverConfig, a *proto.App) ([]string, error) {
	unlock, err := lockProxy()
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := route(cfg, a, a.Current.HostPort); err != nil {
		return nil, err
	}
	if err := saveApp(a); err != nil {
		return nil, err
	}
	unlock()
	warnings := routeTLS(cfg, a)
	return warnings, saveApp(a)
}

// onSameDomain reports whether two apps have a domain in common.
func onSameDomain(a, b *proto.App) bool {
	return slices.ContainsFunc(siteNames(a), func(d string) bool { return slices.Contains(siteNames(b), d) })
}
