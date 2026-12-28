package app

import (
	"cmp"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

const idlePassInterval = time.Minute

// passWait is how long one Project's pass can hold back the others. A longer
// one, such as a Teardown that takes minutes, continues beside them.
const passWait = 30 * time.Second

// daemonProcess is true inside `posse _daemon`.
var daemonProcess bool
var executablePath, _ = os.Executable()
var executableChanged = watchFile(executablePath)

func watchFile(path string) func() bool {
	original, _ := os.Stat(path)
	if path == executablePath && runtime.GOOS == "linux" {
		original, _ = os.Stat("/proc/self/exe")
	}
	return func() bool {
		current, err := os.Stat(path)
		return err != nil || !os.SameFile(original, current)
	}
}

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
	// A stop recorded in this boot is over; one from an earlier boot still tells
	// recoverWorkers how that boot ended.
	cleanStop := filepath.Join(home, cleanStopFile)
	if stopped, _ := os.ReadFile(cleanStop); string(stopped) == store.BootID() {
		_ = os.Remove(cleanStop)
	}
	runCtx, stop := signal.NotifyContext(ctx.Context, syscall.SIGTERM, syscall.SIGINT)
	db, _, err := s.openDB()
	if err != nil {
		stop()
		return err
	}
	defer db.Close()
	if err := s.migrateGreenhouseMirrorHooks(runCtx, home, db); err != nil {
		stop()
		return err
	}
	passCtx := *ctx
	passCtx.Context = runCtx
	logf := func(format string, values ...any) {
		fmt.Fprintf(ctx.ErrOut, time.Now().Format(time.RFC3339)+" "+format+"\n", values...)
	}
	if compactCtx, started := s.beginMaintenanceContext("compact", runCtx); started {
		go func() {
			defer s.endMaintenance("compact")
			err := store.ErrBusy
			for store.IsBusy(err) && compactCtx.Err() == nil {
				if err = db.DropUnreadPayloads(compactCtx); err == nil {
					err = db.Compact(compactCtx)
				}
			}
			if err != nil && compactCtx.Err() == nil {
				logf("compact database: %v", err)
			}
		}()
	}
	updateRefreshDone := make(chan struct{})
	go func() {
		defer close(updateRefreshDone)
		ticker := time.NewTicker(time.Hour)
		defer ticker.Stop()
		for {
			if err := s.refreshUpdateCache(runCtx); err != nil {
				logf("check for Posse update: %v", err)
			}
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	states := map[int64]*watchPassState{}
	var passes sync.WaitGroup
	databaseChanged := watchFile(db.Path)
	changed := func() bool { return executableChanged() || databaseChanged() }
	err = daemon.Run(runCtx, home, changed, func(passContext context.Context, requested bool) (bool, error) {
		projects, err := db.Projects(passContext)
		if err != nil {
			return true, err
		}
		up := false
		for _, project := range projects {
			state := cmp.Or(states[project.ID], &watchPassState{})
			states[project.ID] = state
			if !state.running.TryLock() {
				up = true
				continue
			}
			if !projectUp(project) {
				state.running.Unlock()
				continue
			}
			up = true
			done := make(chan struct{})
			passes.Go(func() {
				defer close(done)
				defer state.running.Unlock()
				if err := db.ApplyActionEvents(passContext, project.ID); err != nil {
					logf("apply action events: %v", err)
				}
				before := time.Now().Add(-2 * time.Minute).UnixMilli()
				if !state.startResumed {
					before = time.Now().UnixMilli()
				}
				actions, actionErr := db.Actions(passContext, project.ID)
				if actionErr != nil {
					logf("read actions: %v", actionErr)
				}
				if slices.ContainsFunc(actions, func(action store.Action) bool { return action.UpdatedAt <= before && !action.OwnerAlive() }) {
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
					state.startResumed = state.startResumed || err == nil && leadStarted
				} else if actionErr == nil {
					state.startResumed = true
				}
				if err := s.continueFailedTurns(passContext, db, project); err != nil {
					logf("continue failed turns: %v", err)
				}
				err := s.wakeLead(passContext, db, project, state)
				if failure := fmt.Sprint(err); failure != state.wakeFailure {
					if state.wakeFailure = failure; err != nil {
						logf("Lead wake failed for %s: %v", project.Name, err)
					}
				}
				if !requested && time.Now().Before(state.nextIdlePass) {
					if needed, err := db.ProjectNeedsPass(passContext, project.ID); err == nil && !needed {
						return
					}
				}
				interval := idlePassInterval
				if cfg, err := config.Load(home, project.Name); err == nil {
					interval = min(interval, parseDurationOr(cfg.Defaults.PRPoll, interval))
				}
				state.nextIdlePass = time.Now().Add(interval)
				if _, err := s.watchProjectPass(&passCtx, db, project, state); err != nil {
					logf("Watch pass failed for %s: %v", project.Name, err)
				}
			})
			select {
			case <-done:
			case <-time.After(passWait):
			}
		}
		return up, nil
	}, logf)
	if err == nil {
		if stopErr := os.WriteFile(cleanStop, []byte(store.BootID()), 0o600); stopErr != nil {
			logf("record the clean stop: %v", stopErr)
		}
	}
	passes.Wait()
	stop()
	<-updateRefreshDone
	if !s.stopWatchMaintenance(4 * time.Second) {
		logf("Watch maintenance shutdown timed out")
	}
	s.clearSyncLockSkips()
	return err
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
	if up, err := anyProjectUp(ctx, db); err != nil || !up || !posseExecutable(executablePath) {
		return err
	}
	return daemon.Start(ctx, home, executablePath)
}

// startDaemonForHerdr is the startup hook of the Herdr plugin. Every Herdr
// session of the User runs it, so only one that holds a Lead pane counts.
func (s *Service) startDaemonForHerdr(ctx context.Context, db *store.DB) error {
	projects, err := db.Projects(ctx)
	if err != nil || !slices.ContainsFunc(projects, projectUp) {
		return err
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil || !slices.ContainsFunc(projects, func(project store.Project) bool { return projectUp(project) && holdsLeadPane(snapshot, project) }) {
		return err
	}
	return s.startDaemon(ctx, db)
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
