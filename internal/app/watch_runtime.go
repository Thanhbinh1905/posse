package app

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

func watchExecutableAt(path string) (watchExecutableIdentity, bool) {
	if path == "" || !watchExecutableVerifier(path) {
		return watchExecutableIdentity{}, false
	}
	resolved, err := filepath.Abs(path)
	if err != nil {
		return watchExecutableIdentity{}, false
	}
	if canonical, err := filepath.EvalSymlinks(resolved); err == nil {
		resolved = canonical
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return watchExecutableIdentity{}, false
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Ino == 0 {
		return watchExecutableIdentity{}, false
	}
	return watchExecutableIdentity{Path: resolved, Device: uint64(stat.Dev), Inode: stat.Ino, Size: info.Size(), ModifiedAt: info.ModTime().UnixNano()}, true
}

func watchExecutableChanged(spawned, running watchExecutableIdentity) bool {
	if spawned.Device != running.Device || spawned.Inode != running.Inode || spawned.Size != running.Size || spawned.ModifiedAt != running.ModifiedAt {
		return true
	}
	return watchExecutableVersion(spawned.Path) != watchExecutableVersion(running.Path)
}

func watchExecutableVersion(path string) string {
	info, err := buildinfo.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	for _, setting := range info.Settings {
		if setting.Key != "-ldflags" {
			continue
		}
		fields := strings.Fields(setting.Value)
		for index := 0; index < len(fields); index++ {
			value := fields[index]
			if value == "-X" && index+1 < len(fields) {
				index++
				value = fields[index]
			} else {
				value = strings.TrimPrefix(value, "-X")
			}
			key, version, found := strings.Cut(value, "=")
			if found && key == "main.version" && version != "" {
				return version
			}
		}
	}
	return "unknown"
}

func currentWatchExecutable() (watchExecutableIdentity, bool) {
	path, err := os.Executable()
	if err != nil {
		return watchExecutableIdentity{}, false
	}
	path = strings.TrimSuffix(path, " (deleted)")
	return watchExecutableAt(path)
}

func installedWatchExecutable(home string) (watchExecutableIdentity, bool) {
	manifest, found, err := readSetupManifest(filepath.Join(home, setupManifestName))
	if err != nil {
		return watchExecutableIdentity{}, false
	}
	if found && manifest.Binary != "" {
		if identity, ok := watchExecutableAt(manifest.Binary); ok {
			return identity, true
		}
	}
	return currentWatchExecutable()
}

// watchPassState carries one Project's pass memory from one pass to the next.
type watchPassState struct {
	lastFailures  map[string]string
	lastLeadCheck time.Time
	nextIdlePass  time.Time
}

// watchProjectPass runs one Watch pass for project: it reconciles the Project,
// admits queued Tasks, polls its pull requests and, once a minute, checks the
// Lead's Notice receiver. It returns false when the Project is no longer up.
func (s *Service) watchProjectPass(ctx *axi.Context, db *store.DB, project store.Project, state *watchPassState) (bool, error) {
	if state.lastFailures == nil {
		state.lastFailures = map[string]string{}
	}
	fresh, err := db.ProjectByID(ctx.Context, project.ID)
	if err != nil {
		return true, err
	}
	if !projectUp(fresh) || fresh.Root != project.Root {
		return false, nil
	}
	workspaceMissing := true
	if snapshot, err := s.snapshot(ctx.Context); err == nil {
		for _, workspace := range snapshot.Workspaces {
			if workspace.WorkspaceID == fresh.HerdrWorkspaceID {
				workspaceMissing = false
				break
			}
		}
	}
	_, blocked, err := s.prepareProjectWatchObservation(ctx.Context, db, fresh)
	if ctx.Context.Err() != nil {
		return true, ctx.Context.Err()
	}
	trackWatchReconcileBlock(ctx, db, fresh, blocked)
	if observed, readErr := db.ProjectByID(ctx.Context, project.ID); readErr == nil && observed.IsParked() {
		return false, nil
	}
	if err != nil && !errors.Is(err, errRecoveryHeld) && !errors.Is(err, errRecoveryDeferred) && !isHerdrUnavailable(err) {
		fmt.Fprintf(ctx.ErrOut, "Watch reconciliation failed for %s: %v\n", project.Name, err)
		recordWatchFailure(ctx, db, project.ID, state.lastFailures, "reconcile", err)
	}
	err = s.maintainProjectWatch(ctx.Context, db, fresh)
	if ctx.Context.Err() != nil {
		return true, ctx.Context.Err()
	}
	if err != nil {
		fmt.Fprintf(ctx.ErrOut, "Watch maintenance failed for %s: %v\n", project.Name, err)
		recordWatchFailure(ctx, db, project.ID, state.lastFailures, "maintenance", err)
	}
	if !workspaceMissing && time.Since(state.lastLeadCheck) >= time.Minute {
		if err := s.monitorLeadReceiver(ctx.Context, db, fresh); err != nil && !isHerdrUnavailable(err) {
			fmt.Fprintf(ctx.ErrOut, "Lead receiver check failed for %s: %v\n", project.Name, err)
		}
		state.lastLeadCheck = time.Now()
	}
	if !workspaceMissing {
		if err := s.deliverNotices(ctx.Context, db, fresh); err != nil && !isHerdrUnavailable(err) {
			fmt.Fprintf(ctx.ErrOut, "Notice alert delivery failed for %s: %v\n", project.Name, err)
		}
	}
	return true, nil
}

// projectUp reports whether the daemon serves project.
func projectUp(project store.Project) bool {
	return !project.IsDown() && !project.IsParked() && project.HerdrWorkspaceID != ""
}

// runWatchLoop runs foreground Watch passes for one Project until timeout,
// SIGTERM, or the Project stops being up.
func (s *Service) runWatchLoop(ctx *axi.Context, db *store.DB, project store.Project, timeout time.Duration, stopSignals <-chan os.Signal) error {
	defer func() {
		if !s.stopWatchMaintenance(4 * time.Second) {
			fmt.Fprintln(ctx.ErrOut, "Watch maintenance shutdown timed out; unfinished poll claims will expire")
		}
	}()
	deadline := time.Time{}
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	state := &watchPassState{}
	for {
		up, err := s.watchProjectPass(ctx, db, project, state)
		if err != nil {
			return err
		}
		if up {
			fmt.Fprintf(ctx.Out, "Watch poll completed for %s\n", project.Name)
		}
		if !up || !deadline.IsZero() && !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-stopSignals:
			return s.reportWatchStopped(ctx, project)
		case <-ctx.Context.Done():
			return ctx.Context.Err()
		case <-time.After(watchPassInterval):
		}
	}
}

func watchReexecRequested(home string, pid int) bool {
	_, err := os.Stat(watchReexecMarker(home, pid))
	return err == nil
}

func (s *Service) reexecWatchIfUpdated() error {
	home, err := s.homePath()
	if err != nil {
		return err
	}
	marker := watchReexecMarker(home, os.Getpid())
	requested := false
	if _, err := os.Stat(marker); err == nil {
		requested = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	spawned, spawnedOK := currentWatchExecutable()
	running, runningOK := inspectWatchExecutable(os.Getpid())
	if spawnedOK && runningOK && watchExecutableChanged(spawned, running) {
		requested = true
	}
	if !requested {
		return nil
	}
	if !spawnedOK {
		return fmt.Errorf("cannot verify the spawned Posse executable")
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	args := watchReexecArguments(os.Args)
	if len(args) == 0 {
		args = []string{spawned.Path}
	} else {
		args[0] = spawned.Path
	}
	execProcess := syscall.Exec
	if s.reexecUpdate != nil {
		execProcess = s.reexecUpdate
	}
	if err := execProcess(spawned.Path, args, os.Environ()); err != nil {
		return fmt.Errorf("re-exec updated Watch: %w", err)
	}
	return errors.New("watch re-exec returned unexpectedly")
}

func watchReexecArguments(original []string) []string {
	args := make([]string, 0, len(original))
	for index := 0; index < len(original); index++ {
		arg := original[index]
		if arg == "--ack" || arg == "--requeue" {
			if index+1 < len(original) {
				index++
			}
			continue
		}
		if strings.HasPrefix(arg, "--ack=") || strings.HasPrefix(arg, "--requeue=") {
			continue
		}
		args = append(args, arg)
	}
	return args
}

func watchReexecMarker(home string, pid int) string {
	return filepath.Join(home, "watch-reexec", strconv.Itoa(pid))
}

func sameWatchExecutableIdentity(left, right watchExecutableIdentity) bool {
	return left.Device == right.Device && left.Inode != 0 && left.Inode == right.Inode
}

func requestWatchReexec(home string, processes []watchProcess) error {
	installed, installedOK := installedWatchExecutable(home)
	return requestWatchReexecForIdentity(home, processes, installed, installedOK)
}

func requestWatchReexecForIdentity(home string, processes []watchProcess, installed watchExecutableIdentity, installedOK bool) error {
	if len(processes) == 0 {
		return nil
	}
	directory := filepath.Join(home, "watch-reexec")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	var failures []error
	for _, process := range processes {
		if !watchPIDRunning(process.PID) {
			continue
		}
		current, currentOK := inspectWatchExecutable(process.PID)
		if !currentOK {
			failures = append(failures, fmt.Errorf("cannot inspect Watch PID %d after update", process.PID))
			continue
		}
		if installedOK && sameWatchExecutableIdentity(current, installed) {
			continue // The process already re-execed while the update was installing.
		}
		if process.Executable.Inode == 0 || !sameWatchExecutableIdentity(current, process.Executable) {
			failures = append(failures, fmt.Errorf("refusing to request re-exec for Watch PID %d with a changed executable identity", process.PID))
			continue
		}
		marker := watchReexecMarker(home, process.PID)
		if err := os.WriteFile(marker, []byte("update\n"), 0o600); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
