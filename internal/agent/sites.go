package agent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/semenov/homebase/internal/proto"
)

// The proxy config is derived from the records of all apps. Normally an app
// has a site of its own, in a file named after it. Apps can also share a
// domain: those with `paths` answer only there, and one without gets all the
// other paths. Such a domain is a site of its own, in a file named after the
// domain, since neither proxy lets two files define the same host. It exists as
// soon as one app on the domain has paths, whether or not the others are
// deployed, so no app's route depends on another app being there.

// sharedPrefix starts the file names of shared domains. App names cannot
// contain "_".
const sharedPrefix = "_path-"

// site is one config file of the proxy.
type site struct {
	file   string // app name, or sharedPrefix+domain
	names  []string
	shared bool
	// routes are tried in order. One without paths takes everything, so it is
	// the last; a shared site can lack it.
	routes []siteRoute
}

type siteRoute struct {
	app   *proto.App
	paths []string
	port  int
}

func (s site) has(app string) bool {
	return slices.ContainsFunc(s.routes, func(r siteRoute) bool { return r.app.Name == app })
}

// rest is the route for the paths no app claims.
func (s site) rest() *siteRoute {
	if n := len(s.routes); n > 0 && s.routes[n-1].paths == nil {
		return &s.routes[n-1]
	}
	return nil
}

func isPrefix(p string) bool { return strings.HasSuffix(p, "*") }

// planSites works out the sites of the given apps, all of which have a release.
func planSites(apps []*proto.App) ([]site, error) {
	apps = slices.Clone(apps)
	slices.SortFunc(apps, func(a, b *proto.App) int { return cmp.Compare(a.Name, b.Name) })
	on := map[string][]*proto.App{}
	var domains []string
	for _, a := range apps {
		for _, d := range siteNames(a) {
			if on[d] == nil {
				domains = append(domains, d)
			}
			on[d] = append(on[d], a)
		}
	}
	shared := func(d string) bool { return len(on[d]) > 1 || len(on[d][0].Paths) > 0 }

	var sites []site
	for _, a := range apps {
		own := slices.DeleteFunc(siteNames(a), shared)
		if len(own) > 0 {
			sites = append(sites, site{file: a.Name, names: own, routes: []siteRoute{{app: a, port: a.Current.HostPort}}})
		}
	}
	slices.Sort(domains)
	for _, d := range domains {
		if !shared(d) {
			continue
		}
		s, err := sharedSite(d, on[d])
		if err != nil {
			return nil, err
		}
		sites = append(sites, s)
	}
	return sites, nil
}

// sharedSite orders the routes of a domain so that the most specific path
// wins: exact paths, then the longest folder, then the app without paths.
func sharedSite(d string, apps []*proto.App) (site, error) {
	type claim struct {
		path string
		app  *proto.App
	}
	var claims []claim
	var rest *proto.App
	for i, a := range apps {
		for _, o := range apps[:i] {
			if err := domainConflict(a, o, d); err != nil {
				return site{}, err
			}
		}
		if len(a.Paths) == 0 {
			rest = a
		}
		for _, p := range a.Paths {
			claims = append(claims, claim{p, a})
		}
	}
	slices.SortFunc(claims, func(a, b claim) int {
		if ap, bp := isPrefix(a.path), isPrefix(b.path); ap != bp {
			if bp {
				return -1
			}
			return 1
		}
		if isPrefix(a.path) && len(a.path) != len(b.path) {
			return cmp.Compare(len(b.path), len(a.path))
		}
		return cmp.Or(cmp.Compare(a.app.Name, b.app.Name), cmp.Compare(a.path, b.path))
	})
	s := site{file: sharedPrefix + d, names: []string{d}, shared: true}
	for _, c := range claims {
		if n := len(s.routes); n > 0 && s.routes[n-1].app == c.app {
			s.routes[n-1].paths = append(s.routes[n-1].paths, c.path)
			continue
		}
		s.routes = append(s.routes, siteRoute{app: c.app, paths: []string{c.path}, port: c.app.Current.HostPort})
	}
	if rest != nil {
		s.routes = append(s.routes, siteRoute{app: rest, port: rest.Current.HostPort})
	}
	return s, nil
}

// domainConflict tells why a and o cannot both be served on d, or nil.
func domainConflict(a, o *proto.App, d string) error {
	if len(a.Paths) == 0 && len(o.Paths) == 0 {
		share := "; to split the domain by path, give one of the two apps `paths` under [deploy] and deploy that one first"
		if o.Current == nil {
			return proto.Errf(proto.CodeConfig, "deploy it again, or delete it with its data: homebase destroy --data -a "+o.Name,
				"%s still belongs to app %q, which was removed but kept its data", d, o.Name)
		}
		if o.Domain == d {
			return proto.Errf(proto.CodeConfig, "pick another domain"+share, "%s is the domain of app %q", d, o.Name)
		}
		return proto.Errf(proto.CodeConfig, "remove it there first: homebase alias rm "+d+" -a "+o.Name+share,
			"%s is already an alias of app %q", d, o.Name)
	}
	for _, p := range a.Paths {
		if slices.ContainsFunc(o.Paths, func(q string) bool { return proto.SamePath(p, q) }) {
			return proto.Errf(proto.CodeConfig, "remove it from `paths` of one of the two apps", "%s%s already goes to app %q", d, p, o.Name)
		}
	}
	return nil
}

// routedApps are the apps the proxy serves, without the named ones.
func routedApps(except ...string) ([]*proto.App, error) {
	entries, err := os.ReadDir(appsDir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var apps []*proto.App
	for _, e := range entries {
		if !e.IsDir() || slices.Contains(except, e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(appDir(e.Name()), "app.json"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		var a proto.App
		if err == nil {
			err = json.Unmarshal(b, &a)
		}
		if err != nil {
			// leaving it out would drop its routes from a shared domain
			return nil, fmt.Errorf("cannot read the record of app %q: %w", e.Name(), err)
		}
		if a.Current != nil && !a.Private && a.Domain != "" {
			apps = append(apps, &a)
		}
	}
	return apps, nil
}

// siteChanges compares the config files with the planned sites. It returns
// what to write, nil meaning to remove the file. Only the sites of apps for
// which touch is true are considered. gone are apps whose own file must go.
func siteChanges(sites []site, gone []string, path func(string) string, render func(site) []byte, touch func(*proto.App) bool) map[string][]byte {
	changes := map[string][]byte{}
	wanted := map[string]bool{}
	remove := slices.Clone(gone)
	for _, s := range sites {
		wanted[s.file] = true
		touched := false
		for _, r := range s.routes {
			if touch(r.app) {
				touched = true
				remove = append(remove, r.app.Name) // unless it has a site of its own
			}
		}
		if !touched {
			continue
		}
		p, content := path(s.file), render(s)
		if old, err := os.ReadFile(p); err != nil || !bytes.Equal(old, content) {
			changes[p] = content
		}
	}
	files, _ := filepath.Glob(path(sharedPrefix + "*"))
	for _, name := range remove {
		if !wanted[name] {
			files = append(files, path(name))
		}
	}
	for _, s := range sites {
		files = slices.DeleteFunc(files, func(f string) bool { return f == path(s.file) })
	}
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			changes[f] = nil
		}
	}
	return changes
}

// applyFiles makes all changes and activates them at once. If that fails, every
// file is put back, so a bad route never affects the running ones.
func applyFiles(changes map[string][]byte, activate func() error) error {
	if len(changes) == 0 {
		return nil
	}
	prev := map[string][]byte{}
	restore := func() {
		for p, b := range prev {
			if b == nil {
				os.Remove(p)
			} else {
				writeFileAtomic(p, b, 0o644)
			}
		}
	}
	for p, content := range changes {
		old, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			restore()
			return err
		}
		if err == nil && old == nil {
			old = []byte{}
		}
		prev[p] = old
		if content == nil {
			err = os.Remove(p)
			if errors.Is(err, os.ErrNotExist) {
				err = nil
			}
		} else {
			err = writeFileAtomic(p, content, 0o644)
		}
		if err != nil {
			restore()
			return err
		}
	}
	if err := activate(); err != nil {
		restore()
		return err
	}
	return nil
}

// lockProxy serializes changes to the proxy config, waiting for its turn. The
// config is made from the records of all apps, so whoever changes a route holds
// it until the app's record is saved: otherwise a deploy of another app in that
// moment would write the old route back.
func lockProxy() (func(), error) { return lockServer("proxy.lock") }

// lockServer takes a lock shared by all apps on the server, waiting for its
// turn. The func releases it; calling it again does nothing.
func lockServer(file string) (func(), error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir, file), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

// sharedWith lists the other apps on a's domains.
func sharedWith(a *proto.App) []proto.SharedApp {
	if a.Private || a.Domain == "" {
		return nil
	}
	var out []proto.SharedApp
	apps, _ := listApps()
	for _, o := range apps {
		if o.Name == a.Name || o.Current == nil {
			continue
		}
		for _, d := range siteNames(o) {
			if slices.Contains(siteNames(a), d) {
				out = append(out, proto.SharedApp{App: o.Name, Domain: d, Paths: o.Paths})
			}
		}
	}
	return out
}
