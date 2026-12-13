package app

import (
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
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
		return axi.Failure("daemon_not_running", "no Posse daemon is running to serve the pass", false, "Run `posse up` to start it, then retry")
	}
	if err := daemon.RequestPass(ctx.Context, home, 5*time.Minute); err != nil {
		return axi.Failure("watch_pass_failed", err.Error(), true, "Retry once the Posse daemon runs")
	}
	return ctx.Print(axi.Object{{Key: "watch_pass", Value: "done"}})
}
