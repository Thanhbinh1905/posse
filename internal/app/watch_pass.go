package app

import (
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/daemon"
)

var watchPassInterval = daemon.Interval

// watchPass asks the daemon for one whole pass, so a caller can wait for a
// pass to finish instead of waiting out the pass interval.
func (s *Service) watchPass(ctx *axi.Context, args []string) error {
	if len(args) != 0 {
		return axi.Usage("_watch-pass does not take arguments")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	if daemon.Running(home) == 0 {
		return cli.Fail("lead_missing", "no Posse daemon is running to serve the pass", "Run `posse up --instructions` to start it, then retry")
	}
	if err := daemon.RequestPass(ctx.Context, home, 5*time.Minute); err != nil {
		return cli.Fail("lead_missing", err.Error(), "Retry once the Posse daemon runs").WithRetry(true)
	}
	return ctx.Print(axi.Object{{Key: "watch_pass", Value: "done"}})
}
