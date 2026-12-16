//go:build e2e && linux

package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func e2eTaskScope(pid int, home string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(home)))
	prefix := "posse-" + hex.EncodeToString(sum[:6]) + "-"
	contents, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return ""
	}
	for _, segment := range strings.Split(strings.TrimSpace(string(contents)), "/") {
		if strings.HasPrefix(segment, prefix) && strings.HasSuffix(segment, ".scope") {
			return segment
		}
	}
	return ""
}

func readPIDFile(t *testing.T, path string) int {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(contents)))
	if err != nil || pid <= 1 {
		t.Fatalf("PID in %s = %q: %v", path, contents, err)
	}
	return pid
}

func TestTeardownStopsDetachedTaskServer(t *testing.T) {
	f := newWorkerTabsFixture(t)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	if err := probe.Close(); err != nil {
		t.Fatal(err)
	}
	serverScript := fmt.Sprintf(`import os, socket, sys, time
root = sys.argv[1]
reference = open(sys.argv[2], "rb")
os.chdir("/")
s = socket.socket()
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind(("127.0.0.1", %d))
s.listen()
open(os.path.join(root, "detached-server.ready"), "w").close()
while True:
    connection, _ = s.accept()
    connection.close()
`, port)
	if err := os.WriteFile(filepath.Join(f.root, "detached-server.py"), []byte(serverScript), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "launch-detached-server"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "check-task-env"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	processes := map[string]teardownFixtureProcess{}
	t.Cleanup(func() {
		cleanupTeardownFixtureProcesses(t, f.root, []string{"detached-server", "unmarked-daemon"}, processes)
	})
	task := f.start(t, "t1", "Detached Worker server", "detached-worker-server")
	if !waitForCondition(10*time.Second, func() bool {
		_, serverErr := os.Stat(filepath.Join(f.root, "detached-server.ready"))
		_, daemonErr := os.Stat(filepath.Join(f.root, "unmarked-daemon.pid"))
		return serverErr == nil && daemonErr == nil
	}) {
		t.Fatal("Worker's detached processes did not start")
	}
	if !waitForCondition(5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(f.root, "task-environment"))
		return err == nil
	}) {
		t.Fatal("fake Worker did not record its Task environment")
	}
	environment, err := os.ReadFile(filepath.Join(f.root, "task-environment"))
	if err != nil {
		t.Fatal(err)
	}
	values := strings.Split(strings.TrimSpace(string(environment)), "\t")
	expectedScratch := filepath.Join(f.home, "scratch", "shop", fmt.Sprintf("t%d", task.Seq))
	expectedCache := filepath.Join(f.home, "cache", "worker-go-build")
	if len(values) != 7 || values[0] != expectedScratch || values[1] != expectedScratch || values[2] != expectedScratch || values[3] != expectedScratch || values[4] != expectedScratch || values[5] != task.ContainmentMarker || values[6] != expectedCache || task.ContainmentMarker == "" {
		t.Fatalf("Worker Task environment = %#v, Task = %#v; want every temp variable set to %s, the recorded marker, and shared Posse GOCACHE %s", values, task, expectedScratch, expectedCache)
	}
	pid := readPIDFile(t, filepath.Join(f.root, "detached-server.pid"))
	daemonPID := readPIDFile(t, filepath.Join(f.root, "unmarked-daemon.pid"))
	for name, processPID := range map[string]int{"detached-server": pid, "unmarked-daemon": daemonPID} {
		bootID, startTime, err := store.ProcessIdentityForPID(processPID)
		if err != nil {
			t.Fatal(err)
		}
		processes[name] = teardownFixtureProcess{PID: processPID, BootID: bootID, StartTime: startTime}
	}
	scope := e2eTaskScope(pid, f.home)
	if !strings.HasSuffix(scope, fmt.Sprintf("-shop-t%d.scope", task.Seq)) {
		t.Fatalf("detached server PID %d is not in its Task scope: %q", pid, scope)
	}
	if got := e2eTaskScope(daemonPID, f.home); got != scope {
		t.Fatalf("unmarked daemon PID %d is in scope %q, want Task scope %q", daemonPID, got, scope)
	}
	if environ, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", daemonPID)); err != nil || strings.Contains(string(environ), "POSSE_TASK_ID=") {
		t.Fatalf("unmarked daemon environment = %q, %v; want no Task marker", environ, err)
	}
	if filepath.Clean(processCWD(daemonPID)) != filepath.Clean(task.WorktreePath) {
		t.Fatalf("unmarked daemon cwd = %q, want the Sandbox %q", processCWD(daemonPID), task.WorktreePath)
	}
	if connection, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err != nil {
		t.Fatalf("detached server did not accept connections before Teardown: %v", err)
	} else {
		_ = connection.Close()
	}
	if filepath.Clean(processCWD(pid)) != "/" {
		t.Fatalf("detached server kept a Sandbox working directory: %q", processCWD(pid))
	}

	markTaskReported(t, f, task)
	f.exitWorker(t, "t1")
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("Teardown failed: %s", output)
	}
	for name, process := range processes {
		if teardownFixtureProcessRunning(process) {
			t.Fatalf("%s PID %d survived Teardown: cwd=%q", name, process.PID, processCWD(process.PID))
		}
	}
	connection, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
	if err == nil {
		_ = connection.Close()
		t.Fatalf("Teardown left the Worker's detached server listening on port %d", port)
	}
	state, err := exec.Command("systemctl", "--user", "show", "--property", "LoadState", "--value", scope).Output()
	if err != nil || strings.TrimSpace(string(state)) != "not-found" {
		t.Fatalf("Task scope %s after Teardown: LoadState=%q err=%v", scope, state, err)
	}
	if current := f.task(t, "t1"); legacyState(current) != stateTornDown {
		t.Fatalf("Task after Teardown = %s", current.State)
	}
}
