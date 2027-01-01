package agent

import (
	"errors"
	"os"

	"golang.org/x/crypto/bcrypt"

	"github.com/semenov/homebase/internal/proto"
)

// A site can ask its visitors for a password (`password = true`), which the
// proxy checks. The password is a variable in the app's env, like its other
// secrets; the record and the proxy's config only have its hash. Another
// password takes effect with the next release, e.g. the restart after
// `homebase env set`.

// maxPassword is as much as bcrypt takes.
const maxPassword = 72

// hashPassword brings a.PasswordHash up to date with the app's env. Without a
// password it fails, so that a closed site never becomes an open one.
func hashPassword(cfg *serverConfig, a *proto.App) error {
	env, _, err := readEnv(envPath(a.Name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	pw := env[proto.PasswordEnv]
	if pw == "" {
		return proto.Errf(proto.CodeEnvMissing, "set it with `homebase env set "+proto.PasswordEnv+" --prod`, which asks for the value",
			"the site is closed with a password, but the server has no value for %s", proto.PasswordEnv)
	}
	cost := bcrypt.DefaultCost
	if cfg.proxy() == proxyNginx {
		// nginx hashes the password anew for every request, and nothing else
		// gets done in that worker meanwhile; Caddy remembers the result
		cost = bcrypt.MinCost
	}
	old := []byte(a.PasswordHash)
	if c, err := bcrypt.Cost(old); err == nil && c == cost && bcrypt.CompareHashAndPassword(old, []byte(pw)) == nil {
		return nil // a new hash of the same password would only change the config
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), cost)
	if errors.Is(err, bcrypt.ErrPasswordTooLong) {
		return longPassword()
	}
	a.PasswordHash = string(hash)
	return err
}

func longPassword() error {
	return proto.Errf(proto.CodeUsage, "use a shorter one", "%s can have up to %d bytes", proto.PasswordEnv, maxPassword)
}

// checkPasswordChange refuses a value with which an app whose site is closed
// could not be released any more. gone: the variable is removed.
func checkPasswordChange(app, value string, gone bool) error {
	if len(value) > maxPassword {
		return longPassword()
	}
	if value != "" && !gone {
		return nil
	}
	a, err := loadApp(app)
	if isNotFound(err) || err == nil && a.PasswordHash == "" {
		return nil
	}
	if err != nil {
		return err
	}
	return proto.Errf(proto.CodeConfig, "to open the site, remove `password` from homebase.toml and deploy; then the variable can go",
		"%s closes the site of %s", proto.PasswordEnv, app)
}
