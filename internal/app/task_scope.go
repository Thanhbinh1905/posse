package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// Herdr types the harness command into the Worker pane's shell and
// systemd-run cannot adopt a running process, so the shell joins the Task
// scope over D-Bus before the harness starts.

const (
	taskScopeStopTimeout = 2 * time.Second
	taskPaneStopGrace    = 3 * time.Second
)

const taskScopeDegradedNotice = "No systemd --user manager: Teardown stops a Worker through its pane's process groups and, on Linux, the Task marker in each process's environment. A process that clears its environment can outlive its Task, or hold Teardown while it uses the Sandbox."

func taskScopePrefix(home string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(home)))
	return "posse-" + hex.EncodeToString(sum[:6]) + "-"
}

func taskScopeUnit(home, project string, seq int) string {
	return fmt.Sprintf("%s%s-t%d.scope", taskScopePrefix(home), project, seq)
}

func systemdUserManagerReachable(ctx context.Context) bool {
	_, err := commandOutputArgs(ctx, "", "systemctl", "--user", "show-environment")
	return err == nil
}

func ensureTaskMarker(ctx context.Context, db *store.DB, task store.Task) (store.Task, error) {
	if task.ContainmentMarker != "" {
		return task, nil
	}
	marker := make([]byte, 24)
	if _, err := rand.Read(marker); err != nil {
		return task, fmt.Errorf("generate Task process marker: %w", err)
	}
	task.ContainmentMarker = hex.EncodeToString(marker)
	if err := db.UpdateTaskContainment(ctx, task.ID, task.ContainmentMarker); err != nil {
		return task, fmt.Errorf("record Task process marker: %w", err)
	}
	return task, nil
}

// A relaunch in a new pane joins the scope that still holds the earlier
// launch's processes.
func (s *Service) enterTaskScope(ctx context.Context, home string, project store.Project, task store.Task, paneID string) error {
	if s.taskContainmentSetup != nil {
		return s.taskContainmentSetup(ctx, task, paneID)
	}
	if !systemdUserManagerReachable(ctx) {
		return nil
	}
	pane, err := s.sandboxPaneProcessInfo(ctx, paneID)
	if err != nil {
		return fmt.Errorf("inspect the Worker pane before it enters its Task scope: %w", err)
	}
	unit := taskScopeUnit(home, project.Name, task.Seq)
	pid := strconv.Itoa(pane.ShellPID)
	if callSystemdManager(ctx, "AttachProcessesToUnit", "ssau", unit, "", "1", pid) != nil {
		timeout := strconv.FormatInt(taskScopeStopTimeout.Microseconds(), 10)
		if err := callSystemdManager(ctx, "StartTransientUnit", "ssa(sv)a(sa(sv))", unit, "fail", "5", "PIDs", "au", "1", pid, "Delegate", "b", "true", "CollectMode", "s", "inactive-or-failed", "SendSIGHUP", "b", "true", "TimeoutStopUSec", "t", timeout, "0"); err != nil {
			return fmt.Errorf("start Task scope %s: %w", unit, err)
		}
	}
	// systemd moves the shell when the start job runs, after the call returns.
	for deadline := time.Now().Add(5 * time.Second); !processInUnit(pane.ShellPID, unit); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("worker pane shell %d did not enter Task scope %s", pane.ShellPID, unit)
		}
	}
	return nil
}

func callSystemdManager(ctx context.Context, method string, args ...string) error {
	args = append([]string{"--user", "call", "org.freedesktop.systemd1", "/org/freedesktop/systemd1", "org.freedesktop.systemd1.Manager", method}, args...)
	if output, err := commandOutputArgs(ctx, "", "busctl", args...); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(output))
	}
	return nil
}

func processInUnit(pid int, unit string) bool {
	contents, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	return err == nil && strings.Contains(strings.ReplaceAll(string(contents), "\n", "/"), "/"+unit+"/")
}

func processInTask(pid int, home, project string, task store.Task) bool {
	if processInUnit(pid, taskScopeUnit(home, project, task.Seq)) {
		return true
	}
	if task.ContainmentMarker == "" {
		return false
	}
	environ, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	return err == nil && slices.Contains(strings.Split(string(environ), "\x00"), "POSSE_TASK_ID="+task.ContainmentMarker)
}

// The pane process groups and the Task marker are the only stops without a
// user manager. Groups also stop pre-scope Tasks and panes Herdr restored.
func (s *Service) stopTaskProcesses(ctx context.Context, home string, project store.Project, task store.Task) error {
	scoped := systemdUserManagerReachable(ctx)
	if scoped {
		if err := s.stopTaskScope(ctx, project, task, taskScopeUnit(home, project.Name, task.Seq)); err != nil {
			return err
		}
	}
	panes, err := s.taskPaneProcesses(ctx, project, task)
	if err != nil {
		return err
	}
	for _, info := range panes {
		if err := stopPaneProcessGroups(info); err != nil {
			return err
		}
	}
	if scoped {
		return nil
	}
	return stopMarkedTaskProcesses(home, project.Name, task)
}

// The handle pins the process before the recheck, so a reused pid is not signalled.
func signalTaskProcess(pid int, home, project string, task store.Task, signal syscall.Signal) bool {
	handle, err := openSandboxProcessHandle(pid)
	if err != nil {
		return false // It exited.
	}
	defer handle.Close()
	return processInTask(pid, home, project, task) && handle.Signal(signal) == nil
}

// Processes outside the pane's groups can still write after the shell exits.
func stopMarkedTaskProcesses(home, project string, task store.Task) error {
	pids, grace := taskProcessIDs(home, project, task), agentStopGrace
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		for _, pid := range pids {
			signalTaskProcess(pid, home, project, task, signal) // A failure leaves it listed below.
		}
		for deadline := time.Now().Add(grace); len(pids) > 0 && time.Now().Before(deadline); pids = taskProcessIDs(home, project, task) {
			time.Sleep(50 * time.Millisecond)
		}
		grace = taskScopeStopTimeout
	}
	if len(pids) > 0 {
		return fmt.Errorf("task processes %v did not stop", pids)
	}
	return nil
}

// Interactive pane shells ignore SIGTERM. The stop's SIGHUP ends them once
// every other process in the scope had agentStopGrace to handle SIGTERM.
func (s *Service) stopTaskScope(ctx context.Context, project store.Project, task store.Task, unit string) error {
	cgroup, err := commandStdoutArgs(ctx, "", "systemctl", "--user", "show", "--property=ControlGroup", "--value", unit)
	if err == nil && strings.TrimSpace(cgroup) != "" {
		_, err = commandOutputArgs(ctx, "", "systemctl", "--user", "kill", "--signal=SIGTERM", unit)
	}
	if err == nil && strings.TrimSpace(cgroup) != "" {
		panes, err := s.taskPaneProcesses(ctx, project, task)
		if err != nil {
			return err
		}
		shells := map[string]bool{}
		for _, info := range panes {
			shells[strconv.Itoa(info.ShellPID)] = true
		}
		procs := filepath.Join("/sys/fs/cgroup", strings.TrimSpace(cgroup), "cgroup.procs")
		for deadline := time.Now().Add(agentStopGrace); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			contents, err := os.ReadFile(procs)
			if err != nil || !slices.ContainsFunc(strings.Fields(string(contents)), func(pid string) bool { return !shells[pid] }) {
				break
			}
		}
	}
	if output, err := commandOutputArgs(ctx, "", "systemctl", "--user", "stop", unit); err != nil && !strings.Contains(output, "not loaded") {
		return fmt.Errorf("stop Task scope %s: %w: %s", unit, err, strings.TrimSpace(output))
	}
	return nil
}

// This finds a harness started without the wrapper; it does not authenticate a process that forges its environment.
func (s *Service) taskHarnessUnconfined(ctx context.Context, task store.Task, pane herdr.Pane, mode, kind string) (bool, error) {
	if !s.confinesHarness(mode, kind) || task.ContainmentMarker == "" {
		return false, nil
	}
	info, err := s.paneProcesses(ctx, pane.PaneID)
	if err != nil {
		return false, err
	}
	for _, process := range info.ForegroundProcesses {
		if !processRunsAgent(process.Name, info.ForegroundProcesses, process.PID, kind) {
			continue
		}
		path := filepath.Join(procRoot, strconv.Itoa(process.PID))
		environ, err := os.ReadFile(filepath.Join(path, "environ"))
		if err != nil {
			return false, fmt.Errorf("read Worker process %d environment: %w", process.PID, err)
		}
		environment := strings.Split(string(environ), "\x00")
		if !slices.Contains(environment, "POSSE_TASK_ID="+task.ContainmentMarker) {
			return true, nil
		}
		configuredHome, err := s.homePath()
		if err != nil {
			return false, fmt.Errorf("resolve Posse home for Worker process %d: %w", process.PID, err)
		}
		home, err := realDirectory(configuredHome)
		if err != nil {
			return false, fmt.Errorf("resolve Posse home for Worker process %d: %w", process.PID, err)
		}
		if !slices.Contains(environment, confine.MarkerEnv+"="+home) {
			return true, nil
		}
		status, err := os.ReadFile(filepath.Join(path, "status"))
		if err != nil {
			return false, fmt.Errorf("read Worker process %d status: %w", process.PID, err)
		}
		if strings.Contains(string(status), "NoNewPrivs:\t0") {
			return true, nil
		}
		if strings.Contains(string(status), "NoNewPrivs:\t1") {
			return false, nil
		}
		return false, fmt.Errorf("worker process %d status lacks NoNewPrivs", process.PID)
	}
	if len(info.ForegroundProcesses) > 0 {
		return false, fmt.Errorf("pane %s has no recognized foreground Worker process", pane.PaneID)
	}
	return false, nil
}

func (s *Service) taskPaneProcesses(ctx context.Context, project store.Project, task store.Task) ([]paneProcessInfo, error) {
	if s.Herdr == nil {
		return nil, nil
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	tabs := taskTabs(snapshot, project, task)
	var panes []paneProcessInfo
	for _, pane := range snapshot.Panes {
		if !ownsTaskPane(snapshot, project, task, tabs, pane) {
			continue
		}
		if info, err := s.sandboxPaneProcessInfo(ctx, pane.PaneID); err == nil {
			panes = append(panes, info)
		}
	}
	return panes, nil
}

// A failed launch can leave an incomplete command in the interactive shell.
// Pin that shell before rechecking ownership. Herdr removes its pane on exit.
func (s *Service) stopLaunchShell(ctx context.Context, task store.Task) error {
	info, err := s.sandboxPaneProcessInfo(ctx, task.PaneID)
	if err != nil {
		return err
	}
	if info.ForegroundProcessGroup != info.ShellPID {
		return agentStopPaneChanged(task.PaneID)
	}
	shell, err := openSandboxProcessHandle(info.ShellPID)
	if err != nil {
		return err
	}
	defer shell.Close()
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	pane, found := paneByID(snapshot.Panes, task.PaneID)
	if !found || pane.Agent != "" || pane.WorkspaceID != task.HerdrWorkspaceID ||
		task.PaneLabel == "" || pane.Label != task.PaneLabel || !samePath(pane.CWD, task.WorktreePath) {
		return agentStopPaneChanged(task.PaneID)
	}
	current, err := s.sandboxPaneProcessInfo(ctx, task.PaneID)
	if err != nil {
		return err
	}
	name, _, _ := foregroundProcess(current, shell.PID())
	if current.ShellPID != shell.PID() || current.ForegroundProcessGroup != shell.PID() ||
		!slices.Contains([]string{"sh", "bash", "dash", "zsh", "ksh", "fish"}, strings.TrimPrefix(name, "-")) {
		return agentStopPaneChanged(task.PaneID)
	}
	return shell.Signal(syscall.SIGHUP)
}

func stopPaneProcessGroups(info paneProcessInfo) error {
	groups := []int{info.ShellPID}
	if info.ForegroundProcessGroup > 1 && info.ForegroundProcessGroup != info.ShellPID {
		groups = append(groups, info.ForegroundProcessGroup)
	}
	for _, signal := range []syscall.Signal{syscall.SIGHUP, syscall.SIGKILL} {
		for _, group := range groups {
			if err := syscall.Kill(-group, signal); err != nil && !errors.Is(err, syscall.ESRCH) {
				return fmt.Errorf("signal Task pane process group %d: %w", group, err)
			}
		}
		for deadline := time.Now().Add(taskPaneStopGrace); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			if !store.ProcessAlive(info.ShellPID) {
				return nil
			}
		}
	}
	return nil
}

func taskProcessAncestors() map[int]struct{} {
	excluded := map[int]struct{}{}
	for pid := os.Getpid(); pid > 1; pid = parentPID(procRoot, pid) {
		excluded[pid] = struct{}{}
	}
	return excluded
}

func currentProcessInTaskScope(home, project string, task store.Task) bool {
	unit := taskScopeUnit(home, project, task.Seq)
	for pid := os.Getpid(); pid > 1; pid = parentPID(procRoot, pid) {
		if processInUnit(pid, unit) {
			return true
		}
	}
	return false
}

func taskProcessIDs(home, project string, task store.Task) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	excluded := taskProcessAncestors()
	pids := []int{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if _, skip := excluded[pid]; !skip && processInTask(pid, home, project, task) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func processesWorkingIn(root string) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	pids := []int{}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if cwd, err := os.Readlink(filepath.Join("/proc", entry.Name(), "cwd")); err == nil && pathInside(cwd, root) {
			pids = append(pids, pid)
		}
	}
	return pids
}

// stopTaskHarnessDaemons stops a Codex app-server an earlier launch left in the
// Task, so a relaunched Worker does not attach to it.
func stopTaskHarnessDaemons(home string, project store.Project, task store.Task) error {
	for _, pid := range taskProcessIDs(home, project.Name, task) {
		commandLine, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(strings.TrimRight(string(commandLine), "\x00"), "\x00")
		daemon := false
		for index, arg := range args {
			daemon = daemon || filepath.Base(arg) == "codex" && slices.Contains(args[index+1:min(index+3, len(args))], "app-server")
		}
		if !daemon || !signalTaskProcess(pid, home, project.Name, task, syscall.SIGTERM) {
			continue
		}
		for deadline := time.Now().Add(5 * time.Second); store.ProcessAlive(pid); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				return fmt.Errorf("task harness daemon %d did not stop", pid)
			}
		}
	}
	return nil
}
