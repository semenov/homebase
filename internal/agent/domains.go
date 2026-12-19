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
// the same proxy site, so they reach the same container. They are not
// redirects: WebSocket and API clients don't follow those.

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

// domainOwner returns the other app (not one of except) that is served on d.
func domainOwner(d string, except ...string) *proto.App {
	apps, _ := listApps()
	for _, o := range apps {
		if !slices.Contains(except, o.Name) && slices.Contains(siteNames(o), d) {
			return o
		}
	}
	return nil
}

// checkDomainsFree fails if another app already serves one of a's names.
func checkDomainsFree(a *proto.App, except ...string) error {
	if err := checkPrivateNamesFree(a, except...); err != nil {
		return err
	}
	for _, d := range siteNames(a) {
		o := domainOwner(d, append(except, a.Name)...)
		switch {
		case o == nil:
		case o.Domain == d:
			return proto.Errf(proto.CodeConfig, "pick another domain", "%s is the domain of app %q", d, o.Name)
		default:
			return proto.Errf(proto.CodeConfig, "remove it there first: homebase alias rm "+d+" -a "+o.Name,
				"%s is already an alias of app %q", d, o.Name)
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

// alias: shipd alias list|add|rm --app X [DOMAIN]...
func cmdAlias(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: alias list|add|rm --app NAME [DOMAIN]...")
	}
	op := args[0]
	fs := newFlags("alias " + op)
	name := fs.String("app", "", "")
	if err := parse(fs, args[1:]); err != nil {
		return nil, err
	}
	a, err := loadApp(*name)
	if err != nil {
		return nil, err
	}
	var changed []string
	var warnings []string
	if op != "list" {
		if len(fs.Args()) == 0 {
			return nil, proto.Errf(proto.CodeUsage, "", "alias %s needs a domain", op)
		}
		unlock, err := lockApp(a.Name)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if a, err = loadApp(*name); err != nil { // as of the lock
			return nil, err
		}
		prev := slices.Clone(a.Aliases)
		switch op {
		case "add":
			if changed, err = addAliases(a, fs.Args()); err != nil {
				return nil, err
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
			if a.Current != nil && a.Private {
				// docker can't change the names of a running container, so this
				// replaces it, like a restart
				cfg, err := loadServer("")
				if err != nil {
					return nil, err
				}
				if _, err := release(cfg, a, a.Current.Image, a.Current.ContainerPort, 60*time.Second, ""); err != nil {
					return nil, err
				}
			} else if a.Current != nil {
				cfg, err := loadServer("")
				if err != nil {
					return nil, err
				}
				w, err := route(cfg, a, a.Current.HostPort)
				if err != nil {
					a.Aliases = prev
					return nil, err
				}
				warnings = append(warnings, w...)
			}
			a.UpdatedAt = time.Now().UTC()
			if err := saveApp(a); err != nil {
				return nil, err
			}
		}
	}
	return map[string]any{"app": a.Name, "url": a.URL, "domain": a.Domain, "aliases": orEmpty(a.Aliases), "changed": orEmpty(changed), "warnings": warnings}, nil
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
	a, err := loadApp(*from)
	if err != nil {
		return nil, err
	}
	if _, err := loadApp(*to); err == nil {
		return nil, proto.Errf(proto.CodeConfig, "pick another name, or remove that app first (homebase destroy -a "+*to+")",
			"an app named %q already exists", *to)
	}
	if owner := dataOwner(*to); owner != "" && owner != a.Name {
		return nil, proto.Errf(proto.CodeConfig, "pick another name", "the name %q is still used by the data of app %q (it was renamed)", *to, owner)
	}
	unlockOld, err := lockApp(a.Name)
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
	if a, err = loadApp(*from); err != nil { // as of the lock
		return nil, err
	}

	if job := runningJob(a); job != "" {
		return nil, proto.Errf(proto.CodeLocked, "wait for it, or stop it: homebase job stop "+job+" -a "+a.Name, "the job %q is running", job)
	}

	n := *a
	n.Name = *to
	n.Aliases = slices.Clone(a.Aliases)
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
	// below leaves the old app untouched)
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
	for _, r := range []*proto.Release{n.Current, n.Previous} {
		if r == nil || !strings.HasPrefix(r.Image, "ship/"+a.Name+":") {
			continue
		}
		img := "ship/" + n.Name + ":" + strings.TrimPrefix(r.Image, "ship/"+a.Name+":")
		if imageExists(r.Image) && !slices.Contains(tagged, img) {
			if out, err := combined("docker", "tag", r.Image, img); err != nil {
				undoTags()
				return nil, &proto.Error{Code: proto.CodeContainer, Message: "docker tag failed", Logs: tail(out, 5)}
			}
			tagged = append(tagged, img)
			oldImages = append(oldImages, r.Image)
		}
		rr := *r
		rr.Image = img
		if r == n.Current {
			n.Current = &rr
		} else {
			n.Previous = &rr
		}
	}

	var warnings []string
	if n.Current != nil {
		if n.Private {
			n.URL = privateURL(n.Name, n.Current.ContainerPort) // published below
		} else {
			progress("Routing https://%s → 127.0.0.1:%d", strings.Join(siteNames(&n), ", https://"), n.Current.HostPort)
			warnings, err = renameRoute(cfg, a.Name, &n)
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
	removeJobs(a.Name, nil)
	if err := syncJobs(&n); err != nil {
		warnings = append(warnings, "its jobs could not be scheduled: "+err.Error())
	}
	os.RemoveAll(appDir(a.Name)) // the lock is held through the open file
	if n.Private && n.Current != nil {
		// a running container can't get another private name: replace it, like a
		// restart. The old one answers at the old name until then.
		if _, err := release(cfg, &n, n.Current.Image, n.Current.ContainerPort, 60*time.Second, ""); err != nil {
			return nil, proto.Errf(proto.CodeContainer, "fix it and run: homebase restart --prod -a "+n.Name,
				"renamed, but the app did not restart, so it still answers only at http://%s: %v", a.Name, err)
		}
		unpublish(a.Name)
	}

	res := &proto.RenameResult{App: n.Name, RenamedFrom: a.Name, Private: n.Private, Domain: n.Domain, Aliases: n.Aliases, URL: n.URL, TLS: n.TLS, Warnings: warnings}
	for _, v := range n.Volumes {
		res.Volumes = append(res.Volumes, volumeName(volumePrefix(&n), v))
	}
	if db, _ := loadDB(n.Name); db != nil {
		res.Database = db.Name
	}
	return res, nil
}

// renameRoute moves the app's proxy site from the old name to n in one
// reload.
func renameRoute(cfg *serverConfig, oldName string, n *proto.App) ([]string, error) {
	if cfg.proxy() == proxyCaddy {
		return caddyRename(cfg, oldName, n)
	}
	return nginxRename(cfg, oldName, n)
}
