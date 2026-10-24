package cli

import (
	"os"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/launchd"
)

// Older versions published dev servers on this Mac at https://<name>.<dev
// domain> through the user's server ("shares"), with a launch agent keeping a
// reverse SSH tunnel open. homebase no longer exposes anything on this Mac to
// the internet: a dev server runs as the user, with their files and keys, and
// a hole in it or in its runtime would be a hole into the Mac. What should be
// public is deployed (`homebase deploy`) into a container on the server.

// dropTunnel removes the tunnel launch agent of older versions and the
// cloudflared config of even older ones. It is cheap when there is nothing to
// remove, so every command that loads the config runs it.
func dropTunnel() {
	if _, err := os.Stat(launchd.PlistPath(tunnelLabel)); err == nil {
		launchd.Remove(tunnelLabel)
	}
	os.Remove(filepath.Join(filepath.Dir(config.Path()), "cloudflared.yml"))
}

// tunnelCmd is what the tunnel launch agent of older versions runs after an
// update: it has shipd remove the shares from the server, then removes the
// agent, which ends this process.
func tunnelCmd() *cobra.Command {
	c := &cobra.Command{Use: "tunnel", Hidden: true}
	c.AddCommand(&cobra.Command{
		Use:  "run",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfg, err := config.Load(); err == nil && cfg.Remote != nil {
				if r, err := Connect(cfg.Remote.Host); err == nil {
					r.Agent(nil, nil, "list") // shipd drops the shares before any command
				}
			}
			// the plist first: unloading the job kills this process
			os.Remove(launchd.PlistPath(tunnelLabel))
			launchd.Remove(tunnelLabel)
			return nil
		},
	})
	return c
}
