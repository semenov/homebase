// Package agent implements shipd, the small helper homebase installs on the server.
// Every command prints progress to stderr and exactly one proto.Response to stdout.
package agent

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/semenov/homebase/internal/proto"
	"github.com/semenov/homebase/internal/version"
)

const acmeWebroot = "/var/www/ship-acme" // must be readable by the nginx workers

var appNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,40}[a-z0-9])?$`)

func progress(format string, args ...any) {
	fmt.Fprintf(os.Stderr, format+"\n", args...)
}

func Main(args []string) int {
	if len(args) == 0 {
		return reply(nil, proto.Errf(proto.CodeUsage, "", "usage: shipd <command> [flags]"))
	}
	cmd, rest := args[0], args[1:]
	if cmd != "version" {
		dropShares()
	}
	var data any
	var err error
	switch cmd {
	case "version":
		fmt.Println("shipd " + version.Version) // homebase reads it before it replaces shipd
		return 0
	case "setup":
		data, err = cmdSetup(rest)
	case "deploy":
		data, err = cmdDeploy(rest)
	case "build":
		data, err = cmdBuild(rest)
	case "has-image":
		data, err = cmdHasImage(rest)
	case "status":
		data, err = cmdStatus(rest)
	case "list":
		data, err = cmdList(rest)
	case "checks":
		data, err = cmdChecks(rest)
	case "logs":
		// logs streams raw container output, no JSON envelope on success
		if err = cmdLogs(rest); err == nil {
			return 0
		}
	case "releases":
		data, err = cmdReleases(rest)
	case "rollback":
		data, err = cmdRollback(rest)
	case "restart":
		data, err = cmdRestart(rest)
	case "env":
		data, err = cmdEnv(rest)
	case "db":
		if len(rest) > 0 && rest[0] == "shell" {
			if _, err = cmdDB(rest); err == nil {
				return 0
			}
			break
		}
		data, err = cmdDB(rest)
	case "destroy":
		data, err = cmdDestroy(rest)
	case "alias":
		data, err = cmdAlias(rest)
	case "rename":
		data, err = cmdRename(rest)
	case "job":
		if len(rest) > 0 && rest[0] == "logs" {
			if err = jobLogs(rest[1:]); err == nil {
				return 0
			}
			break
		}
		data, err = cmdJob(rest)
	case "run":
		if len(rest) > 0 && rest[0] == "attach" {
			return runAttach(rest[1:]) // all output is the program's
		}
		data, err = cmdRun(rest)
	case "volume":
		if len(rest) > 0 && rest[0] == "send" {
			if err = volumeSend(rest[1:]); err == nil {
				return 0
			}
			break
		}
		data, err = cmdVolume(rest)
	case "backup":
		data, err = cmdBackup(rest)
	case "tunnel", "share":
		err = proto.Errf(proto.CodeUsage, "update homebase on that Mac (brew upgrade homebase)",
			"sharing dev servers from Macs was removed: they run as their user and must not be reachable from the internet")
	default:
		err = proto.Errf(proto.CodeUsage, "", "unknown command %q", cmd)
	}
	return reply(data, err)
}

func reply(data any, err error) int {
	resp := proto.Response{OK: err == nil}
	if err != nil {
		var pe *proto.Error
		if !errors.As(err, &pe) {
			pe = &proto.Error{Code: proto.CodeInternal, Message: err.Error()}
		}
		resp.Error = pe
	} else if data != nil {
		b, _ := json.Marshal(data)
		resp.Data = b
	}
	json.NewEncoder(os.Stdout).Encode(resp)
	if err != nil {
		return 1
	}
	return 0
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return fs
}

func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return proto.Errf(proto.CodeUsage, "", "%s: %v", fs.Name(), err)
	}
	return nil
}

func checkAppName(name string) error {
	if !appNameRe.MatchString(name) {
		return proto.Errf(proto.CodeConfig, "use lowercase letters, digits and dashes (max 42 chars)", "invalid app name %q", name)
	}
	return nil
}
