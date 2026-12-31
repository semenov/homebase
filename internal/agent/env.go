package agent

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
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

// env: shipd env list|set|unset --app X [KEY=VALUE | KEY]...
func cmdEnv(args []string) (any, error) {
	if len(args) == 0 {
		return nil, proto.Errf(proto.CodeUsage, "", "usage: env list|set|unset --app NAME ...")
	}
	op := args[0]
	fs := newFlags("env " + op)
	name := fs.String("app", "", "")
	reveal := fs.Bool("reveal", false, "")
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
		env, err = changeEnv(*name, fs.Args(), nil)
	case "unset":
		env, err = changeEnv(*name, nil, fs.Args())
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

// changeEnv sets KEY=VALUE pairs and removes keys, and returns the env. The app
// may not exist yet: its first deploy finds them.
func changeEnv(app string, set, unset []string) (map[string]string, error) {
	for _, kv := range set {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			return nil, proto.Errf(proto.CodeUsage, "use KEY=VALUE", "invalid assignment %q", kv)
		}
		if strings.ContainsAny(v, "\n\r") {
			return nil, proto.Errf(proto.CodeUsage, "", "value of %s contains a newline, which docker env files do not support", k)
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
