//go:build e2e

package e2e

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/execgroup"
)

func TestMain(m *testing.M) {
	if root := os.Getenv("TMPDIR"); os.Getenv("POSSE_E2E_TMP_ROOT") == "" && validTaskScratchRoot(root) {
		_ = os.Setenv("POSSE_E2E_TMP_ROOT", root)
	}
	_ = os.Setenv("GOFLAGS", strings.TrimSpace(os.Getenv("GOFLAGS")+" -tags=posse_e2e_harness"))
	if os.Getenv("POSSE_E2E_SERVER_REAPER") == "1" {
		runE2EServerReaper()
		os.Exit(0)
	}
	if os.Getenv("POSSE_T193_BLOCK_PIDFD") == "1" {
		os.Exit(m.Run())
	}
	for _, entry := range os.Environ() {
		key, _, found := strings.Cut(entry, "=")
		if found && strings.HasPrefix(key, "HERDR_") {
			_ = os.Unsetenv(key)
		}
	}
	if runtime.GOOS != "linux" {
		os.Exit(m.Run())
	}
	runID := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	if os.Getenv("POSSE_E2E_TERMINATION_HELPER") != "" || os.Getenv("POSSE_E2E_WATCH_HELPER") != "" {
		runID = os.Getenv("POSSE_TEST_E2E_RUN_ID")
	}
	_ = os.Setenv("POSSE_TEST_E2E_RUN_ID", runID)
	reaper, err := startE2EServerReaper(runID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "start isolated E2E server reaper:", err)
		os.Exit(1)
	}
	code := m.Run()
	keepReaper := false
	servers, scanErr := isolatedHerdrServerProcesses(runID)
	if scanErr != nil {
		fmt.Fprintln(os.Stderr, "inspect isolated E2E servers:", scanErr)
		code = 1
		keepReaper = true
	} else if len(servers) > 0 {
		fmt.Fprintf(os.Stderr, "isolated Herdr servers survived the E2E suite: %+v\n", servers)
		if err := stopIsolatedHerdrServerProcesses(runID, 3*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "stop surviving isolated E2E servers:", err)
			keepReaper = true
		}
		code = 1
	}
	if leaked, scanErr := runSpawnedProcesses(runID); scanErr != nil {
		fmt.Fprintln(os.Stderr, "inspect spawned processes:", scanErr)
		code = 1
		keepReaper = true
	} else if len(leaked) > 0 {
		fmt.Fprintf(os.Stderr, "processes spawned by the E2E suite survived it: %+v\n", leaked)
		if err := stopRunSpawnedProcesses(runID, 3*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "stop surviving posse processes:", err)
			keepReaper = true
		}
		code = 1
	}
	if !keepReaper {
		_ = reaper.Process.Kill()
		_ = reaper.Wait()
	}
	os.Exit(code)
}

func startE2EServerReaper(runID string) (*exec.Cmd, error) {
	start := e2eProcessStartTicks(os.Getpid())
	if start == "" {
		return nil, fmt.Errorf("read E2E process start time")
	}
	command := execgroup.Command(os.Args[0], "-test.run=^$")
	command.Env = cleanE2EEnvironment(os.Environ())
	report := e2eReaperReportPath(os.Getpid())
	_ = os.Remove(report)
	command.Env = setEnv(command.Env, "POSSE_E2E_REAPER_REPORT", report)
	command.Env = setEnv(command.Env, "POSSE_E2E_SERVER_REAPER", "1")
	command.Env = setEnv(command.Env, "POSSE_E2E_TEST_PID", strconv.Itoa(os.Getpid()))
	command.Env = setEnv(command.Env, "POSSE_E2E_TEST_START", start)
	command.Env = setEnv(command.Env, "POSSE_TEST_E2E_RUN_ID", runID)
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	command.Stdout, command.Stderr = null, null
	if err := command.Start(); err != nil {
		_ = null.Close()
		return nil, err
	}
	_ = null.Close()
	return command, nil
}

func runE2EServerReaper() {
	pid, err := strconv.Atoi(os.Getenv("POSSE_E2E_TEST_PID"))
	if err != nil || pid <= 0 {
		return
	}
	start := os.Getenv("POSSE_E2E_TEST_START")
	for e2eProcessIsSame(pid, start) {
		time.Sleep(25 * time.Millisecond)
	}
	runID := os.Getenv("POSSE_TEST_E2E_RUN_ID")
	err = errors.Join(stopIsolatedHerdrServerProcesses(runID, 2*time.Second), stopRunSpawnedProcesses(runID, 2*time.Second))
	if err != nil {
		report := os.Getenv("POSSE_E2E_REAPER_REPORT")
		if report != "" {
			_ = os.WriteFile(report, []byte(err.Error()+"\n"), 0o600)
		}
	}
}

func e2eProcessStartTicks(pid int) string {
	_, start := e2eProcessStat(filepath.Join("/proc", strconv.Itoa(pid)))
	return start
}

func e2eProcessStat(base string) (byte, string) {
	data, err := os.ReadFile(filepath.Join(base, "stat"))
	if err != nil {
		return 0, ""
	}
	closeParen := strings.LastIndex(string(data), ")")
	if closeParen < 0 {
		return 0, ""
	}
	fields := strings.Fields(string(data[closeParen+1:]))
	if len(fields) <= 19 || len(fields[0]) != 1 {
		return 0, ""
	}
	return fields[0][0], fields[19]
}

func e2eProcessIsSame(pid int, start string) bool {
	return start != "" && e2eProcessStartTicks(pid) == start
}

func e2eReaperReportPath(pid int) string {
	return filepath.Join(os.TempDir(), "posse-e2e-server-reaper-"+strconv.Itoa(pid)+".log")
}

func cleanE2EEnvironment(values []string) []string {
	clean := make([]string, 0, len(values))
	for _, entry := range values {
		key, _, found := strings.Cut(entry, "=")
		if found && strings.HasPrefix(key, "HERDR_") {
			continue
		}
		clean = append(clean, entry)
	}
	return clean
}

type isolatedHerdrServerProcess struct {
	PID        int
	StartTicks string
	Args       string
	CWD        string
	Root       string
}

func isolatedHerdrServerProcesses(runID string) ([]isolatedHerdrServerProcess, error) {
	return findIsolatedHerdrServerProcesses(func(environ []byte) bool {
		return hasEnvironmentValue(environ, "POSSE_TEST_E2E_RUN_ID", runID)
	})
}

func fixtureHerdrServerProcesses(root string) ([]isolatedHerdrServerProcess, error) {
	return findIsolatedHerdrServerProcesses(func(environ []byte) bool {
		return environmentValue(environ, "POSSE_TEST_ROOT") == root || environmentValue(environ, "XDG_CONFIG_HOME") == filepath.Join(root, "xdg")
	})
}

func findIsolatedHerdrServerProcesses(matches func([]byte) bool) ([]isolatedHerdrServerProcess, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var servers []isolatedHerdrServerProcess
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		base := filepath.Join("/proc", entry.Name())
		state, startTicks := e2eProcessStat(base)
		if startTicks == "" || state == 'Z' || state == 'X' {
			continue
		}
		environ, err := os.ReadFile(filepath.Join(base, "environ"))
		if err != nil || !hasEnvironmentValue(environ, "POSSE_TEST_HERDR", "1") || !matches(environ) {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join(base, "cmdline"))
		if err != nil {
			continue
		}
		args := strings.Split(string(cmdline), "\x00")
		if len(args) < 2 || filepath.Base(args[0]) != "herdr" || args[1] != "server" {
			continue
		}
		cwd, _ := os.Readlink(filepath.Join(base, "cwd"))
		root := environmentValue(environ, "POSSE_TEST_ROOT")
		if root == "" {
			xdg := environmentValue(environ, "XDG_CONFIG_HOME")
			if filepath.Base(xdg) == "xdg" {
				root = filepath.Dir(xdg)
			}
		}
		servers = append(servers, isolatedHerdrServerProcess{PID: pid, StartTicks: startTicks, Args: strings.TrimSpace(strings.ReplaceAll(string(cmdline), "\x00", " ")), CWD: cwd, Root: root})
	}
	return servers, nil
}

func e2eProcessState(base string) byte {
	state, _ := e2eProcessStat(base)
	return state
}

func stopIsolatedHerdrServerProcesses(runID string, timeout time.Duration) error {
	return stopMatchingIsolatedHerdrServers(func(environ []byte) bool {
		return hasEnvironmentValue(environ, "POSSE_TEST_E2E_RUN_ID", runID)
	}, timeout)
}

func stopFixtureHerdrServerProcesses(root string, timeout time.Duration) error {
	return stopMatchingIsolatedHerdrServers(func(environ []byte) bool {
		return environmentValue(environ, "POSSE_TEST_ROOT") == root || environmentValue(environ, "XDG_CONFIG_HOME") == filepath.Join(root, "xdg")
	}, timeout)
}

func stopMatchingIsolatedHerdrServers(matches func([]byte) bool, timeout time.Duration) error {
	return stopProcesses("isolated Herdr server", func() ([]isolatedHerdrServerProcess, error) {
		return findIsolatedHerdrServerProcesses(matches)
	}, timeout)
}

func stopProcesses(kind string, find func() ([]isolatedHerdrServerProcess, error), timeout time.Duration) error {
	processes, err := find()
	if err != nil {
		return err
	}
	for _, process := range processes {
		if err := signalIsolatedHerdrServer(process, syscall.SIGTERM); err != nil {
			return fmt.Errorf("send SIGTERM to %s %d: %w", kind, process.PID, err)
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		processes, err = find()
		if err != nil || len(processes) == 0 {
			return err
		}
		time.Sleep(25 * time.Millisecond)
	}
	for _, process := range processes {
		if err := signalIsolatedHerdrServer(process, syscall.SIGKILL); err != nil {
			return fmt.Errorf("send SIGKILL to %s %d: %w", kind, process.PID, err)
		}
	}
	deadline = time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		processes, err = find()
		if err != nil || len(processes) == 0 {
			return err
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("%ss remain after kill: %+v", kind, processes)
}

func hasEnvironmentValue(environ []byte, key, value string) bool {
	return environmentValue(environ, key) == value
}

func environmentValue(environ []byte, key string) string {
	for _, entry := range strings.Split(string(environ), "\x00") {
		name, value, found := strings.Cut(entry, "=")
		if found && name == key {
			return value
		}
	}
	return ""
}

func findSpawnedProcesses(matches func(environ []byte, cwd string) bool) ([]isolatedHerdrServerProcess, error) {
	if runtime.GOOS != "linux" {
		return nil, nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var processes []isolatedHerdrServerProcess
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == os.Getpid() {
			continue
		}
		base := filepath.Join("/proc", entry.Name())
		state, startTicks := e2eProcessStat(base)
		if startTicks == "" || state == 'Z' || state == 'X' {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join(base, "cmdline"))
		if err != nil || len(cmdline) == 0 {
			continue // Exited, or a kernel thread.
		}
		if filepath.Base(strings.Split(string(cmdline), "\x00")[0]) == "herdr" {
			continue
		}
		environ, err := os.ReadFile(filepath.Join(base, "environ"))
		if err != nil || hasEnvironmentValue(environ, "POSSE_E2E_SERVER_REAPER", "1") {
			continue
		}
		cwd, _ := os.Readlink(filepath.Join(base, "cwd"))
		if !matches(environ, cwd) {
			continue
		}
		processes = append(processes, isolatedHerdrServerProcess{PID: pid, StartTicks: startTicks, Args: strings.TrimSpace(strings.ReplaceAll(string(cmdline), "\x00", " ")), CWD: cwd})
	}
	return processes, nil
}

func runIDMatcher(runID string) func([]byte, string) bool {
	return func(environ []byte, _ string) bool {
		return hasEnvironmentValue(environ, "POSSE_TEST_E2E_RUN_ID", runID)
	}
}

func runSpawnedProcesses(runID string) ([]isolatedHerdrServerProcess, error) {
	return findSpawnedProcesses(runIDMatcher(runID))
}

func stopRunSpawnedProcesses(runID string, timeout time.Duration) error {
	return stopProcesses("spawned process", func() ([]isolatedHerdrServerProcess, error) {
		return runSpawnedProcesses(runID)
	}, timeout)
}

func guardSpawnedProcesses(t *testing.T, root string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	if _, loaded := guardedFixtureRoots.LoadOrStore(root, struct{}{}); loaded {
		return
	}
	t.Cleanup(func() {
		guardedFixtureRoots.Delete(root)
		all, err := fixtureSpawnedProcesses(root)
		if err != nil {
			t.Errorf("inspect processes spawned from %s: %v", root, err)
			return
		}
		if len(all) == 0 {
			return // The common case costs a single /proc scan.
		}
		find := func(hidden bool) func() ([]isolatedHerdrServerProcess, error) {
			return func() ([]isolatedHerdrServerProcess, error) {
				all, err := fixtureSpawnedProcesses(root)
				var selected []isolatedHerdrServerProcess
				for _, process := range all {
					if isHiddenWatch(process) == hidden {
						selected = append(selected, process)
					}
				}
				return selected, err
			}
		}
		if err := stopProcesses("hidden Project Watch", find(true), 3*time.Second); err != nil {
			t.Errorf("stop hidden Project Watches spawned from %s: %v", root, err)
		}
		var leaked []isolatedHerdrServerProcess
		waitForCondition(5*time.Second, func() bool {
			leaked, _ = find(false)()
			return len(leaked) == 0
		})
		if len(leaked) > 0 {
			t.Errorf("test left processes running: %+v", leaked)
			if err := stopProcesses("spawned process", find(false), 3*time.Second); err != nil {
				t.Errorf("stop leaked processes spawned from %s: %v", root, err)
			}
		}
	})
}

var guardedFixtureRoots sync.Map

func fixtureSpawnedProcesses(root string) ([]isolatedHerdrServerProcess, error) {
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		resolvedRoot = root
	}
	return findSpawnedProcesses(func(environ []byte, cwd string) bool {
		return fixtureEnvironmentBelongsToRoot(environ, root, resolvedRoot) || pathWithinRoot(root, cwd) || pathWithinRoot(resolvedRoot, cwd)
	})
}

func isHiddenWatch(process isolatedHerdrServerProcess) bool {
	args := strings.Fields(process.Args)
	return len(args) == 2 && args[1] == "_daemon"
}
