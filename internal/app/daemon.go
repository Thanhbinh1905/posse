package app

import (
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

const idlePassInterval = time.Minute

// daemonProcess is true inside `posse _daemon`.
var daemonProcess bool

// runDaemon is `posse _daemon`: one process per Posse home that runs the
// Watch pass of every Project that is up, and exits once none is.
func (s *Service) runDaemon(ctx *axi.Context, args []string) error {
	if len(args) != 0 {
		return axi.Usage("_daemon does not take arguments")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	lock, err := daemon.Lock(home)
	if err != nil || lock == nil {
		return err
	}
	defer lock.Close()
	daemonProcess = true
	runCtx, stop := signal.NotifyContext(ctx.Context, syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	passCtx := *ctx
	passCtx.Context = runCtx
	logf := func(format string, values ...any) {
		fmt.Fprintf(ctx.ErrOut, time.Now().Format(time.RFC3339)+" "+format+"\n", values...)
	}
	states := map[int64]*watchPassState{}
	startResumed := map[int64]bool{}
	var schemaErr error
	err = daemon.Run(runCtx, home, func(passContext context.Context, requested bool) (bool, error) {
		// A newer posse applied migrations this build lacks: exit non-zero so
		// the unit restarts the daemon on the installed binary.
		if unknown, err := db.UnknownMigrations(passContext); err != nil {
			logf("read applied migrations: %v", err)
		} else if len(unknown) > 0 {
			schemaErr = fmt.Errorf("database has migrations %v unknown to this daemon", unknown)
			stop()
			return false, schemaErr
		}
		projects, err := db.Projects(passContext)
		if err != nil {
			return true, err
		}
		up := false
		for _, project := range projects {
			if !projectUp(project) {
				continue
			}
			if err := db.ApplyActionEvents(passContext, project.ID); err != nil {
				logf("apply action events: %v", err)
			}
			before := time.Now().Add(-2 * time.Minute).UnixMilli()
			if !startResumed[project.ID] {
				before = time.Now().UnixMilli()
			}
			actions, actionErr := db.Actions(passContext, project.ID)
			if actionErr != nil {
				logf("read actions: %v", actionErr)
			}
			if slices.ContainsFunc(actions, func(action store.Action) bool { return action.UpdatedAt <= before && !intentProcessAlive(action) }) {
				cfg, err := config.Load(home, project.Name)
				var snapshot herdr.Snapshot
				if err == nil {
					snapshot, err = s.snapshot(passContext)
				}
				leadStarted := leadAgentStarted(project, snapshot)
				if err == nil {
					err = s.resumeActions(passContext, db, project, cfg, snapshot, true, leadStarted, before)
				}
				if err != nil {
					logf("resume actions: %v", err)
				}
				startResumed[project.ID] = startResumed[project.ID] || err == nil && leadStarted
			} else if actionErr == nil {
				startResumed[project.ID] = true
			}
			state := states[project.ID]
			if state == nil {
				state = &watchPassState{}
				states[project.ID] = state
			}
			if err := s.wakeLead(passContext, db, project, state); err != nil {
				logf("Lead wake failed for %s: %v", project.Name, err)
			}
			if !requested && time.Now().Before(state.nextIdlePass) {
				if needed, err := db.ProjectNeedsPass(passContext, project.ID); err == nil && !needed {
					up = true
					continue
				}
			}
			interval := idlePassInterval
			if cfg, err := config.Load(home, project.Name); err == nil {
				interval = min(interval, parseDurationOr(cfg.Defaults.PRPoll, interval))
			}
			state.nextIdlePass = time.Now().Add(interval)
			served, err := s.watchProjectPass(&passCtx, db, project, state)
			if err != nil {
				logf("Watch pass failed for %s: %v", project.Name, err)
			}
			up = up || served
		}
		return up, nil
	}, logf)
	if !s.stopWatchMaintenance(4 * time.Second) {
		logf("Watch maintenance shutdown timed out; unfinished poll claims will expire")
	}
	return errors.Join(err, schemaErr)
}

// posseExecutable reports whether path is Posse's CLI, so a test binary
// never starts a daemon.
var posseExecutable = func(path string) bool {
	info, err := buildinfo.ReadFile(path)
	return err == nil && info.Path == "github.com/thanhbinh1905/posse/cmd/posse"
}

// startDaemon starts the daemon of this home when a Project is up and no
// daemon runs. A daemon started with no Project up would exit at once.
func (s *Service) startDaemon(ctx context.Context, db *store.DB) error {
	home, err := s.homePath()
	if err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil || !posseExecutable(binary) {
		return err
	}
	if up, err := anyProjectUp(ctx, db); err != nil || !up {
		return err
	}
	return daemon.Start(ctx, home, binary)
}

// startDaemonAfterSetup runs when setup installs, as `posse update` does
// with the new binary, and closes db. It stops the per-Project watch units
// of releases before the daemon, then starts the daemon if a Project is up.
func (s *Service) startDaemonAfterSetup(ctx context.Context, db *store.DB) {
	defer db.Close()
	if home, err := s.homePath(); err == nil {
		sum := sha256.Sum256([]byte(filepath.Clean(home)))
		_ = exec.CommandContext(ctx, "systemctl", "--user", "stop", "posse-watch-"+hex.EncodeToString(sum[:6])+"-*.service").Run()
	}
	if err := s.startDaemon(ctx, db); err != nil {
		fmt.Fprintln(os.Stderr, "The Posse daemon did not start: "+err.Error()+". Run `posse up` in a Project folder.")
	}
}

func anyProjectUp(ctx context.Context, db *store.DB) (bool, error) {
	projects, err := db.Projects(ctx)
	for _, project := range projects {
		if projectUp(project) {
			return true, nil
		}
	}
	return false, err
}

// daemonCheck is the doctor check of the daemon: it must run while a
// Project is up.
func daemonCheck(home string, projects []store.Project) (string, string, string, string) {
	if pid := daemon.Running(home); pid > 0 {
		return "daemon", "ok", fmt.Sprintf("pid=%d unit=%s", pid, daemon.Unit(home)), ""
	}
	for _, project := range projects {
		if projectUp(project) {
			return "daemon", "warn", "not running while Project " + project.Name + " is up", "Run `posse up` in the Project folder"
		}
	}
	return "daemon", "ok", "not running; no Project is up", ""
}

// stopDaemonAfterLastDown stops the daemon once no Project is up, so
// `posse down` of the last Project leaves no posse process behind.
func (s *Service) stopDaemonAfterLastDown(ctx context.Context, db *store.DB, home string) error {
	if up, err := anyProjectUp(ctx, db); err != nil || up {
		return err
	}
	return daemon.Stop(ctx, home)
}

func watchRow(home string, project store.Project) map[string]any {
	switch {
	case project.IsParked() || project.IsDown():
		return map[string]any{"state": "stopped"}
	case project.HerdrWorkspaceID == "":
		return map[string]any{"state": "not_started"}
	}
	if pid := daemon.Running(home); pid > 0 {
		return map[string]any{"state": "running", "pid": pid}
	}
	return map[string]any{"state": "missing"}
}

func watchSummary(home string, project store.Project) string {
	row := watchRow(home, project)
	if pid, ok := row["pid"]; ok {
		return fmt.Sprintf("%s (pid=%v)", row["state"], pid)
	}
	return row["state"].(string)
}
