package agent

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/semenov/homebase/internal/proto"
)

// An app is served on its domain plus any number of aliases: more names in
// the same proxy site, so they reach the same container: WebSocket and API
// clients don't follow redirects. Only the aliases in Redirects are redirects
// to the domain, for browsers.

var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func checkDomain(d string) error {
	if len(d) > 253 || !domainRe.MatchString(d) || !strings.Contains(d, ".") {
		return proto.Errf(proto.CodeConfig, "use a host name like app.example.com", "invalid domain %q", d)
	}
	return nil
}

func normDomain(d string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(d)), ".")
}

// siteNames are the names an app is served on: its domain, then its aliases.
// A private app has no site.
func siteNames(a *proto.App) []string {
	if a.Private {
		return nil
	}
	return append([]string{a.Domain}, a.Aliases...)
}

// checkDomainFree fails if another app (not one of except) is served on d and
// leaves no room for a there: apps can share a domain by path.
func checkDomainFree(a *proto.App, d string, except ...string) error {
	apps, _ := listApps()
	for _, o := range apps {
		if o.Name == a.Name || slices.Contains(except, o.Name) || !slices.Contains(siteNames(o), d) {
			continue
		}
		if err := domainConflict(a, o, d); err != nil {
			return err
		}
	}
	return nil
}

// checkDomainsFree is checkDomainFree for all of a's names.
func checkDomainsFree(a *proto.App, except ...string) error {
	if err := checkPrivateNamesFree(a, except...); err != nil {
		return err
	}
	for _, d := range siteNames(a) {
		if err := checkDomainFree(a, d, except...); err != nil {
			return err
		}
	}
	return nil
}

// addAliases adds domains to a's aliases, skipping its main domain and the
// ones it has. It returns the added ones.
func addAliases(a *proto.App, domains []string) ([]string, error) {
	var added []string
	for _, d := range domains {
		d = normDomain(d)
		check := checkDomain
		if a.Private {
			check = checkPrivateName
		}
		if err := check(d); err != nil {
			return nil, err
		}
		if d == a.Domain || a.Private && d == a.Name || slices.Contains(a.Aliases, d) {
			continue
		}
		a.Aliases = append(a.Aliases, d)
		added = append(added, d)
	}
	return added, nil
}

// redirects tells whether d is an alias of a that leads to its domain.
func redirects(a *proto.App, d string) bool {
	return !a.Private && slices.Contains(a.Redirects, d) && slices.Contains(a.Aliases, d)
}

// setRedirects makes those of the domains that are aliases of a lead to its
// domain, or serve the app. It returns the ones that changed.
func setRedirects(a *proto.App, domains []string, on bool) []string {
	var changed []string
	for _, d := range domains {
		d = normDomain(d)
		if !slices.Contains(a.Aliases, d) || redirects(a, d) == on {
			continue
		}
		a.Redirects = slices.DeleteFunc(slices.Clone(a.Redirects), func(r string) bool { return r == d })
		if on {
			a.Redirects = append(a.Redirects, d)
		}
		changed = append(changed, d)
	}
	return changed
}

// volumePrefix is the name the app's docker volumes are under.
func volumePrefix(a *proto.App) string {
	if a.VolumePrefix != "" {
		return a.VolumePrefix
	}
	return a.Name
}

// dataOwner returns the app that was renamed from name and still keeps its
// volumes under that name, so a new app called name must not be created.
func dataOwner(name string) string {
	apps, _ := listApps()
	for _, o := range apps {
		if o.Name != name && o.VolumePrefix == name {
			return o.Name
		}
	}
	return ""
}

func renamedError(name, owner string) error {
	return proto.Errf(proto.CodeConfig,
		`set name = "`+owner+`" in homebase.toml (or deploy with -a `+owner+`); to make a new app, pick another name`,
		"app %q was renamed to %q, which still keeps its data under the old name", name, owner)
}

// alias: shipd alias list|add|rm --app X [--redirect] [DOMAIN]...
func cmdAlias(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: alias list|add|rm --app NAME [DOMAIN]...")
	}
	op := args[0]
	fs := newFlags("alias " + op)
	name := fs.String("app", "", "")
	redirect := fs.Bool("redirect", false, "add: the domains lead to the app's domain instead of serving it")
	if err := parse(fs, args[1:]); err != nil {
		return nil, err
	}
	var a *proto.App
	var err error
	var changed, warnings []string
	if op == "list" {
		if a, err = loadApp(*name); err != nil {
			return nil, err
		}
	} else {
		if len(fs.Args()) == 0 {
			return nil, proto.Errf(proto.CodeUsage, "", "alias %s needs a domain", op)
		}
		var unlock func()
		if a, unlock, err = takeApp(*name); err != nil {
			return nil, err
		}
		defer unlock()
		switch op {
		case "add":
			if *redirect && a.Private {
				return nil, privateRedirect()
			}
			if changed, err = addAliases(a, fs.Args()); err != nil {
				return nil, err
			}
			for _, d := range setRedirects(a, fs.Args(), *redirect) {
				if !slices.Contains(changed, d) {
					changed = append(changed, d)
				}
			}
			if err := checkDomainsFree(a); err != nil {
				return nil, err
			}
		case "rm", "remove":
			for _, d := range fs.Args() {
				d = normDomain(d)
				switch {
				case d == a.Domain:
					return nil, proto.Errf(proto.CodeUsage, "rename the app (homebase rename) or deploy with --domain to change it",
						"%s is the app's main domain, not an alias", d)
				case slices.Contains(a.Aliases, d):
					a.Aliases = slices.DeleteFunc(a.Aliases, func(s string) bool { return s == d })
					changed = append(changed, d)
				default:
					warnings = append(warnings, d+" was not an alias of "+a.Name)
				}
			}
		default:
			return nil, proto.Errf(proto.CodeUsage, "", "unknown alias operation %q", op)
		}
		if len(changed) > 0 {
			w, err := saveNames(a)
			if err != nil {
				return nil, err
			}
			warnings = append(warnings, w...)
		}
	}
	return map[string]any{"app": a.Name, "url": a.URL, "domain": a.Domain, "aliases": orEmpty(a.Aliases), "redirects": orEmpty(a.Redirects), "changed": orEmpty(changed), "warnings": warnings}, nil
}

func privateRedirect() error {
	return proto.Errf(proto.CodeConfig, "remove the redirects, or public = false", "a private app has no domain to redirect to")
}

// saveNames makes a running app answer at its new names, and saves it.
func saveNames(a *proto.App) (warnings []string, err error) {
	a.UpdatedAt = time.Now().UTC()
	if a.Current == nil {
		return nil, saveApp(a)
	}
	cfg, err := loadServer("")
	if err != nil {
		return nil, err
	}
	if a.Private {
		// docker can't change the names of a running container, so this
		// replaces it, like a restart
		_, err := release(cfg, a, *restartOf(a), 60*time.Second, "")
		return nil, err
	}
	return routeAndSave(cfg, a)
}

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// rename: shipd rename --app OLD --to NEW [--domain D] [--no-alias]
//
// The app keeps everything: its record and release history, env, database
// (which keeps its name; DATABASE_URL stays valid), volumes (which docker
// cannot rename, so they keep theirs) and images (retagged). The running
// container is renamed in place, not restarted, and the proxy switches with
// one reload, so open connections, WebSockets included, stay up.
func cmdRename(args []string) (any, error) {
	fs := newFlags("rename")
	from := fs.String("app", "", "")
	to := fs.String("to", "", "")
	domain := fs.String("domain", "", "")
	noAlias := fs.Bool("no-alias", false, "don't keep the old domain as an alias")
	if err := parse(fs, args); err != nil {
		return nil, err
	}
	if err := checkAppName(*to); err != nil {
		return nil, err
	}
	if *to == *from {
		return nil, proto.Errf(proto.CodeUsage, "", "the app is already called %q", *to)
	}
	cfg, err := loadServer("")
	if err != nil {
		return nil, err
	}
	a, unlockOld, err := takeApp(*from)
	if err != nil {
		return nil, err
	}
	defer unlockOld()
	newDir := appDir(*to)
	_, statErr := os.Stat(newDir)
	createdDir := errors.Is(statErr, os.ErrNotExist)
	unlockNew, err := lockApp(*to)
	if err != nil {
		return nil, err
	}
	done := false
	defer func() {
		unlockNew()
		if !done && createdDir {
			os.RemoveAll(newDir)
		}
	}()
	if _, err := loadApp(*to); err == nil {
		return nil, proto.Errf(proto.CodeConfig, "pick another name, or remove that app first (homebase destroy -a "+*to+")",
			"an app named %q already exists", *to)
	} else if !isNotFound(err) {
		return nil, err
	}
	if owner := dataOwner(*to); owner != "" && owner != a.Name {
		return nil, proto.Errf(proto.CodeConfig, "pick another name", "the name %q is still used by the data of app %q (it was renamed)", *to, owner)
	}

	if job := runningJob(a); job != "" {
		return nil, proto.Errf(proto.CodeLocked, "wait for it, or stop it: homebase job stop "+job+" -a "+a.Name, "the job %q is running", job)
	}
	unlockRuns, err := holdRuns(a.Name)
	if err != nil {
		return nil, err
	}
	defer unlockRuns()

	n := *a
	n.Name = *to
	n.Aliases, n.Redirects = slices.Clone(a.Aliases), slices.Clone(a.Redirects)
	n.VolumePrefix = volumePrefix(a)
	if n.VolumePrefix == n.Name { // renamed back
		n.VolumePrefix = ""
	}
	if n.Private {
		if *domain != "" {
			return nil, proto.Errf(proto.CodeUsage, "rename it without --domain", "a private app has no domain")
		}
		if err := checkPrivateName(n.Name); err != nil {
			return nil, err
		}
		if !*noAlias && !slices.Contains(n.Aliases, a.Name) {
			n.Aliases = append([]string{a.Name}, n.Aliases...)
		}
		n.Aliases = slices.DeleteFunc(n.Aliases, func(d string) bool { return d == n.Name })
	} else {
		if *domain != "" {
			n.Domain = normDomain(*domain)
		} else if n.Domain, err = defaultDomain(cfg, n.Name); err != nil {
			return nil, err
		}
		if err := checkDomain(n.Domain); err != nil {
			return nil, err
		}
		if !*noAlias && a.Domain != n.Domain && !slices.Contains(n.Aliases, a.Domain) {
			n.Aliases = append([]string{a.Domain}, n.Aliases...)
		}
		n.Aliases = slices.DeleteFunc(n.Aliases, func(d string) bool { return d == n.Domain })
	}
	if err := checkDomainsFree(&n, a.Name); err != nil {
		return nil, err
	}

	// the new record's files: env and database link (copied, so a failure
	// below leaves the old app untouched). No env change may get lost in between.
	unlockEnv, err := lockEnv(a.Name)
	if err != nil {
		return nil, err
	}
	defer unlockEnv()
	for _, f := range []string{"env", "db.json"} {
		b, err := os.ReadFile(filepath.Join(appDir(a.Name), f))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := writeFileAtomic(filepath.Join(newDir, f), b, 0o600); err != nil {
			return nil, err
		}
	}

	// images: ship/<old>:<id> → ship/<new>:<id>
	var tagged []string
	undoTags := func() {
		for _, t := range tagged {
			combined("docker", "rmi", t)
		}
	}
	var oldImages []string
	retag := func(r *proto.Release) (*proto.Release, error) {
		if r == nil || !strings.HasPrefix(r.Image, "ship/"+a.Name+":") {
			return r, nil
		}
		img := "ship/" + n.Name + ":" + strings.TrimPrefix(r.Image, "ship/"+a.Name+":")
		if !slices.Contains(tagged, img) && imageExists(r.Image) {
			if out, err := combined("docker", "tag", r.Image, img); err != nil {
				return nil, &proto.Error{Code: proto.CodeContainer, Message: "docker tag failed", Logs: tail(out, 5)}
			}
			tagged = append(tagged, img)
			oldImages = append(oldImages, r.Image)
		}
		rr := *r
		rr.Image = img
		return &rr, nil
	}
	n.History = slices.Clone(a.History)
	list := []**proto.Release{&n.Current, &n.Previous}
	for i := range n.History {
		list = append(list, &n.History[i])
	}
	for _, r := range list {
		if *r, err = retag(*r); err != nil {
			undoTags()
			return nil, err
		}
	}

	unlockProxy, err := lockProxy()
	if err != nil {
		undoTags()
		return nil, err
	}
	defer unlockProxy()
	var warnings []string
	if n.Current != nil {
		if n.Private {
			n.URL = privateURL(n.Name, n.Current.ContainerPort) // published below
		} else {
			if cfg.proxy() == proxyNginx {
				n.CertByShip = false // the old domain's certificate; the new one gets its own
			}
			err = route(cfg, &n, n.Current.HostPort, a.Name)
		}
		if err != nil {
			undoTags()
			return nil, err
		}
		// the running container gets the new name; it keeps running
		newContainer := "ship-" + n.Name + "-" + n.Current.ID
		if _, err := combined("docker", "rename", n.Current.Container, newContainer); err == nil {
			c := *n.Current
			c.Container = newContainer
			n.Current = &c
		}
	} else {
		n.URL, n.TLS = "", false
	}
	n.UpdatedAt = time.Now().UTC()
	if err := saveApp(&n); err != nil {
		return nil, err
	}
	done = true

	// the old name: its record, images and backups
	for _, img := range oldImages {
		combined("docker", "rmi", img) // only removes the tag
	}
	if _, err := os.Stat(filepath.Join(backupsDir, a.Name)); err == nil {
		if _, err := os.Stat(filepath.Join(backupsDir, n.Name)); errors.Is(err, os.ErrNotExist) {
			os.Rename(filepath.Join(backupsDir, a.Name), filepath.Join(backupsDir, n.Name))
		}
	}
	os.Rename(jobsDir(a.Name), jobsDir(n.Name))
	os.Rename(releasesDir(a.Name), releasesDir(n.Name))
	removeJobs(a.Name, nil)
	if err := syncJobs(&n); err != nil {
		warnings = append(warnings, "its jobs could not be scheduled: "+err.Error())
	}
	os.RemoveAll(appDir(a.Name)) // the locks are held through the open files
	unlockEnv()
	unlockProxy()
	if !n.Private && n.Current != nil {
		// with nginx, https on the old domain can pause while certbot runs
		warnings = append(warnings, routeTLS(cfg, &n)...)
		if err := saveApp(&n); err != nil {
			return nil, err
		}
	}
	if n.Private && n.Current != nil {
		// a running container can't get another private name: replace it, like a
		// restart. The old one answers at the old name until then.
		if _, err := release(cfg, &n, *restartOf(&n), 60*time.Second, ""); err != nil {
			return nil, proto.Errf(proto.CodeContainer, "fix it and run: homebase restart --prod -a "+n.Name,
				"renamed, but the app did not restart, so it still answers only at http://%s: %v", a.Name, err)
		}
		unpublish(a.Name)
	}

	res := &proto.RenameResult{App: n.Name, RenamedFrom: a.Name, Private: n.Private, Domain: n.Domain, Aliases: n.Aliases, Redirects: n.Redirects, URL: n.URL, TLS: n.TLS, Volumes: volumeNames(&n), Warnings: warnings}
	if db, _ := loadDB(n.Name); db != nil {
		res.Database = db.Name
	}
	return res, nil
}
