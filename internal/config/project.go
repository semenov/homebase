package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/semenov/homebase/internal/proto"
)

// ProjectFile is the per-project settings file, meant to be committed.
const ProjectFile = "homebase.toml"

// ShipFile is the settings file of ship, which homebase replaced. Its settings
// move into the [deploy] table of homebase.toml.
const ShipFile = "ship.toml"

// Project is homebase.toml. Every field is optional. Ports are machine
// specific and normally live in the registry; Port here pins one.
type Project struct {
	Name   string            `toml:"name,omitempty"`
	Start  string            `toml:"start,omitempty"`
	Port   int               `toml:"port,omitzero"`
	Env    map[string]string `toml:"env,omitempty"`
	Deploy *Deploy           `toml:"deploy,omitempty"`

	// FromShip is set when the deploy settings were read from ship.toml;
	// Save moves them into homebase.toml and removes ship.toml.
	FromShip bool `toml:"-"`
}

// Deploy is the [deploy] table: how the project runs on the server.
type Deploy struct {
	Name       string   `toml:"name,omitempty"`   // app name on the server, if not the project's name
	Server     string   `toml:"server,omitempty"` // ssh target, user@host
	Domain     string   `toml:"domain,omitempty"`
	Aliases    []string `toml:"aliases,omitempty"`   // more domains served by the same app; `homebase alias rm` removes one
	Redirects  []string `toml:"redirects,omitempty"` // domains that lead to the app's own instead
	Paths      []string `toml:"paths,omitempty"`     // the only paths it answers on its domains; other apps can have the rest
	Port       int      `toml:"port,omitzero"`       // port the app listens on in the container
	Health     string   `toml:"health,omitempty"`    // must answer non-5xx before traffic switches; or "tcp:PORT", "tls:PORT"
	Start      string   `toml:"start,omitempty"`     // start command when there is no Dockerfile
	Dockerfile string   `toml:"dockerfile,omitempty"`
	Build      string   `toml:"build,omitempty"`   // "local" (default) or "remote"
	Volumes    []string `toml:"volumes,omitempty"` // container paths that persist across deploys
	// Ports are public ports of its own, without the proxy: "8443/tcp", "3478/udp".
	// Only one release can have them, so they imply StopFirst.
	Ports     []string `toml:"ports,omitempty"`
	StopFirst bool     `toml:"stop_first,omitempty"` // stop the old release before the new one starts
	Release   string   `toml:"release,omitempty"`    // runs in the new image before traffic switches
	Memory    string   `toml:"memory,omitempty"`     // memory limit like "256m"
	// Backup lists the paths in volumes that the nightly backup saves. nil:
	// not decided; empty: nothing.
	Backup *[]string `toml:"backup"`
	// RequiredEnv are variables that must be set on the server, or a deploy
	// stops before the build.
	RequiredEnv []string `toml:"required_env,omitempty"`
	// Password: the proxy asks visitors for the value of proto.PasswordEnv.
	Password Password `toml:"password,omitempty"`
	// Public = false: no domain and no proxy route, only other apps on the
	// server reach it. nil keeps what the app is (a new one is public).
	Public *bool       `toml:"public"`
	Jobs   []proto.Job `toml:"jobs,omitempty"` // commands that run on a schedule
}

// Password tells whether the site is closed with a password. It is a type of its
// own for the error when somebody writes the password itself into the file.
type Password bool

func (p *Password) UnmarshalTOML(v any) error {
	on, ok := v.(bool)
	if !ok {
		return errors.New("password under [deploy] is true or false, as this file is committed; the password itself goes to the server: homebase env set " + proto.PasswordEnv + " --prod")
	}
	*p = Password(on)
	return nil
}

// SetAliases takes over an app's aliases and redirects, which are among them.
func (d *Deploy) SetAliases(aliases, redirects []string) {
	d.Redirects = slices.Clone(redirects)
	d.Aliases = slices.DeleteFunc(slices.Clone(aliases), func(a string) bool { return slices.Contains(redirects, a) })
}

// empty tells whether nothing is set, so that the table can be left out. An
// empty list is nothing; a pointer to one is a decision.
func (d *Deploy) empty() bool {
	v := reflect.ValueOf(*d)
	for i := range v.NumField() {
		if f := v.Field(i); !f.IsZero() && !(f.Kind() == reflect.Slice && f.Len() == 0) {
			return false
		}
	}
	return true
}

// Settings returns the [deploy] table, an empty one if there is none. p can be
// nil, for a folder without homebase.toml.
func (p *Project) Settings() *Deploy {
	if p == nil || p.Deploy == nil {
		return &Deploy{}
	}
	return p.Deploy
}

var nonShipName = regexp.MustCompile(`[^a-z0-9-]+`)

// ShipAppName is the app name ship derived from a folder, kept so that
// deploys from homebase go to the same app.
func ShipAppName(dir string) string {
	n := strings.Trim(nonShipName.ReplaceAllString(strings.ToLower(filepath.Base(dir)), "-"), "-")
	if len(n) > 42 {
		n = strings.Trim(n[:42], "-")
	}
	if n == "" {
		n = "app"
	}
	return n
}

// shipProject is the old ship.toml: the deploy settings plus the app name.
type shipProject struct {
	Name string `toml:"name"`
	Deploy
}

// LoadProject reads dir/homebase.toml, taking deploy settings from an old
// ship.toml when it has none. It returns nil, nil if there is neither.
func LoadProject(dir string) (*Project, error) {
	p, err := decode[Project](filepath.Join(dir, ProjectFile))
	if err != nil || p != nil && p.Deploy != nil {
		return p, err
	}
	s, err := decode[shipProject](filepath.Join(dir, ShipFile))
	if err != nil || s == nil {
		return p, err
	}
	if p == nil {
		p = &Project{Name: s.Name}
	}
	p.Deploy, p.FromShip = &s.Deploy, true
	if s.Name == "" {
		s.Name = ShipAppName(dir) // what ship deployed it as
	}
	if s.Name != p.Name {
		p.Deploy.Name = s.Name
	}
	return p, nil
}

func decode[T any](path string) (*T, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	v := new(T)
	if _, err := toml.Decode(string(data), v); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return v, nil
}

const projectHeader = `# Settings for homebase: run ` + "`homebase`" + ` here to start the dev server
# (it gets its port in $PORT), ` + "`homebase deploy`" + ` to deploy. https://github.com/semenov/homebase
`

func (p *Project) Save(dir string) error {
	var b bytes.Buffer
	b.WriteString(projectHeader + "\n")
	if p.Deploy != nil && p.Deploy.empty() {
		p.Deploy = nil
	}
	if err := toml.NewEncoder(&b).Encode(p); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ProjectFile), b.Bytes(), 0o644); err != nil {
		return err
	}
	if p.FromShip {
		p.FromShip = false
		if err := os.Remove(filepath.Join(dir, ShipFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// FindProjectDir returns the nearest directory from dir upwards that has a
// homebase.toml (or an old ship.toml), or "".
func FindProjectDir(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		for _, f := range []string{ProjectFile, ShipFile} {
			if _, err := os.Stat(filepath.Join(d, f)); err == nil {
				return d
			}
		}
		if filepath.Dir(d) == d {
			return ""
		}
	}
}
