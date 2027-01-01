package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/proto"
)

// The README is the introduction, docs.md the complete guide (`homebase docs`).
// These tests keep both in step with the program.

const readmePath = "../../README.md"

func readDoc(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func visibleCommands(c *cobra.Command) (out []*cobra.Command) {
	for _, s := range c.Commands() {
		if !s.Hidden {
			out = append(append(out, s), visibleCommands(s)...)
		}
	}
	return out
}

func TestGuideIsComplete(t *testing.T) {
	// names as in "add|info", "[ls|restore]", "alias rm"
	word := func(s string) bool {
		return regexp.MustCompile(`(^|[^\w-])` + regexp.QuoteMeta(s) + `($|[^\w-])`).MatchString(guide)
	}
	for _, c := range visibleCommands(newRoot()) {
		if top := c; top.Parent().Parent() == nil && top.Name() != "start" && !strings.Contains(guide, "homebase "+top.Name()) {
			t.Errorf("docs.md doesn't mention `homebase %s`", top.Name())
		} else if !word(c.Name()) {
			t.Errorf("docs.md doesn't mention `%s`", c.CommandPath())
		}
		c.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
			if f.Hidden || f.Name == "help" {
				return
			}
			if !strings.Contains(guide, "--"+f.Name) && (f.Shorthand == "" || !strings.Contains(guide, "-"+f.Shorthand+" ")) {
				t.Errorf("docs.md doesn't mention --%s of `%s`", f.Name, c.CommandPath())
			}
		})
	}
	_, settings, _ := strings.Cut(guide, "\n## homebase.toml\n")
	settings, _, _ = strings.Cut(settings, "\n## ")
	jobs := section(guide, "Scheduled jobs")
	for _, v := range []struct {
		of   any
		text string
	}{{config.Project{}, settings}, {config.Deploy{}, settings}, {proto.Job{}, jobs}} {
		typ := reflect.TypeOf(v.of)
		for i := range typ.NumField() {
			key, _, _ := strings.Cut(typ.Field(i).Tag.Get("toml"), ",")
			if key == "" || key == "-" {
				continue
			}
			if !regexp.MustCompile(`(?m)^ +(` + key + ` = |\[+(deploy\.)?` + key + `\])`).MatchString(v.text) {
				t.Errorf("docs.md doesn't show the setting %s of %s", key, typ)
			}
		}
	}
}

func section(doc, title string) string {
	_, s, _ := strings.Cut(doc, "\n## "+title+"\n")
	s, _, _ = strings.Cut(s, "\n## ")
	return s
}

// Every `homebase ...` line in a shell example must be a command that exists,
// with flags it has.
func TestReadmeCommands(t *testing.T) {
	n := 0
	for _, block := range regexp.MustCompile("(?s)```sh\n(.*?)```").FindAllStringSubmatch(readDoc(t, readmePath), -1) {
		for _, line := range strings.Split(block[1], "\n") {
			line, _, _ = strings.Cut(line, " #")
			args := strings.Fields(line)
			if len(args) == 0 || args[0] != "homebase" {
				continue
			}
			n++
			c, rest, err := newRoot().Find(args[1:])
			if err != nil {
				t.Errorf("%s: %v", line, err)
				continue
			}
			if c.Parent() == nil {
				continue // homebase --start '...': quotes, not for Fields
			}
			if c.HasSubCommands() && len(rest) > 0 && !strings.HasPrefix(rest[0], "-") {
				t.Errorf("%s: %s has no %s", line, c.CommandPath(), rest[0])
				continue
			}
			if err := c.ParseFlags(rest); err != nil {
				t.Errorf("%s: %v", line, err)
			} else if err := c.ValidateArgs(c.Flags().Args()); err != nil {
				t.Errorf("%s: %v", line, err)
			}
		}
	}
	if n < 20 {
		t.Errorf("found only %d commands in the README", n)
	}
	flagApp, flagProd = "", false
}

func TestReadmeSettings(t *testing.T) {
	for _, block := range regexp.MustCompile("(?s)```toml\n(.*?)```").FindAllStringSubmatch(readDoc(t, readmePath), -1) {
		var p config.Project
		md, err := toml.Decode(block[1], &p)
		if err != nil {
			t.Errorf("%v in\n%s", err, block[1])
			continue
		}
		if keys := md.Undecoded(); len(keys) > 0 {
			t.Errorf("unknown settings %v in\n%s", keys, block[1])
		}
		if err := checkDeploy(p.Settings(), ""); err != nil {
			t.Errorf("%v in\n%s", err, block[1])
		}
	}
}

func TestDocLinks(t *testing.T) {
	code := regexp.MustCompile("(?s)```.*?```")
	anchors := func(doc string) map[string]bool {
		out := map[string]bool{}
		for _, h := range regexp.MustCompile(`(?m)^#+ (.+)$`).FindAllStringSubmatch(code.ReplaceAllString(doc, ""), -1) {
			a := regexp.MustCompile(`[^\p{L}\p{N} _-]`).ReplaceAllString(strings.ToLower(h[1]), "")
			out[strings.ReplaceAll(a, " ", "-")] = true
		}
		return out
	}
	readme := readDoc(t, readmePath)
	for _, m := range regexp.MustCompile(`(?:\]\(|src=")([^)"]+)`).FindAllStringSubmatch(readme, -1) {
		file, anchor, _ := strings.Cut(m[1], "#")
		if strings.Contains(file, "://") {
			continue
		}
		doc := readme
		if file != "" {
			doc = readDoc(t, filepath.Join(filepath.Dir(readmePath), file))
		}
		if anchor != "" && !anchors(doc)[anchor] {
			t.Errorf("the README links to %s, which isn't there", m[1])
		}
	}
	// GitHub drops <name> outside of code as an unknown HTML tag
	for _, p := range strings.Split(guide, "\n\n") {
		if strings.HasPrefix(p, "    ") {
			continue
		}
		if m := regexp.MustCompile(`<[a-z][^>]*>`).FindString(regexp.MustCompile("`[^`]*`").ReplaceAllString(p, "")); m != "" {
			t.Errorf("put %s in docs.md into backticks, GitHub doesn't show it otherwise:\n%s", m, p)
		}
	}
}
