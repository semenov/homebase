package agent

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/semenov/homebase/internal/proto"
)

func envPath(app string) string { return filepath.Join(appDir(app), "env") }

// lockEnv serializes changes to an app's env, waiting for its turn. It is not
// the app's lock, which a deploy holds for minutes. Who needs both takes the
// app's first.
func lockEnv(app string) (func(), error) {
	return lockFile(filepath.Join(appDir(app), "env.lock"), waitTurn)
}

// ensureEnvFile returns the app's env file for docker, creating an empty one.
func ensureEnvFile(app string) (string, error) {
	if err := os.MkdirAll(appDir(app), 0o700); err != nil {
		return "", err
	}
	f, err := os.OpenFile(envPath(app), os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return "", err
	}
	f.Close()
	return envPath(app), nil
}

// maxVar is how long KEY=VALUE can be: docker reads env files line by line, up
// to 64 KB each, and with a longer one the app could not start any more.
const maxVar = 64<<10 - 2

// env: shipd env list|set|unset|missing --app X [KEY=VALUE | KEY]...
// set --stdin reads the KEY=VALUE pairs from stdin, separated by NUL bytes:
// other processes could see them among the arguments, and sudo logs those.
// missing lists those of the keys that have no value.
func cmdEnv(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: env list|set|unset|missing --app NAME ...")
	}
	op := args[0]
	fs := newFlags("env " + op)
	name := fs.String("app", "", "")
	reveal := fs.Bool("reveal", false, "")
	stdin := fs.Bool("stdin", false, "")
	if err := parse(fs, args[1:]); err != nil {
		return nil, err
	}
	if err := checkAppName(*name); err != nil {
		return nil, err
	}
	var env map[string]string
	var err error
	switch op {
	case "list":
		if env, _, err = readEnv(envPath(*name)); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	case "set":
		set := fs.Args()
		if *stdin {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				return nil, err
			}
			set = strings.Split(string(b), "\x00")
		}
		env, err = changeEnv(*name, set, nil)
	case "unset":
		env, err = changeEnv(*name, nil, fs.Args())
	case "missing":
		missing, err := missingEnv(*name, fs.Args())
		return map[string]any{"app": *name, "missing": missing}, err
	default:
		err = proto.Errf(proto.CodeUsage, "", "unknown env operation %q", op)
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range env {
		if !*reveal {
			v = "***"
		}
		out[k] = v
	}
	return map[string]any{"app": *name, "env": out}, nil
}

// missingEnv returns those of the keys that are not set, or empty.
func missingEnv(app string, keys []string) ([]string, error) {
	env, _, err := readEnv(envPath(app))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	missing := []string{}
	for _, k := range keys {
		if env[k] == "" {
			missing = append(missing, k)
		}
	}
	return missing, nil
}

// changeEnv sets KEY=VALUE pairs and removes keys, and returns the env. The app
// may not exist yet: its first deploy finds them.
func changeEnv(app string, set, unset []string) (map[string]string, error) {
	for _, kv := range set {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			return nil, proto.Errf(proto.CodeUsage, "use KEY=VALUE", "invalid variable name %q", k) // not the value: it may be a secret
		}
		if len(kv) > maxVar {
			return nil, proto.Errf(proto.CodeUsage, "put it into a volume (`homebase volume push`)", "value of %s is too long: docker takes up to 64 KB", k)
		}
		if strings.ContainsAny(v, "\n\r") {
			return nil, proto.Errf(proto.CodeUsage, "", "value of %s contains a newline, which docker env files do not support", k)
		}
		if k == proto.PasswordEnv {
			if err := checkPasswordChange(app, v, false); err != nil {
				return nil, err
			}
		}
	}
	if slices.Contains(unset, proto.PasswordEnv) {
		if err := checkPasswordChange(app, "", true); err != nil {
			return nil, err
		}
	}
	unlock, err := lockEnv(app)
	if err != nil {
		return nil, err
	}
	defer unlock()
	path, err := ensureEnvFile(app)
	if err != nil {
		return nil, err
	}
	env, order, err := readEnv(path)
	if err != nil {
		return nil, err
	}
	for _, kv := range set {
		k, v, _ := strings.Cut(kv, "=")
		if _, ok := env[k]; !ok {
			order = append(order, k)
		}
		env[k] = v
	}
	for _, k := range unset {
		delete(env, k)
	}
	return env, writeEnv(path, env, order)
}

func writeEnv(path string, env map[string]string, order []string) error {
	var b strings.Builder
	for _, k := range order {
		if v, ok := env[k]; ok {
			b.WriteString(k + "=" + v + "\n")
		}
	}
	return writeFileAtomic(path, []byte(b.String()), 0o600)
}

// readEnv returns the variables and the order they are in.
func readEnv(path string) (map[string]string, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	env := map[string]string{}
	var order []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		if _, ok := env[k]; !ok {
			order = append(order, k)
		}
		env[k] = v
	}
	return env, order, sc.Err()
}
