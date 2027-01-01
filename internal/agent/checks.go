package agent

import (
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/semenov/homebase/internal/proto"
)

// cmdChecks lists what a monitoring system should watch: homebase itself sends
// no alerts. It only reads, takes no locks and is quick, so it can be asked
// every minute. A record that can't be read is an error: leaving the app out
// would look like it is gone.
func cmdChecks(args []string) (any, error) {
	if err := parse(newFlags("checks"), args); err != nil {
		return nil, err
	}
	cfg, err := readServerConfig()
	if err != nil {
		cfg = &serverConfig{}
	}
	apps, err := readApps()
	if err != nil {
		return nil, err
	}
	checks, err := planChecks(cfg, apps)
	if err != nil {
		return nil, err
	}
	timers, err := planTimers(apps)
	if err != nil {
		return nil, err
	}
	return proto.Checks{Checks: checks, Timers: timers}, nil
}

// planChecks turns the health check of every app with a release into addresses,
// one for each domain that leads to it.
func planChecks(cfg *serverConfig, apps []*proto.App) ([]proto.Check, error) {
	apps = slices.DeleteFunc(slices.Clone(apps), func(a *proto.App) bool { return a.Current == nil })
	sites, err := planSites(slices.DeleteFunc(slices.Clone(apps), func(a *proto.App) bool { return a.Private || a.Domain == "" }))
	if err != nil {
		return nil, err
	}
	out := []proto.Check{}
	for _, a := range apps {
		if kind, port, _ := proto.PortHealth(a.HealthPath); kind != "" {
			out = append(out, portCheck(cfg, a, kind, port))
			continue
		}
		c := proto.Check{App: a.Name, Container: a.Current.Container, Type: "http", OKBelow: http.StatusInternalServerError}
		found := false
		for _, d := range siteNames(a) {
			i := slices.IndexFunc(sites, func(s site) bool { return slices.Contains(s.names, d) })
			if i < 0 {
				continue
			}
			// on a shared domain the health path can lead to another app, or nowhere
			if r := sites[i].route(a.HealthPath); r == nil || r.app != a {
				continue
			}
			found = found || !redirects(a, d) // a redirect answers even when the app is down
			c.From, c.Alias = proto.FromAnywhere, d != a.Domain
			c.Target = siteScheme(cfg, sites[i], d) + "://" + d + a.HealthPath
			out = append(out, c)
		}
		// on a closed site the proxy answers, with 401, whether or not the app does
		if !found || a.PasswordHash != "" {
			c.Alias = false
			c.From = proto.FromServer
			c.Target = "http://127.0.0.1:" + strconv.Itoa(a.Current.HostPort) + a.HealthPath
			out = append(out, c)
		}
	}
	return out, nil
}

// portCheck is the check of an app whose health is "tcp:PORT" or "tls:PORT".
func portCheck(cfg *serverConfig, a *proto.App, kind string, port int) proto.Check {
	c := proto.Check{App: a.Name, Container: a.Current.Container, Type: kind, AnyCertificate: kind == "tls"}
	num := strconv.Itoa(port)
	if cfg.PublicIP != "" && slices.Contains(a.Ports, num+"/tcp") {
		c.From, c.Target = proto.FromAnywhere, net.JoinHostPort(cfg.PublicIP, num)
		return c
	}
	host := containerIP(a.Current.Container)
	if host == "" {
		host = a.Current.Container // it isn't running: a name that doesn't resolve, so the check fails
	}
	c.From, c.Target = proto.FromServer, net.JoinHostPort(host, num)
	return c
}

func siteScheme(cfg *serverConfig, s site, domain string) string {
	if cfg.proxy() == proxyCaddy {
		return "https"
	}
	if cert, _ := siteCert(s); cert != "" && certCovers(cert, []string{domain}) {
		return "https"
	}
	return "http"
}

// route is the route the proxy takes for a path, nil if there is none.
func (s site) route(p string) *siteRoute {
	p, _, _ = strings.Cut(strings.ToLower(p), "?")
	for i, r := range s.routes {
		if r.paths == nil || slices.ContainsFunc(r.paths, func(claim string) bool {
			folder, isFolder := strings.CutSuffix(strings.ToLower(claim), "*")
			return isFolder && strings.HasPrefix(p, folder) || p == folder
		}) {
			return &s.routes[i]
		}
	}
	return nil
}

// planTimers lists the timers that must be active: those of the jobs and of the
// nightly backups. The service of each fails when a run does.
func planTimers(apps []*proto.App) ([]proto.Timer, error) {
	out := []proto.Timer{}
	add := func(unit string, t proto.Timer) {
		t.Timer, t.Service = unit+".timer", unit+".service"
		out = append(out, t)
	}
	databases := false
	for _, a := range apps {
		for _, j := range a.Jobs {
			add(jobUnit(a.Name, j.Name), proto.Timer{Kind: "job", App: a.Name, Job: j.Name})
		}
		d, err := loadDB(a.Name)
		if err != nil {
			return nil, err
		}
		databases = databases || d != nil
	}
	if backupsEnabled() {
		add(snapshotUnit, proto.Timer{Kind: "backup"})
	}
	if databases {
		add(backupUnit, proto.Timer{Kind: "database_backup"})
	}
	return out, nil
}
