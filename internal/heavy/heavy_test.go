package heavy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunWaitsForSlotAcrossHomes(t *testing.T) {
	lockDir := filepath.Join(t.TempDir(), "runtime", "posse", "heavy")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	first, err := acquire(context.Background(), lockDir, "cpu", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := tryAcquire(lockDir, "cpu", 1)
	if err != nil {
		t.Fatal(err)
	}
	if second != nil {
		t.Fatal("second home acquired an occupied machine-wide slot")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err = tryAcquire(lockDir, "cpu", 1)
	if err != nil {
		t.Fatal(err)
	}
	if second == nil {
		t.Fatal("slot remained occupied after its holder exited")
	}
	second.Close()
}

func TestHeavySubprocess(t *testing.T) {
	if os.Getenv("POSSE_HEAVY_HELPER") != "1" {
		return
	}
	_ = Run(context.Background(), "cpu", []string{"sh", "-c", os.Getenv("POSSE_HEAVY_SCRIPT")}, os.Stdout, os.Stderr)
}

func TestCommandsFromSeparateHomesShareMachineSlot(t *testing.T) {
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	logPath := filepath.Join(root, "order")
	start := func(home, script string) *exec.Cmd {
		configHome := filepath.Join(root, home+"-config")
		configDir := filepath.Join(configHome, "posse")
		if err := os.MkdirAll(configDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(configDir, "machine.toml"), []byte("[heavy]\ncpu_slots = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(os.Args[0], "-test.run=^TestHeavySubprocess$")
		for _, value := range os.Environ() {
			key, _, _ := strings.Cut(value, "=")
			if key == "POSSE_HEAVY_HELPER" || key == "POSSE_HEAVY_SCRIPT" || key == "POSSE_HEAVY_LOCK_DIR" || key == "POSSE_TEST_LOG" || key == "XDG_RUNTIME_DIR" || key == "XDG_CONFIG_HOME" || key == "POSSE_HOME" || key == "POSSE_TASK_ID" || key == "POSSE_TASK_SEQ" || key == "POSSE_PROJECT" {
				continue
			}
			cmd.Env = append(cmd.Env, value)
		}
		cmd.Env = append(cmd.Env, "POSSE_HEAVY_HELPER=1", "POSSE_HEAVY_SCRIPT="+script, "XDG_RUNTIME_DIR="+runtimeDir, "XDG_CONFIG_HOME="+configHome, "POSSE_HOME="+filepath.Join(root, home), "POSSE_TEST_LOG="+logPath)
		return cmd
	}
	first := start("home-one", `printf 'first-start\n' >> "$POSSE_TEST_LOG"; sleep 0.4; printf 'first-end\n' >> "$POSSE_TEST_LOG"`)
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(75 * time.Millisecond)
	second := start("home-two", `printf 'second-start\n' >> "$POSSE_TEST_LOG"`)
	output, err := second.CombinedOutput()
	if err != nil {
		t.Fatalf("second heavy command: %v\n%s", err, output)
	}
	if err := first.Wait(); err != nil {
		t.Fatalf("first heavy command: %v", err)
	}
	order, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(order)); strings.Join(got, " ") != "first-start first-end second-start" {
		t.Fatalf("command order = %q", got)
	}
	if !strings.Contains(string(output), "waited") {
		t.Fatalf("second command did not report wait time: %s", output)
	}
}

func TestWaitersAreServedInArrivalOrderAcrossProjects(t *testing.T) {
	lockDir := configureHeavyProcessTest(t)
	release := filepath.Join(filepath.Dir(filepath.Dir(lockDir)), "release")
	t.Setenv("POSSE_TEST_RELEASE", release)
	holder := startHeavyProcess(t, `printf 'holder-start\n' >> "$POSSE_TEST_LOG"; while [ ! -e "$POSSE_TEST_RELEASE" ]; do sleep 0.01; done; printf 'holder-end\n' >> "$POSSE_TEST_LOG"`)
	processes := []*exec.Cmd{holder}
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0o600)
		for _, process := range processes {
			if process.Process != nil && process.ProcessState == nil {
				_ = process.Process.Signal(syscall.SIGCONT)
			}
		}
		for _, process := range processes {
			if process.Process != nil && process.ProcessState == nil {
				_ = process.Wait()
			}
		}
	})
	waitForHolder(t, lockDir, holder.Process.Pid)
	first := startHeavyProcessForProject(t, "project-one", `printf 'first\n' >> "$POSSE_TEST_LOG"`)
	processes = append(processes, first)
	waitForWaiter(t, lockDir, "project-one")
	if first.Process.Pid <= 1 {
		t.Fatalf("unsafe waiter pid %d", first.Process.Pid)
	}
	stopWaiterAfterQueueGateReleased(t, lockDir, first)
	second := startHeavyProcessForProject(t, "project-two", `printf 'second\n' >> "$POSSE_TEST_LOG"`)
	processes = append(processes, second)
	waitForWaiter(t, lockDir, "project-two")
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(350 * time.Millisecond)
	if err := first.Process.Signal(syscall.SIGCONT); err != nil {
		t.Fatal(err)
	}
	if err := holder.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(); err != nil {
		t.Fatal(err)
	}
	order, err := os.ReadFile(os.Getenv("POSSE_TEST_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(order)); strings.Join(got, " ") != "holder-start holder-end first second" {
		t.Fatalf("command order = %q", got)
	}
}

func TestAcquireContextCancelsWhileQueueGateIsHeld(t *testing.T) {
	lockDir := configureHeavyProcessTest(t)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	gate, err := os.OpenFile(filepath.Join(lockDir, "queue.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_EX); err != nil {
		gate.Close()
		t.Fatal(err)
	}
	holder, err := tryAcquire(lockDir, "cpu", 1)
	if err != nil {
		gate.Close()
		t.Fatal(err)
	}
	if holder == nil {
		gate.Close()
		t.Fatal("could not occupy CPU slot")
	}
	defer holder.Close()
	defer gate.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		file, _, err := Acquire(ctx, "cpu", "test")
		if file != nil {
			_ = file.Close()
		}
		result <- err
	}()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire error = %v, want context deadline", err)
		}
	case <-ctx.Done():
		select {
		case err := <-result:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Acquire error = %v, want context deadline", err)
			}
			return
		case <-time.After(100 * time.Millisecond):
		}
		if err := gate.Close(); err != nil {
			t.Fatal(err)
		}
		err := <-result
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Acquire error after releasing gate = %v, want context deadline", err)
		}
		t.Fatal("Acquire did not cancel while queue gate was held")
	}
}

func TestAcquirePublishesWaiterAfterTakingQueueGate(t *testing.T) {
	lockDir := configureHeavyProcessTest(t)
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	gate, err := os.OpenFile(filepath.Join(lockDir, "queue.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_EX); err != nil {
		gate.Close()
		t.Fatal(err)
	}
	result := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		file, _, err := Acquire(context.Background(), "cpu", "test")
		if file != nil {
			_ = file.Close()
		}
		result <- err
	}()
	<-started
	time.Sleep(50 * time.Millisecond)
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		_ = gate.Close()
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "wait-") && strings.HasSuffix(entry.Name(), ".json") {
			_ = gate.Close()
			<-result
			t.Fatalf("waiter %s was published before acquiring queue gate", entry.Name())
		}
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
}

func TestKilledJobGroupFreesSlot(t *testing.T) {
	lockDir := configureHeavyProcessTest(t)
	wrapper := startHeavyProcess(t, "sleep 60")
	holder := waitForHolder(t, lockDir, wrapper.Process.Pid)
	if holder.PID <= 1 {
		t.Fatalf("unsafe job pid %d", holder.PID)
	}
	if err := syscall.Kill(-holder.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = wrapper.Wait()
	file := waitForSlot(t, lockDir)
	file.Close()
}

func TestWrapperKilledLeavesChildSlotHeldUntilChildExits(t *testing.T) {
	lockDir := configureHeavyProcessTest(t)
	wrapper := startHeavyProcess(t, "sleep 60")
	holder := waitForHolder(t, lockDir, wrapper.Process.Pid)
	if holder.PID <= 1 || wrapper.Process.Pid <= 1 {
		t.Fatalf("unsafe wrapper or child pid: wrapper=%d child=%d", wrapper.Process.Pid, holder.PID)
	}
	cleanupChild := true
	defer func() {
		if cleanupChild {
			_ = syscall.Kill(-holder.PID, syscall.SIGKILL)
		}
	}()
	if err := syscall.Kill(wrapper.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = wrapper.Wait()
	if file, err := tryAcquire(lockDir, "cpu", 1); err != nil || file != nil {
		if file != nil {
			file.Close()
		}
		t.Fatalf("slot freed while child pid %d was still running, file=%v err=%v", holder.PID, file, err)
	}
	if summary := strings.Join(HolderSummary(), "\n"); !strings.Contains(summary, fmt.Sprintf("pid %d", holder.PID)) {
		t.Fatalf("holder status omitted surviving child pid %d: %s", holder.PID, summary)
	}
	if err := syscall.Kill(-holder.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	cleanupChild = false
	file := waitForSlot(t, lockDir)
	file.Close()
}

func configureHeavyProcessTest(t *testing.T) string {
	t.Helper()
	t.Setenv(LockDirEnv, "")
	root := t.TempDir()
	runtimeDir := filepath.Join(root, "runtime")
	configHome := filepath.Join(root, "config")
	configDir := filepath.Join(configHome, "posse")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "machine.toml"), []byte("[heavy]\ncpu_slots = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("POSSE_HOME", filepath.Join(root, "home"))
	t.Setenv("POSSE_TEST_LOG", filepath.Join(root, "order"))
	return filepath.Join(runtimeDir, "posse", "heavy")
}

func startHeavyProcess(t *testing.T, script string) *exec.Cmd {
	return startHeavyProcessForProject(t, "project", script)
}

func startHeavyProcessForProject(t *testing.T, project, script string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHeavySubprocess$")
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if key == "POSSE_HEAVY_HELPER" || key == "POSSE_HEAVY_SCRIPT" || key == "POSSE_HEAVY_LOCK_DIR" || key == "XDG_RUNTIME_DIR" || key == "XDG_CONFIG_HOME" || key == "POSSE_HOME" || key == "POSSE_PROJECT" || key == "POSSE_TASK_SEQ" {
			continue
		}
		cmd.Env = append(cmd.Env, value)
	}
	cmd.Env = append(cmd.Env, "POSSE_HEAVY_HELPER=1", "POSSE_HEAVY_SCRIPT="+script, "XDG_RUNTIME_DIR="+os.Getenv("XDG_RUNTIME_DIR"), "XDG_CONFIG_HOME="+os.Getenv("XDG_CONFIG_HOME"), "POSSE_HOME="+os.Getenv("POSSE_HOME"), "POSSE_PROJECT="+project, "POSSE_TASK_SEQ="+project)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func waitForHolder(t *testing.T, lockDir string, wrapperPID int) record {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(filepath.Join(lockDir, "cpu-0.json"))
		if err == nil {
			var holder record
			if json.Unmarshal(data, &holder) == nil && holder.PID > 1 && holder.PID != wrapperPID {
				return holder
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("heavy command did not publish its holder record")
	return record{}
}

func waitForWaiter(t *testing.T, lockDir, project string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		entries, _ := os.ReadDir(lockDir)
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), "wait-") {
				continue
			}
			data, _ := os.ReadFile(filepath.Join(lockDir, entry.Name()))
			var waiting record
			if json.Unmarshal(data, &waiting) == nil && waiting.Project == project {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("project %s did not publish a waiter record", project)
}

func stopWaiterAfterQueueGateReleased(t *testing.T, lockDir string, waiter *exec.Cmd) {
	t.Helper()
	gate, err := os.OpenFile(filepath.Join(lockDir, "queue.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err = syscall.Flock(int(gate.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			t.Fatalf("lock waiter queue gate: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("waiter queue gate stayed locked")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := waiter.Process.Signal(syscall.SIGSTOP); err != nil {
		_ = syscall.Flock(int(gate.Fd()), syscall.LOCK_UN)
		t.Fatalf("stop first waiter: %v", err)
	}
	if err := syscall.Flock(int(gate.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlock waiter queue gate: %v", err)
	}
}

func waitForSlot(t *testing.T, lockDir string) *os.File {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		file, err := tryAcquire(lockDir, "cpu", 1)
		if err != nil {
			t.Fatal(err)
		}
		if file != nil {
			return file
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("slot remained held after the job exited")
	return nil
}

func TestWaiterSummaryIncludesProjectTaskAndWaitTime(t *testing.T) {
	root := t.TempDir()
	t.Setenv(LockDirEnv, "")
	t.Setenv("XDG_RUNTIME_DIR", root)
	dir := filepath.Join(root, "posse", "heavy")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	waiting := record{PID: os.Getpid(), Project: "project", Task: "t42", Since: time.Now().Add(-3 * time.Second)}
	data, err := json.Marshal(waiting)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "wait-test.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if err := Run(context.Background(), "status", nil, &output, &output); err != nil {
		t.Fatal(err)
	}
	got := output.String()
	if !strings.Contains(got, "project t42 waiting 3s") {
		t.Fatalf("waiter status = %q", got)
	}
}

func TestSlotsReadsMachineOverrides(t *testing.T) {
	configHome := t.TempDir()
	configDir := filepath.Join(configHome, "posse")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "machine.toml"), []byte("[heavy]\ncpu_slots = 1\nreviewer_slots = 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", configHome)
	if got, err := slots("cpu"); err != nil || got != 1 {
		t.Fatalf("CPU slots = %d, %v, want 1", got, err)
	}
	if got, err := slots("reviewer"); err != nil || got != 2 {
		t.Fatalf("reviewer slots = %d, %v, want 2", got, err)
	}
}

func TestSlotCountUsesProcessorDefaultAndOverrides(t *testing.T) {
	if got := defaultSlots("cpu", 12); got != 2 {
		t.Fatalf("default CPU slots = %d, want 2", got)
	}
	if got := defaultSlots("cpu", 4); got != 1 {
		t.Fatalf("small CPU slots = %d, want 1", got)
	}
	if got := defaultSlots("reviewer", 12); got != 1 {
		t.Fatalf("reviewer slots = %d, want 1", got)
	}
}

func TestHeavyCommandParsesClassAndCommand(t *testing.T) {
	statusClass, statusCommand, err := HeavyCommand([]string{"--status"})
	if err != nil || statusClass != "status" || len(statusCommand) != 0 {
		t.Fatalf("status command = %q %q %v", statusClass, statusCommand, err)
	}
	class, command, err := HeavyCommand([]string{"--class", "reviewer", "--", "printf", "ok"})
	if err != nil {
		t.Fatal(err)
	}
	if class != "reviewer" || len(command) != 2 || command[0] != "printf" {
		t.Fatalf("parsed command = %q %q", class, command)
	}
	if _, _, err := HeavyCommand([]string{"printf", "ok"}); err == nil {
		t.Fatal("accepted a command without --")
	}
}
