package cli

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/proto"
)

func withStdin(t *testing.T, text string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stdin")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

func TestEnvValues(t *testing.T) {
	defer func(p bool) { flagProd = p }(flagProd)
	dir := t.TempDir()
	file := func(name, text string) string {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(text), 0o600)
		return p
	}
	token, crlf := file("token", "s=3cret\n"), file("crlf", " a b \r\n")
	empty, binary := file("empty", "\n"), file("binary", "a\x00b")
	for _, c := range []struct {
		name        string
		dev         bool // without --prod
		args, files []string
		stdin       string
		want        []string // nil: a usage error
	}{
		{name: "pairs are left as they are", args: []string{"A=1", "B=", "C=@x\n"}, want: []string{"A=1", "B=", "C=@x\n"}},
		{name: "and for the dev server", dev: true, args: []string{"A=1", "B="}, want: []string{"A=1", "B="}},
		{name: "files", args: []string{"A=1"}, files: []string{"T=" + token, "W=" + crlf}, want: []string{"A=1", "T=s=3cret", "W= a b "}},
		{name: "stdin", args: []string{"T"}, stdin: "s3cret\n", want: []string{"T=s3cret"}},
		{name: "stdin as a file", files: []string{"T=-", "U=" + token}, stdin: "s3cret", want: []string{"U=s=3cret", "T=s3cret"}},
		{name: "nothing"},
		{name: "two from stdin", args: []string{"A", "B"}, stdin: "x"},
		{name: "empty stdin", args: []string{"A"}},
		{name: "empty file", files: []string{"A=" + empty}},
		{name: "binary file", files: []string{"A=" + binary}},
		{name: "no such file", files: []string{"A=" + token + "x"}},
		{name: "no path", files: []string{"A="}},
		{name: "no key", files: []string{token}},
		{name: "a file for the dev server", dev: true, files: []string{"A=" + token}},
		{name: "stdin for the dev server", dev: true, args: []string{"A"}, stdin: "x"},
	} {
		t.Run(c.name, func(t *testing.T) {
			withStdin(t, c.stdin)
			flagProd = !c.dev
			got, err := envValues(c.args, c.files)
			if c.want == nil {
				var e *Error
				if !errors.As(err, &e) || e.Code != CodeUsage || strings.Contains(e.Message+e.Hint, "s=3cret") {
					t.Fatalf("got %q, %#v", got, err)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, c.want) {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestRequiredEnvNames(t *testing.T) {
	for _, bad := range []string{"", "A B", "KEY=s3cret", "-x", "PORT", "DATA_DIR"} {
		err := checkDeploy(&config.Deploy{RequiredEnv: []string{"OK", bad}}, "")
		var e *Error
		if !errors.As(err, &e) || e.Code != CodeConfig || strings.Contains(e.Message, "s3cret") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if err := checkDeploy(&config.Deploy{RequiredEnv: []string{"API_KEY", "DATABASE_URL"}}, ""); err != nil {
		t.Error(err)
	}
}

func TestMissingEnvError(t *testing.T) {
	defer func(a, s string) { flagApp, flagServer = a, s }(flagApp, flagServer)
	flagApp, flagServer = "", ""
	if err := missingEnvError(nil); err != nil {
		t.Error(err)
	}
	hint := func(missing ...string) string {
		var e *Error
		if err := missingEnvError(missing); !errors.As(err, &e) || e.Code != proto.CodeEnvMissing || !strings.Contains(e.Message, strings.Join(missing, ", ")) {
			t.Fatalf("%v: %v", missing, err)
		}
		return e.Hint
	}
	if h := hint("A"); !strings.Contains(h, "`homebase env set A --prod`") {
		t.Error(h)
	}
	if h := hint("DATABASE_URL"); !strings.Contains(h, "`homebase db add`") || strings.Contains(h, "env set") {
		t.Error(h)
	}
	if h := hint("SITE_PASSWORD"); !strings.Contains(h, "`homebase env set SITE_PASSWORD --prod`") || !strings.Contains(h, "log in as guest") {
		t.Error(h)
	}
	if err := missingEnvError([]string{"A", "SITE_PASSWORD"}); !strings.Contains(err.Error(), "(required_env and password in homebase.toml)") {
		t.Error(err)
	}
	flagApp, flagServer = "staging", "root@x" // the commands must be for the same app
	if h := hint("A", "B", "DATABASE_URL"); !strings.Contains(h, "`homebase env set --from-file A=PATH --from-file B=PATH --prod -a staging -s root@x`") ||
		!strings.Contains(h, "`homebase db add -a staging -s root@x`") {
		t.Error(h)
	}
}

// The values must not be in the ssh command, which `ps` and the server's log of
// sudo show. And without required_env a deploy asks the server nothing.
func TestSecretsStayOutOfCommands(t *testing.T) {
	dir := t.TempDir()
	log, in := filepath.Join(dir, "log"), filepath.Join(dir, "in")
	fakeCommands(t, map[string]string{"ssh": `for a; do :; done
echo "$a" >> ` + log + `
case "$a" in
*"env set"*) cat > ` + in + `; echo '{"ok":true,"data":{"app":"web","env":{}}}';;
*"env missing"*) echo '{"ok":true,"data":{"missing":["B"]}}';;
esac`})
	r := &Remote{Target: "test"}
	if err := setProdEnv(r, "web", []string{"A=s3cret", "B=2"}, nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(in); string(b) != "A=s3cret\x00B=2" {
		t.Errorf("stdin: %q", b)
	}
	b, _ := os.ReadFile(log)
	if len(b) == 0 || strings.Contains(string(b), "s3cret") {
		t.Errorf("command: %q", b)
	}
	os.Remove(log)
	if err := checkRequiredEnv(r, "web", nil); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("asked the server")
	}
	if err := checkRequiredEnv(r, "web", []string{"A", "B"}); err == nil || !strings.Contains(err.Error(), "no value for B") {
		t.Errorf("%v", err)
	}
}

func TestAliasesOrRedirects(t *testing.T) {
	no := false
	for _, bad := range []*config.Deploy{
		{Aliases: []string{"Old.com"}, Redirects: []string{"old.com"}},
		{Redirects: []string{"old.com"}, Public: &no},
		{Password: true, Public: &no},
	} {
		var e *Error
		if err := checkDeploy(bad, ""); !errors.As(err, &e) || e.Code != CodeConfig {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	if err := checkDeploy(&config.Deploy{Aliases: []string{"api.com"}, Redirects: []string{"old.com"}, Password: true}, ""); err != nil {
		t.Error(err)
	}
}
