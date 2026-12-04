package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"debug/buildinfo"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

const (
	watchRuntimeProjectEnv = "POSSE_WATCH_PROJECT_ID"
	watchRuntimeTokenEnv   = "POSSE_WATCH_TOKEN"
	watchRuntimeStartedEnv = "POSSE_WATCH_STARTED_AT"
)

var watchStartupGracePeriod = 5 * time.Second
var watchRuntimeHeartbeatInterval = watchRuntimeTestDuration("POSSE_TEST_WATCH_RUNTIME_HEARTBEAT_INTERVAL", 5*time.Second)
var watchRuntimeStaleAfter = watchRuntimeTestDuration("POSSE_TEST_WATCH_RUNTIME_STALE_AFTER", time.Minute)
var watchRuntimeLogMaxBytes int64 = 1 << 20

const watchRuntimeRepairBudget = 2 * time.Second

func watchRuntimeTestDuration(name string, fallback time.Duration) time.Duration {
	if os.Getenv("POSSE_TEST_HERDR") == "1" {
		if duration, err := time.ParseDuration(os.Getenv(name)); err == nil && duration > 0 {
			return duration
		}
	}
	return fallback
}

func watchRuntimeLogPath(home string, project store.Project) string {
	return filepath.Join(home, "projects", project.Name, "watch.log")
}

func rotateWatchRuntimeLog(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("watch log is not a regular file")
	}
	if info.Size() < watchRuntimeLogMaxBytes {
		return nil
	}
	backup := path + ".1"
	if err := os.Remove(backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.Rename(path, backup)
}

type watchRuntimeLogWriter struct {
	mu     sync.Mutex
	path   string
	file   *os.File
	size   int64
	closed bool
}

func openWatchRuntimeLog(path string) (*watchRuntimeLogWriter, error) {
	if err := rotateWatchRuntimeLog(path); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	return &watchRuntimeLogWriter{path: path, file: file, size: info.Size()}, nil
}

func (writer *watchRuntimeLogWriter) rotateLocked() error {
	if err := writer.file.Close(); err != nil {
		return err
	}
	if err := rotateWatchRuntimeLog(writer.path); err != nil {
		return err
	}
	file, err := os.OpenFile(writer.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	writer.file, writer.size = file, 0
	return nil
}

func (writer *watchRuntimeLogWriter) Write(data []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.closed {
		return 0, os.ErrClosed
	}
	limit := watchRuntimeLogMaxBytes
	if limit < 1 {
		limit = 1
	}
	written := 0
	for len(data) > 0 {
		if writer.size >= limit {
			if err := writer.rotateLocked(); err != nil {
				return written, err
			}
		}
		count := int64(len(data))
		if room := limit - writer.size; count > room {
			count = room
		}
		n, err := writer.file.Write(data[:int(count)])
		written += n
		writer.size += int64(n)
		data = data[n:]
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
	}
	return written, nil
}

// timestampedLines starts each line with the local time, so watch.log shows
// when each failure happened.
type timestampedLines struct {
	mu      sync.Mutex
	out     io.Writer
	midLine bool
}

func (writer *timestampedLines) Write(data []byte) (int, error) {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	var stamped bytes.Buffer
	for _, line := range bytes.SplitAfter(data, []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if !writer.midLine {
			stamped.WriteString(time.Now().Format(time.RFC3339) + " ")
		}
		stamped.Write(line)
		writer.midLine = line[len(line)-1] != '\n'
	}
	if _, err := writer.out.Write(stamped.Bytes()); err != nil {
		return 0, err
	}
	return len(data), nil
}

// HiddenWatchOutput timestamps what a hidden Project watch prints before it
// opens watch.log itself; its stdout and stderr are that log.
func HiddenWatchOutput(args []string) (io.Writer, io.Writer, bool) {
	if os.Getenv(watchRuntimeTokenEnv) == "" || os.Getenv(watchRuntimeProjectEnv) == "" || len(args) == 0 || args[0] != "watch" || !containsArgument(args, "--poll-only") {
		return nil, nil, false
	}
	return &timestampedLines{out: os.Stdout}, &timestampedLines{out: os.Stderr}, true
}

func (writer *watchRuntimeLogWriter) Close() error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	if writer.closed {
		return nil
	}
	writer.closed = true
	return writer.file.Close()
}

var startWatchProcess = func(command *exec.Cmd) error {
	if err := command.Start(); err != nil {
		return err
	}
	go func() { _ = command.Wait() }()
	return nil
}

func watchRuntimeLockPath(home string, project store.Project) string {
	return filepath.Join(home, "projects", project.Name, "watch.lock")
}

func watchRuntimeFailureSummary(project store.Project, reason string) string {
	return fmt.Sprintf("Watch runtime for %s is unhealthy (%s); recovery was attempted", project.Name, reason)
}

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

func watchExecutableChangedFromRuntime(spawned watchExecutableIdentity, watch *store.WatchRuntime) bool {
	return spawned.Device != watch.ExecutableDevice || spawned.Inode != watch.ExecutableInode ||
		spawned.Size != watch.ExecutableSize || spawned.ModifiedAt != watch.ExecutableModifiedAt ||
		watchExecutableVersion(spawned.Path) != watch.ExecutableVersion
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

func watchReexecExecutable(home string, watch *store.WatchRuntime) (watchExecutableIdentity, bool) {
	if watch != nil && watch.ExecutablePath != "" {
		return watchExecutableAt(watch.ExecutablePath)
	}
	return currentWatchExecutable()
}

func watchProcessMatchesWatch(process watchProcess, projectID int64, watch store.WatchRuntime) bool {
	return process.PID == watch.PID && process.WatchProjectID == projectID && process.WatchToken == watch.Token && process.WatchStartedAt == watch.StartedAt
}

func watchRuntimeProcessHealthy(home string, projectID int64, state store.WatchRuntime) bool {
	if state.PID < 1 || state.Token == "" || state.StartedAt < 1 || state.HeartbeatAt < 1 || time.Since(time.UnixMilli(state.HeartbeatAt)) > watchRuntimeStaleAfter {
		return false
	}
	process, ok := inspectWatchProcess(home, state.PID)
	if !ok || !process.PollOnly || !watchPIDRunning(state.PID) || !watchProcessMatchesWatch(process, projectID, state) {
		return false
	}
	return process.Executable.Device == state.ExecutableDevice && process.Executable.Inode == state.ExecutableInode
}

func (s *Service) ensureWatchRuntime(ctx context.Context, db *store.DB, home string, project store.Project) error {
	if project.IsDown() || project.IsParked() || project.HerdrWorkspaceID == "" || os.Getenv(watchRuntimeTokenEnv) != "" {
		return nil
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	if !watchExecutableVerifier(binary) {
		return nil
	}
	lockPath := watchRuntimeLockPath(home, project)
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return fmt.Errorf("create Watch state directory: %w", err)
	}
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open Watch lock: %w", err)
	}
	defer lock.Close()
	if err := lockWatchRuntime(ctx, lock); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	fresh, err := db.ProjectByID(ctx, project.ID)
	if err != nil {
		return err
	}
	if fresh.IsDown() || fresh.IsParked() || fresh.HerdrWorkspaceID == "" {
		return nil
	}
	project = fresh
	state, err := db.WatchRuntime(ctx, project.ID)
	if err != nil {
		return err
	}
	processes, err := systemWatchProcesses(home)
	if err != nil {
		return err
	}
	if err := s.reapLeakedPollOnlyWatches(ctx, home, project, processes); err != nil {
		return err
	}
	if leaked := leakedPollOnlyWatchesForProject(processes, project); len(leaked) > 0 {
		processes, err = systemWatchProcesses(home)
		if err != nil {
			return err
		}
	}
	// Only a complete private binding identifies a supervised Watch. Bounded
	// foreground `watch --poll-only` commands are user waits and remain alone;
	// an unbound indefinite process from this Project is a leaked old poller and
	// is reaped above before it can compete for the shared store.
	projectProcesses := supervisedWatchProcessesForProject(processes, project)

	var stored *watchProcess
	if state.PID > 0 {
		for index := range projectProcesses {
			process := &projectProcesses[index]
			if watchProcessMatchesWatch(*process, project.ID, state) && watchPIDRunning(process.PID) {
				stored = process
				break
			}
		}
	}
	if stored != nil && time.Since(time.UnixMilli(state.HeartbeatAt)) > watchRuntimeStaleAfter {
		// A wall-clock heartbeat can look old immediately after suspend. Give a
		// live process time to publish fresh progress before declaring it stale.
		refreshed, err := waitForWatchRuntimeHeartbeat(ctx, db, project.ID, state)
		if err != nil {
			return err
		}
		if refreshed {
			state, err = db.WatchRuntime(ctx, project.ID)
			if err != nil {
				return err
			}
		}
	}
	if stored != nil && time.Since(time.UnixMilli(state.HeartbeatAt)) <= watchRuntimeStaleAfter {
		return stopDuplicateWatchRuntimes(ctx, home, projectProcesses, stored.PID)
	}

	if state.PID > 0 {
		reason := "stale heartbeat"
		var failureErr error
		if stored != nil {
			raised, err := db.RaiseWatchRuntimeFailure(ctx, project.ID, state.Token, watchRuntimeFailureSummary(project, reason), currentTime())
			failureErr = err
			if err != nil && !raised {
				return err
			}
			if err := stopStoredWatchRuntime(ctx, home, *stored); err != nil {
				return fmt.Errorf("stop stale Project Watch: %w", err)
			}
		} else if state.HeartbeatAt > 0 && time.Since(time.UnixMilli(state.HeartbeatAt)) > time.Minute {
			reason = "watch process stopped without a heartbeat for more than one minute"
			raised, err := db.RaiseWatchRuntimeFailure(ctx, project.ID, state.Token, watchRuntimeFailureSummary(project, reason), currentTime())
			failureErr = err
			if err != nil && !raised {
				return err
			}
		}
		if err := db.ClearWatchRuntime(ctx, project.ID, state.PID, state.Token); err != nil {
			return err
		}
		if failureErr != nil {
			return failureErr
		}
	}

	// Adopt a live orphan if a parent exited between Start and persisting its
	// PID. Only the process's private Project id and random token identify it.
	for _, process := range projectProcesses {
		if process.WatchToken == "" && watchPIDRunning(process.PID) {
			if err := stopStoredWatchRuntime(ctx, home, process); err != nil {
				return fmt.Errorf("stop legacy Project Watch: %w", err)
			}
		}
	}
	for _, candidate := range projectProcesses {
		if candidate.WatchToken == "" || candidate.PID < 1 || !watchPIDRunning(candidate.PID) {
			continue
		}
		startedAt := candidate.WatchStartedAt
		if startedAt == 0 {
			startedAt = currentTime()
		}
		identity := candidate.Executable
		record := store.WatchRuntime{
			PID: candidate.PID, Token: candidate.WatchToken, StartedAt: startedAt, HeartbeatAt: currentTime(),
			ExecutablePath: identity.Path, ExecutableDevice: identity.Device, ExecutableInode: identity.Inode,
			ExecutableSize: identity.Size, ExecutableModifiedAt: identity.ModifiedAt, ExecutableVersion: watchExecutableVersion(identity.Path),
		}
		if err := db.SetWatchRuntime(ctx, project.ID, record); err != nil {
			return err
		}
		return stopDuplicateWatchRuntimes(ctx, home, projectProcesses, candidate.PID)
	}

	return s.startWatchRuntime(ctx, db, home, project, binary)
}

func waitForWatchRuntimeHeartbeat(ctx context.Context, db *store.DB, projectID int64, stale store.WatchRuntime) (bool, error) {
	grace := 2 * watchRuntimeHeartbeatInterval
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := db.WatchRuntime(ctx, projectID)
		if err != nil {
			return false, err
		}
		if state.PID != stale.PID || state.Token != stale.Token {
			return false, nil
		}
		if state.HeartbeatAt > stale.HeartbeatAt && time.Since(time.UnixMilli(state.HeartbeatAt)) <= watchRuntimeStaleAfter {
			return true, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			return false, nil
		case <-ticker.C:
		}
	}
}

func lockWatchRuntime(ctx context.Context, file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return fmt.Errorf("lock Project Watch: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func stopDuplicateWatchRuntimes(ctx context.Context, home string, processes []watchProcess, keepPID int) error {
	for _, process := range processes {
		if process.PID == keepPID || !watchPIDRunning(process.PID) {
			continue
		}
		if err := stopStoredWatchRuntime(ctx, home, process); err != nil {
			return fmt.Errorf("stop duplicate Project Watch: %w", err)
		}
	}
	return nil
}

func leakedPollOnlyWatchesForProject(processes []watchProcess, project store.Project) []watchProcess {
	leaked := make([]watchProcess, 0)
	for _, process := range processes {
		if !process.PollOnly || process.PollOnlyBounded || process.WatchProjectID != 0 || process.WatchToken != "" || process.WatchStartedAt != 0 || !processWorkingInProject(process, project) {
			continue
		}
		leaked = append(leaked, process)
	}
	return leaked
}

func (s *Service) reapLeakedPollOnlyWatches(ctx context.Context, home string, project store.Project, processes []watchProcess) error {
	for _, process := range leakedPollOnlyWatchesForProject(processes, project) {
		if err := stopStoredWatchRuntimeForDown(ctx, home, process); err != nil {
			return fmt.Errorf("reap leaked Project Watch PID %d: %w", process.PID, err)
		}
	}
	return nil
}

func stopProjectPollerAfterContention(ctx context.Context, home string, project store.Project) error {
	processes, err := systemWatchProcesses(home)
	if err != nil {
		return err
	}
	for _, process := range processes {
		if !process.PollOnly || process.WatchProjectID != project.ID {
			continue
		}
		if err := stopStoredWatchRuntimeForDown(ctx, home, process); err != nil {
			return err
		}
	}
	return nil
}

func stopProjectPollerAtDirectoryAfterContention(ctx context.Context, home, dir string) (bool, error) {
	processes, err := systemWatchProcesses(home)
	if err != nil {
		return false, err
	}
	stopped := false
	for _, process := range processes {
		if !process.PollOnly || !pathInside(dir, process.WorkingDir) {
			continue
		}
		if err := stopStoredWatchRuntimeForDown(ctx, home, process); err != nil {
			return stopped, err
		}
		stopped = true
	}
	return stopped, nil
}

func stopStoredWatchRuntime(ctx context.Context, home string, process watchProcess) error {
	return stopStoredWatchRuntimeWithEscalation(ctx, home, process, false)
}

func stopStoredWatchRuntimeForDown(ctx context.Context, home string, process watchProcess) error {
	return stopStoredWatchRuntimeWithEscalation(ctx, home, process, true)
}

func stopStoredWatchRuntimeWithEscalation(ctx context.Context, home string, process watchProcess, escalate bool) error {
	if process.WatchProjectID > 0 && systemdWatchUnitLoaded(ctx, home, process.WatchProjectID) {
		return stopSystemdWatch(ctx, home, process.WatchProjectID)
	}
	if !watchPIDRunning(process.PID) {
		return nil
	}
	if process.Executable.Inode == 0 {
		return fmt.Errorf("refusing to signal Watch PID %d with an unknown executable identity", process.PID)
	}
	owned, err := storedWatchProcessIsCurrent(home, process)
	if err != nil {
		return err
	}
	if !owned {
		return fmt.Errorf("refusing to signal Watch PID %d after its process identity changed", process.PID)
	}
	if err := signalWatchProcessGroup(process.PID, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	deadline := time.Now().Add(watchStopGracePeriod)
	for time.Now().Before(deadline) && watchPIDRunning(process.PID) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	if watchPIDRunning(process.PID) {
		if !escalate {
			return fmt.Errorf("watch PID %d did not stop gracefully; refusing to interrupt Project maintenance", process.PID)
		}
		owned, err := storedWatchProcessIsCurrent(home, process)
		if err != nil {
			return err
		}
		if !owned {
			return fmt.Errorf("refusing to SIGKILL Watch PID %d after its process identity changed", process.PID)
		}
		if err := signalWatchProcessGroup(process.PID, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return fmt.Errorf("send SIGKILL to wedged Watch PID %d: %w", process.PID, err)
		}
		killDeadline := time.Now().Add(time.Second)
		for time.Now().Before(killDeadline) && watchPIDRunning(process.PID) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
		}
		if watchPIDRunning(process.PID) {
			return fmt.Errorf("watch PID %d remains after SIGKILL", process.PID)
		}
	}
	return nil
}

func signalWatchProcessGroup(pid int, signal syscall.Signal) error {
	if group, err := syscall.Getpgid(pid); err == nil && group == pid {
		return syscall.Kill(-pid, signal)
	}
	return syscall.Kill(pid, signal)
}

func storedWatchProcessIsCurrent(home string, expected watchProcess) (bool, error) {
	processes, err := systemWatchProcesses(home)
	if err != nil {
		return false, err
	}
	for _, process := range processes {
		if process.PID == expected.PID && process.WatchProjectID == expected.WatchProjectID && process.WatchToken == expected.WatchToken && process.WatchStartedAt == expected.WatchStartedAt && process.Executable.Device == expected.Executable.Device && process.Executable.Inode == expected.Executable.Inode {
			return true, nil
		}
	}
	return false, nil
}

func (s *Service) startWatchRuntime(ctx context.Context, db *store.DB, home string, project store.Project, binary string) error {
	identity, ok := watchExecutableAt(binary)
	if !ok {
		return fmt.Errorf("cannot verify Posse executable %q", binary)
	}
	tokenBytes := make([]byte, 24)
	if _, err := rand.Read(tokenBytes); err != nil {
		return fmt.Errorf("create Watch identity: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)
	startedAt := currentTime()
	logPath := watchRuntimeLogPath(home, project)
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return fmt.Errorf("create Project Watch log directory: %w", err)
	}
	log, err := openWatchRuntimeLog(logPath)
	if err != nil {
		return fmt.Errorf("open Project Watch log: %w", err)
	}
	if err := log.Close(); err != nil {
		return fmt.Errorf("close Project Watch log: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open Project Watch log: %w", err)
	}
	pid := 0
	systemd := systemdUserManagerAvailable(ctx)
	if systemd {
		err = startSystemdWatchUnit(ctx, home, project, binary, token, startedAt, logPath)
		if err != nil {
			_ = logFile.Close()
			return err
		}
	} else {
		command := exec.Command(binary, "watch", "--poll-only")
		command.Dir = project.Root
		command.Env = watchRuntimeEnvironment(os.Environ(), home, project, token, startedAt)
		command.Stdout, command.Stderr = logFile, logFile
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := startWatchProcess(command); err != nil {
			_ = logFile.Close()
			return fmt.Errorf("start hidden Project Watch: %w", err)
		}
		pid = command.Process.Pid
	}
	_ = logFile.Close()
	if systemd {
		if err := waitForSystemdWatchRegistration(ctx, db, project.ID, token); err != nil {
			_ = stopSystemdWatch(ctx, home, project.ID)
			return err
		}
		return nil
	}
	watch := store.WatchRuntime{
		PID: pid, Token: token, StartedAt: startedAt, HeartbeatAt: startedAt,
		ExecutablePath: identity.Path, ExecutableDevice: identity.Device, ExecutableInode: identity.Inode,
		ExecutableSize: identity.Size, ExecutableModifiedAt: identity.ModifiedAt, ExecutableVersion: watchExecutableVersion(identity.Path),
	}
	if err := db.SetWatchRuntime(ctx, project.ID, watch); err != nil {
		if pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		return fmt.Errorf("record hidden Project Watch: %w", err)
	}
	return nil
}

func waitForSystemdWatchRegistration(ctx context.Context, db *store.DB, projectID int64, token string) error {
	deadline := time.NewTimer(watchStartupGracePeriod)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := db.WatchRuntime(ctx, projectID)
		if err != nil {
			return err
		}
		if state.PID > 1 && state.Token == token {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return fmt.Errorf("systemd Project Watch did not register its runtime")
		case <-ticker.C:
		}
	}
}

func watchRuntimeEnvironment(parent []string, home string, project store.Project, token string, startedAt int64) []string {
	values := make(map[string]string, len(parent)+5)
	for _, entry := range parent {
		key, value, found := strings.Cut(entry, "=")
		if !found || key == "" || watchRuntimeDropsEnvironmentVariable(key) {
			continue
		}
		values[key] = value
	}
	values["POSSE_HOME"] = home
	values[watchRuntimeProjectEnv] = strconv.FormatInt(project.ID, 10)
	values[watchRuntimeTokenEnv] = token
	values[watchRuntimeStartedEnv] = strconv.FormatInt(startedAt, 10)
	values["PWD"] = project.Root
	env := make([]string, 0, len(values))
	for key, value := range values {
		env = append(env, key+"="+value)
	}
	return env
}

func watchRuntimeDropsEnvironmentVariable(key string) bool {
	switch key {
	case "POSSE_HOME", "POSSE_TASK_ID", "POSSE_TASK_TEMP", "POSSE_WORKER_HOME",
		watchRuntimeProjectEnv, watchRuntimeTokenEnv, watchRuntimeStartedEnv,
		"HERDR_PANE_ID", "HERDR_WORKSPACE_ID", "HERDR_TAB_ID", "HERDR_PLUGIN_EVENT", "HERDR_PLUGIN_EVENT_JSON",
		"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE":
		return true
	default:
		return strings.HasPrefix(key, "POSSE_INTENT_")
	}
}

func (s *Service) superviseWatchRuntimes(ctx *axi.Context, command string, args []string) {
	// Handoff waits establish the independent observer before they block. Do not
	// run command-boundary supervision again after their receipt work completes.
	if os.Getenv(watchRuntimeTokenEnv) != "" || command == "ack" || command == "down" || command == "lookout" || command == "remove" || command == "_update-preflight" || command == "watch" && (containsArgument(args, "--handoff") || containsArgument(args, "--poll-only") || containsArgument(args, "--repair") || containsArgument(args, "--receipt") || containsArgument(args, "--receipt-outcome") || containsArgument(args, "--receipt-token")) {
		return
	}
	home, err := s.homePath()
	if err != nil || s.workerCaller(ctx.Context, home) {
		return
	}
	binary, err := os.Executable()
	if err != nil || !watchExecutableVerifier(binary) {
		return
	}
	if _, err := os.Stat(filepath.Join(home, "posse.db")); errors.Is(err, os.ErrNotExist) {
		return
	}
	db, home, err := s.openDB()
	if err != nil {
		return
	}
	defer db.Close()
	projects, err := db.Projects(ctx.Context)
	if err != nil {
		return
	}
	selected := make([]store.Project, 0, len(projects))
	if command == "" || command == "doctor" || command == "_herdr_started" || command == "up" && containsArgument(args, "--all") {
		selected = projects
	} else {
		dir, dirErr := currentDir()
		if dirErr == nil {
			if project, found, lookupErr := registeredProjectFor(ctx.Context, db, dir); lookupErr == nil && found {
				selected = append(selected, project)
			}
		}
		if len(selected) == 0 {
			paneID := os.Getenv("HERDR_PANE_ID")
			if paneID != "" {
				if task, taskErr := db.TaskByPane(ctx.Context, paneID); taskErr == nil {
					if project, projectErr := db.ProjectByID(ctx.Context, task.ProjectID); projectErr == nil {
						selected = append(selected, project)
					}
				} else if project, leadErr := db.ProjectByLeadPane(ctx.Context, paneID); leadErr == nil {
					selected = append(selected, project)
				}
			}
		}
	}
	for _, project := range selected {
		if project.IsDown() || project.IsParked() || project.HerdrWorkspaceID == "" {
			continue
		}
		if err := s.ensureWatchRuntime(ctx.Context, db, home, project); err != nil {
			fmt.Fprintf(ctx.ErrOut, "Watch supervision for %s failed: %v\n", project.Name, err)
		}
	}
}

func containsArgument(args []string, value string) bool {
	for _, arg := range args {
		if arg == value || strings.HasPrefix(arg, value+"=") {
			return true
		}
	}
	return false
}

type watchProgressContextKey struct{}

type watchProgressReporter struct {
	mu        sync.Mutex
	last      time.Time
	heartbeat func()
}

func (r *watchProgressReporter) Report() {
	r.mu.Lock()
	if time.Since(r.last) < watchRuntimeHeartbeatInterval {
		r.mu.Unlock()
		return
	}
	r.last = time.Now()
	r.mu.Unlock()
	r.heartbeat()
}

func withWatchProgress(ctx context.Context, progress func()) context.Context {
	return context.WithValue(ctx, watchProgressContextKey{}, progress)
}

func reportWatchProgress(ctx context.Context) {
	if progress, ok := ctx.Value(watchProgressContextKey{}).(func()); ok {
		progress()
	}
}

func startWatchRuntimeHeartbeat(ctx context.Context, db *store.DB, projectID int64, watch store.WatchRuntime, onError func(error)) func() {
	heartbeatCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(watchRuntimeHeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				writeCtx, writeCancel := context.WithTimeout(heartbeatCtx, time.Second)
				_, err := db.HeartbeatWatchRuntime(writeCtx, projectID, watch.PID, watch.Token, currentTime())
				writeCancel()
				if err != nil && onError != nil {
					onError(err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (s *Service) watchMaintenanceInFlight() bool {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	return len(s.maintenance) > 0
}

func legacyPollerInstalledExecutable(home string) (watchExecutableIdentity, bool) {
	manifest, found, err := readSetupManifest(filepath.Join(home, setupManifestName))
	if err != nil || !found || manifest.Binary == "" {
		return watchExecutableIdentity{}, false
	}
	return watchExecutableAt(manifest.Binary)
}

func (s *Service) reexecLegacyWatch(target watchExecutableIdentity) error {
	args := watchReexecArguments(os.Args)
	if len(args) == 0 {
		args = []string{target.Path}
	} else {
		args[0] = target.Path
	}
	execProcess := syscall.Exec
	if s.reexecUpdate != nil {
		execProcess = s.reexecUpdate
	}
	if err := execProcess(target.Path, args, os.Environ()); err != nil {
		return fmt.Errorf("re-exec legacy poller into the installed Watch: %w", err)
	}
	return errors.New("legacy Watch re-exec returned unexpectedly")
}

func (s *Service) legacyPollerAdapter(ctx *axi.Context, args []string) (bool, error) {
	if len(args) != 1 || args[0] != "--poll-only" || len(os.Args) != 3 || os.Args[1] != "lookout" || os.Args[2] != "--poll-only" {
		return false, nil
	}
	home, err := s.homePath()
	if err != nil {
		return false, nil
	}
	environment := parseProcessEnvironment(strings.Join(os.Environ(), "\x00"))
	if environment["POSSE_LOOKOUT_PROJECT_ID"] == "" || environment["POSSE_LOOKOUT_TOKEN"] == "" || environment["POSSE_LOOKOUT_STARTED_AT"] == "" {
		return false, nil
	}
	process, ok := watchFromArgs(os.Getpid(), os.Args, environment, home)
	if !ok || !process.PollOnly || process.WatchProjectID < 1 || process.WatchToken == "" || process.WatchStartedAt < 1 {
		return false, nil
	}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return false, nil
	}
	project, err := db.ProjectByID(ctx.Context, process.WatchProjectID)
	if err != nil {
		_ = db.Close()
		return false, nil
	}
	runtime, err := db.WatchRuntime(ctx.Context, project.ID)
	if err != nil {
		_ = db.Close()
		return false, nil
	}
	workingDir, err := currentDir()
	if err != nil {
		_ = db.Close()
		return false, nil
	}
	registered, found, err := registeredProjectFor(ctx.Context, db, workingDir)
	_ = db.Close()
	if err != nil || !found || registered.ID != project.ID || runtime.PID != os.Getpid() || runtime.Token != process.WatchToken || runtime.StartedAt != process.WatchStartedAt {
		return false, nil
	}
	running, ok := inspectWatchExecutable(os.Getpid())
	if !ok || !watchExecutableVerifier(running.Path) || runtime.ExecutableDevice != running.Device || runtime.ExecutableInode != running.Inode {
		return false, nil
	}
	for _, binding := range []struct{ key, value string }{
		{watchRuntimeProjectEnv, strconv.FormatInt(project.ID, 10)},
		{watchRuntimeTokenEnv, runtime.Token},
		{watchRuntimeStartedEnv, strconv.FormatInt(runtime.StartedAt, 10)},
	} {
		if err := os.Setenv(binding.key, binding.value); err != nil {
			return true, err
		}
	}
	for _, key := range []string{"POSSE_LOOKOUT_PROJECT_ID", "POSSE_LOOKOUT_TOKEN", "POSSE_LOOKOUT_STARTED_AT"} {
		if err := os.Unsetenv(key); err != nil {
			return true, err
		}
	}
	if len(os.Args) > 1 && os.Args[1] == "lookout" {
		os.Args[1] = "watch"
	}
	// The legacy protocol is the one-time exception to the spawned-binary baseline:
	// move an old lookout into the installed Watch before it enters the poll loop.
	if target, found := legacyPollerInstalledExecutable(home); found && !sameWatchExecutableIdentity(target, running) {
		return true, s.reexecLegacyWatch(target)
	}
	return true, s.wait(ctx, args)
}

func (s *Service) verifiedWatchChild(ctx context.Context, db *store.DB, home string, project store.Project, flags map[string]string) (bool, error) {
	projectID, projectErr := strconv.ParseInt(flags["watch-project-id"], 10, 64)
	watchPID, pidErr := strconv.Atoi(flags["watch-pid"])
	startedAt, startedErr := strconv.ParseInt(flags["watch-started-at"], 10, 64)
	token := flags["watch-token"]
	if projectErr != nil || pidErr != nil || startedErr != nil || projectID != project.ID || watchPID < 2 || startedAt < 1 || token == "" ||
		os.Getenv(watchRuntimeProjectEnv) != strconv.FormatInt(projectID, 10) || os.Getenv(watchRuntimeTokenEnv) != token || os.Getenv(watchRuntimeStartedEnv) != strconv.FormatInt(startedAt, 10) {
		return false, nil
	}
	watch, err := db.WatchRuntime(ctx, project.ID)
	if err != nil {
		return false, err
	}
	ancestors := processAncestors(procRoot, os.Getpid())
	if !watchChildIdentityMatches(project.ID, flags, parseProcessEnvironment(strings.Join(os.Environ(), "\x00")), watch, ancestors) || !watchRuntimeProcessHealthy(home, project.ID, watch) {
		return false, nil
	}
	for _, parent := range ancestors {
		if parent.pid != watchPID {
			continue
		}
		process, ok := inspectWatchProcess(home, watchPID)
		if !ok || !process.PollOnly || !watchProcessMatchesWatch(process, project.ID, watch) ||
			process.Executable.Device != watch.ExecutableDevice || process.Executable.Inode != watch.ExecutableInode ||
			!samePath(parent.cwd, project.Root) || !samePath(process.WorkingDir, project.Root) {
			return false, nil
		}
		cwd, err := currentDir()
		if err != nil {
			return false, err
		}
		return samePath(cwd, project.Root), nil
	}
	return false, nil
}

func watchChildIdentityMatches(projectID int64, flags, environment map[string]string, watch store.WatchRuntime, ancestors []ancestorProcess) bool {
	flagProject, projectErr := strconv.ParseInt(flags["watch-project-id"], 10, 64)
	flagPID, pidErr := strconv.Atoi(flags["watch-pid"])
	startedAt, startedErr := strconv.ParseInt(flags["watch-started-at"], 10, 64)
	if projectErr != nil || pidErr != nil || startedErr != nil || flagProject != projectID || flagPID != watch.PID ||
		flags["watch-token"] == "" || flags["watch-token"] != watch.Token || startedAt != watch.StartedAt ||
		environment[watchRuntimeProjectEnv] != strconv.FormatInt(projectID, 10) || environment[watchRuntimeTokenEnv] != watch.Token ||
		environment[watchRuntimeStartedEnv] != strconv.FormatInt(watch.StartedAt, 10) {
		return false
	}
	for _, parent := range ancestors {
		if parent.pid == watch.PID {
			return true
		}
	}
	return false
}

func (s *Service) runProjectWatchRuntime(ctx *axi.Context, db *store.DB, project store.Project, timeout time.Duration, stopSignals <-chan os.Signal) error {
	token := os.Getenv(watchRuntimeTokenEnv)
	if token == "" {
		return s.runWatchLoop(ctx, db, project, timeout, stopSignals, nil)
	}
	projectID, err := strconv.ParseInt(os.Getenv(watchRuntimeProjectEnv), 10, 64)
	if err != nil || projectID != project.ID {
		return axi.Failure("watch_project_mismatch", "hidden Watch identity does not match this Project", false)
	}
	startedAt, err := strconv.ParseInt(os.Getenv(watchRuntimeStartedEnv), 10, 64)
	if err != nil || startedAt < 1 {
		return axi.Failure("watch_identity_invalid", "hidden Watch start identity is invalid", false)
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	identity, ok := watchExecutableAt(binary)
	if !ok {
		return fmt.Errorf("cannot identify hidden Watch executable %q", binary)
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	log, err := openWatchRuntimeLog(watchRuntimeLogPath(home, project))
	if err != nil {
		return fmt.Errorf("open Project Watch log: %w", err)
	}
	defer log.Close()
	stamped := &timestampedLines{out: log}
	ctx.Out, ctx.ErrOut = stamped, stamped
	watch := store.WatchRuntime{PID: os.Getpid(), Token: token, StartedAt: startedAt, HeartbeatAt: currentTime(), ExecutablePath: identity.Path, ExecutableDevice: identity.Device, ExecutableInode: identity.Inode, ExecutableSize: identity.Size, ExecutableModifiedAt: identity.ModifiedAt, ExecutableVersion: watchExecutableVersion(identity.Path)}
	if err := db.SetWatchRuntime(ctx.Context, project.ID, watch); err != nil {
		return err
	}
	defer db.ClearWatchRuntime(context.Background(), project.ID, os.Getpid(), token)
	return s.runWatchLoop(ctx, db, project, timeout, stopSignals, &watch)
}

func stopParkedWatchSystemd(ctx *axi.Context, home string, project store.Project, watch *store.WatchRuntime) {
	if watch == nil || !systemdWatchUnitLoaded(ctx.Context, home, project.ID) {
		return
	}
	if err := stopSystemdWatchNoBlock(ctx.Context, home, project.ID); err != nil {
		fmt.Fprintf(ctx.ErrOut, "Stop parked Project Watch for %s: %v\n", project.Name, err)
	}
}

func (s *Service) runWatchLoop(ctx *axi.Context, db *store.DB, project store.Project, timeout time.Duration, stopSignals <-chan os.Signal, watch *store.WatchRuntime) (result error) {
	loopCtx, cancel := context.WithCancel(ctx.Context)
	stopped := make(chan struct{})
	signalDone := make(chan struct{})
	forwarded := make(chan os.Signal, 1)
	go func(loopCtx context.Context) {
		defer close(signalDone)
		for {
			select {
			case <-loopCtx.Done():
				return
			case sig, ok := <-stopSignals:
				if !ok {
					return
				}
				if sig == syscall.SIGTERM {
					close(stopped)
					cancel()
					return
				}
				select {
				case forwarded <- sig:
				case <-loopCtx.Done():
					return
				}
			}
		}
	}(loopCtx)
	defer func() {
		cancel()
		<-signalDone
		select {
		case <-stopped:
			result = s.reportWatchStopped(ctx, project, true)
		default:
		}
	}()
	if watch != nil {
		stopHeartbeat := startWatchRuntimeHeartbeat(loopCtx, db, project.ID, *watch, func(err error) {
			fmt.Fprintf(ctx.ErrOut, "Watch progress heartbeat failed for %s: %v\n", project.Name, err)
		})
		defer stopHeartbeat()
		progress := &watchProgressReporter{heartbeat: func() {
			heartbeatCtx, cancel := context.WithTimeout(loopCtx, time.Second)
			defer cancel()
			if _, err := db.HeartbeatWatchRuntime(heartbeatCtx, project.ID, watch.PID, watch.Token, currentTime()); err != nil {
				fmt.Fprintf(ctx.ErrOut, "Watch progress heartbeat failed for %s: %v\n", project.Name, err)
			}
		}}
		loopCtx = withWatchProgress(loopCtx, progress.Report)
	}
	defer func() {
		s.cancelWatchMaintenance()
		s.waitForMaintenance(fmt.Sprintf("project-reclaimer:%d", project.ID))
		if !s.waitForWatchMaintenance(4 * time.Second) {
			fmt.Fprintln(ctx.ErrOut, "Watch maintenance shutdown timed out; unfinished poll claims will expire")
		}
	}()
	deadline := time.Time{}
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	lastFailures := map[string]string{}
	lastLeadReceiverCheck := time.Time{}
	servedPass := readWatchPassToken(watchPassDonePath(home, project))
	for {
		passRequest := readWatchPassToken(watchPassRequestPath(home, project))
		if watch != nil {
			ok, err := db.HeartbeatWatchRuntime(loopCtx, project.ID, watch.PID, watch.Token, currentTime())
			if err != nil {
				fmt.Fprintf(ctx.ErrOut, "Watch heartbeat failed for %s: %v\n", project.Name, err)
			} else if !ok {
				return nil
			} else if !s.watchMaintenanceInFlight() {
				if err := s.reexecWatchIfUpdated(project.ID, watch); err != nil {
					fmt.Fprintf(ctx.ErrOut, "Watch re-exec check failed for %s: %v\n", project.Name, err)
				}
			}
		}
		select {
		case <-loopCtx.Done():
			return loopCtx.Err()
		default:
		}
		fresh, err := db.ProjectByID(loopCtx, project.ID)
		if err != nil {
			return err
		}
		if fresh.IsDown() || fresh.IsParked() || fresh.Root != project.Root {
			if fresh.IsParked() {
				stopParkedWatchSystemd(ctx, home, project, watch)
			}
			return nil
		}
		err = s.reconcileGreenhousePrepublication(loopCtx, db, home, fresh)
		if loopCtx.Err() != nil {
			return loopCtx.Err()
		}
		if err != nil {
			fmt.Fprintf(ctx.ErrOut, "Greenhouse review dispatch failed for %s: %v\n", project.Name, err)
			recordWatchFailure(ctx, db, project.ID, lastFailures, "Greenhouse review", err)
		}
		workspaceMissing := fresh.HerdrWorkspaceID != ""
		snapshot, snapshotErr := s.snapshot(loopCtx)
		if snapshotErr == nil {
			for _, workspace := range snapshot.Workspaces {
				if workspace.WorkspaceID == fresh.HerdrWorkspaceID {
					workspaceMissing = false
					break
				}
			}
		}
		_, blocked, err := s.prepareProjectWatchObservation(loopCtx, db, fresh)
		if loopCtx.Err() != nil {
			return loopCtx.Err()
		}
		trackWatchReconcileBlock(ctx, db, fresh, blocked)
		if observed, readErr := db.ProjectByID(loopCtx, project.ID); readErr == nil && observed.IsParked() {
			stopParkedWatchSystemd(ctx, home, project, watch)
			return nil
		}
		if err != nil && !errors.Is(err, errRecoveryHeld) && !errors.Is(err, errRecoveryDeferred) && !isHerdrUnavailable(err) {
			fmt.Fprintf(ctx.ErrOut, "Watch reconciliation failed for %s: %v\n", project.Name, err)
			recordWatchFailure(ctx, db, project.ID, lastFailures, "reconcile", err)
		}
		err = s.maintainProjectWatch(loopCtx, db, fresh)
		if loopCtx.Err() != nil {
			return loopCtx.Err()
		}
		if err != nil {
			fmt.Fprintf(ctx.ErrOut, "Watch maintenance failed for %s: %v\n", project.Name, err)
			recordWatchFailure(ctx, db, project.ID, lastFailures, "maintenance", err)
		} else {
			fmt.Fprintf(ctx.Out, "Watch poll completed for %s\n", project.Name)
		}
		if lastLeadReceiverCheck.IsZero() || time.Since(lastLeadReceiverCheck) >= time.Minute {
			if !workspaceMissing {
				if err := s.monitorLeadReceiver(loopCtx, db, fresh); err != nil && !isHerdrUnavailable(err) {
					fmt.Fprintf(ctx.ErrOut, "Lead receiver check failed for %s: %v\n", project.Name, err)
				}
				if err := s.deliverNotices(loopCtx, db, fresh); err != nil && !isHerdrUnavailable(err) {
					fmt.Fprintf(ctx.ErrOut, "Notice alert delivery failed for %s: %v\n", project.Name, err)
				}
			}
			lastLeadReceiverCheck = time.Now()
		}
		if passRequest != "" && passRequest != servedPass {
			if err := writeFile(watchPassDonePath(home, project), []byte(passRequest+"\n")); err != nil {
				fmt.Fprintf(ctx.ErrOut, "Watch pass completion record failed for %s: %v\n", project.Name, err)
			}
			servedPass = passRequest
		}
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return nil
		}
		sig, err := waitForWatchPass(loopCtx, home, project, servedPass, forwarded)
		if err != nil {
			return err
		}
		if sig == nil && watch == nil {
			if err := s.handleLeadWatchUpdate(ctx, project); err != nil {
				return err
			}
		}
	}
}

func (s *Service) handleLeadWatchUpdate(ctx *axi.Context, project store.Project) error {
	home, err := s.homePath()
	if err != nil {
		return err
	}
	if !watchUpdatePending(home, os.Getpid()) {
		return nil
	}
	if len(os.Args) > 1 && os.Args[1] == "_claude-stop" {
		return s.reportWatchStopped(ctx, project, false)
	}
	return s.reexecWatchIfUpdated(project.ID, nil)
}

func watchReexecRequested(home string, pid int) bool {
	_, err := os.Stat(watchReexecMarker(home, pid))
	return err == nil
}

func watchUpdatePending(home string, pid int) bool {
	if watchReexecRequested(home, pid) {
		return true
	}
	spawned, spawnedOK := currentWatchExecutable()
	running, runningOK := inspectWatchExecutable(pid)
	return spawnedOK && runningOK && watchExecutableChanged(spawned, running)
}

func (s *Service) reexecWatchIfUpdated(projectID int64, watch *store.WatchRuntime) error {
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
	spawned, spawnedOK := watchReexecExecutable(home, watch)
	running, runningOK := inspectWatchExecutable(os.Getpid())
	changed := false
	if spawnedOK {
		if watch != nil {
			changed = watchExecutableChangedFromRuntime(spawned, watch)
		} else if runningOK {
			changed = watchExecutableChanged(spawned, running)
		}
	}
	if changed {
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
