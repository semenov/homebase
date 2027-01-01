package cli

import (
	"strings"

	"github.com/spf13/cobra"

	"github.com/semenov/homebase/internal/config"
	"github.com/semenov/homebase/internal/proto"
)

func checksCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "checks",
		Short: "What a monitoring system should watch: addresses of all apps, timers of jobs and backups",
		Long: `homebase sends no alerts. This is the list for a monitoring system that does: an address
for every deployed app, made from its domains and its health check, and the systemd
timers of its jobs and of the nightly backups. New apps are in it as soon as they are deployed.

A monitoring agent on the server gets the same list without homebase, as root:

  shipd checks

It prints {"ok":true,"data":{"checks":[...],"timers":[...]}} and only reads, so it can be
asked every minute. ` + "`homebase docs`" + ` describes the fields.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			host, err := resolveServer(cfg, &config.Deploy{})
			if err != nil {
				return err
			}
			r, err := Connect(host)
			if err != nil {
				return err
			}
			var c proto.Checks
			if err := r.Agent(nil, &c, "checks"); err != nil {
				return err
			}
			emit(c, func(u *UI) { checkLines(u, host, &c) })
			return nil
		},
	}
}

func checkLines(u *UI, host string, c *proto.Checks) {
	width := 0
	for _, k := range c.Checks {
		width = max(width, len(k.App))
	}
	u.Head("ADDRESSES  " + u.p.dim("on "+host))
	for _, k := range c.Checks {
		note := ""
		if k.Type != "http" {
			note = "  " + k.Type
		}
		if k.From == proto.FromServer {
			note += "  only from the server"
		}
		u.Line("    " + k.App + strings.Repeat(" ", width-len(k.App)) + "  " + u.p.blue(k.Target) + u.p.dim(note))
	}
	if len(c.Checks) == 0 {
		u.Line("    " + u.p.dim("none: no app is deployed"))
	}
	u.Head("TIMERS  " + u.p.dim("the service of the same name fails when a run does"))
	for _, t := range c.Timers {
		u.Line("    " + t.Timer)
	}
	if len(c.Timers) == 0 {
		u.Line("    " + u.p.dim("none: no jobs or nightly backups"))
	}
}
