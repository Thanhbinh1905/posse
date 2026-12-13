package app

import (
	"bufio"
	"context"
	"github.com/thanhbinh1905/posse/internal/store"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestWatchProcessListingRecognizesLeadWatchersRenamedBinariesAndDefaultHome(t *testing.T) {
	listing := "21 /nix/store/posse/bin/posse watch --quiet-routine HERDR_PANE_ID=w1:p1 POSSE_HOME=/tmp/shop HOME=/tmp PWD=/tmp/shop\n" +
		"22 /usr/local/bin/posse watch --ack 9 HOME=/home/user POSSE_HOME=/home/user/.posse PWD=/repo\n" +
		"23 /usr/local/bin/renamed-posse watch --poll-only POSSE_HOME=/tmp/shop HOME=/tmp\n" +
		"24 /usr/local/bin/unrelated watch --poll-only POSSE_HOME=/tmp/shop HOME=/tmp\n"
	isPosse := func(path string) bool {
		name := filepath.Base(path)
		return name == "posse" || name == "renamed-posse"
	}
	processes := watchProcessesInListingWithVerifier(listing, "/tmp/shop", isPosse)
	if len(processes) != 2 {
		t.Fatalf("found %d watches, want the matching-home Lead and renamed poll-only binary: %#v", len(processes), processes)
	}
	if processes[0].PID != 21 || processes[0].Kind != "lead" || !processes[0].QuietRoutine || processes[0].PaneID != "w1:p1" {
		t.Fatalf("Lead watcher = %#v", processes[0])
	}
	if processes[1].PID != 23 || processes[1].Kind != "watch" || !processes[1].PollOnly {
		t.Fatalf("renamed poll-only watcher = %#v", processes[1])
	}
	if _, found := watchFromArgs(25, []string{"/bin/sh", "-c", "posse watch --poll-only"}, map[string]string{"POSSE_HOME": "/tmp/shop"}, "/tmp/shop"); found {
		t.Fatal("matched a shell whose command text contains a Watch invocation")
	}
	if _, found := watchFromArgs(26, []string{"/tmp/renamed-posse", "watch", "--poll-only"}, map[string]string{"POSSE_HOME": "/tmp/shop"}, "/tmp/shop"); !found {
		t.Fatal("missed the renamed binary's CLI argument pattern")
	}
	if hook, found := watchFromArgs(27, []string{"/usr/local/bin/posse", "_claude-stop"}, map[string]string{"POSSE_HOME": "/tmp/shop", "HERDR_PANE_ID": "w1:p1"}, "/tmp/shop"); !found || hook.Kind != "lead" || hook.PollOnly {
		t.Fatalf("Claude Stop hook is not discoverable for fallback, down and update: %#v %v", hook, found)
	}
	if got := processHome(map[string]string{"HOME": "/home/user"}); got != "/home/user/.posse" {
		t.Fatalf("default process home = %q", got)
	}
	defaultHome := watchProcessesInListingWithVerifier("24 /usr/local/bin/posse watch HOME=/home/user PWD=/repo\n", "/home/user/.posse", func(path string) bool { return filepath.Base(path) == "posse" })
	if len(defaultHome) != 1 || defaultHome[0].Kind != "lead" {
		t.Fatalf("default-home Lead watcher = %#v", defaultHome)
	}
}

func TestWatchProjectDiscoveryMatchesNestedWorkingDirectory(t *testing.T) {
	project := store.Project{Name: "shop", Root: "/workspace/shop", LeadPaneID: "w1:p1"}
	if !processBelongsToProject(watchProcess{WorkingDir: "/workspace/shop/tools"}, project) {
		t.Fatal("watch from a Project subdirectory was not matched")
	}
	if processBelongsToProject(watchProcess{WorkingDir: "/workspace/shopping"}, project) {
		t.Fatal("watch from a sibling path was matched")
	}
}

func TestLiveLeadWatchExcludesPollOnlyAndOtherProjects(t *testing.T) {
	project := store.Project{Root: "/workspace/shop", HerdrWorkspaceID: "w1", LeadPaneID: "w1:p1"}
	pid := os.Getpid()
	if liveLeadWatch(project, []watchProcess{{PID: pid, PaneID: "w1:p2", WorkingDir: project.Root, PollOnly: true}}) {
		t.Fatal("poll-only Project process is not the Lead delivery watcher")
	}
	if liveLeadWatch(project, []watchProcess{{PID: pid, PaneID: "w1:p4", WorkingDir: "/workspace/other"}}) {
		t.Fatal("other Project's watcher in the same workspace is not this Lead's watcher")
	}
	if !liveLeadWatch(project, []watchProcess{{PID: pid, PaneID: "w1:p1", WorkingDir: project.Root}}) {
		t.Fatal("live Lead watcher was not detected")
	}
	if liveLeadWatch(project, []watchProcess{{PID: -1, PaneID: "w1:p1", WorkingDir: project.Root}}) {
		t.Fatal("dead watcher blocked the typed fallback")
	}
}

func TestStopWatchesRefusesUnverifiedExecutableIdentity(t *testing.T) {
	command := exec.Command("/bin/sh", "-c", "trap '' TERM; printf 'ready\\n'; while :; do :; done")
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("process readiness = %q, %v", line, err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	_, err = stopWatchProcesses(context.Background(), t.TempDir(), []watchProcess{{PID: command.Process.Pid, Project: "shop", Kind: "lead"}})
	if err == nil {
		t.Fatal("stopWatchProcesses accepted a process without verified executable identity")
	}
	if !watchPIDRunning(command.Process.Pid) {
		t.Fatalf("refusing the unverified process still terminated PID %d", command.Process.Pid)
	}
}

func TestStopWatchesIgnoresProcessThatExitedBeforeStop(t *testing.T) {
	command := exec.Command("/bin/sh", "-c", "sleep 30")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	pid := command.Process.Pid
	if !watchPIDRunning(pid) {
		t.Fatal("test process did not start")
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = command.Wait() // The killed process exits with a signal status.

	_, err := stopWatchProcesses(context.Background(), t.TempDir(), []watchProcess{{
		PID:        pid,
		Executable: watchExecutableIdentity{Path: "/proc/exited/exe", Inode: 1},
		Project:    "shop",
		Kind:       "lead",
	}})
	if err != nil {
		t.Fatalf("stopping an already exited Watch: %v", err)
	}
}

func TestStopWatchesEscalatesToSIGKILL(t *testing.T) {
	previousVerifier := watchExecutableVerifier
	watchExecutableVerifier = func(string) bool { return true }
	t.Cleanup(func() { watchExecutableVerifier = previousVerifier })
	previousGracePeriod := watchStopGracePeriod
	watchStopGracePeriod = 50 * time.Millisecond
	t.Cleanup(func() { watchStopGracePeriod = previousGracePeriod })
	command := exec.Command("/bin/sh", "-c", "trap '' TERM; printf 'ready\\n'; while :; do :; done")
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("SIGTERM-ignoring process readiness = %q, %v", line, err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	})
	executable, ok := inspectWatchExecutable(command.Process.Pid)
	if !ok {
		t.Fatal("could not inspect the test process executable")
	}
	processes, err := stopWatchProcesses(context.Background(), t.TempDir(), []watchProcess{{PID: command.Process.Pid, Executable: executable, Project: "shop", Kind: "lead"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(processes) != 1 || !processes[0].ForceKilled || watchPIDRunning(command.Process.Pid) {
		t.Fatalf("SIGTERM-ignoring process was not killed: %#v", processes)
	}
}

func TestSystemWatchProcessesSkipsEnvironmentOfNonWatchProcesses(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("reads the Linux process table")
	}
	root := t.TempDir()
	process := filepath.Join(root, "4242")
	if err := os.Mkdir(process, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(process, "cmdline"), []byte("sleep\x00600\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A FIFO without a writer blocks a read forever, so discovery hangs if it
	// reads the environment of a process that is not a Watch command.
	if err := syscall.Mkfifo(filepath.Join(process, "environ"), 0o600); err != nil {
		t.Fatal(err)
	}
	previous := watchProcRoot
	watchProcRoot = root
	t.Cleanup(func() { watchProcRoot = previous })
	done := make(chan error, 1)
	go func() {
		_, err := systemWatchProcesses(t.TempDir())
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("discovery read the environment of a non-Watch process")
	}
}

func TestWatchStopReasonReportsExternalSignal(t *testing.T) {
	home := t.TempDir()
	if got := watchStopReason(home, os.Getpid()); got != "external_signal" {
		t.Fatalf("Watch stop reason = %q, want external_signal when no Posse stop marker exists", got)
	}
}

func TestProcessHomeFollowsTheHomePointer(t *testing.T) {
	userHome := t.TempDir()
	data := filepath.Join(userHome, "data")
	xdg := filepath.Join(userHome, "xdg")
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(xdg, "posse"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xdg, "posse", "home"), []byte(data+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := processHome(map[string]string{"HOME": userHome, "XDG_CONFIG_HOME": xdg}); got != data {
		t.Fatalf("pointer process home = %q, want %q", got, data)
	}
	if got := processHome(map[string]string{"HOME": userHome, "XDG_CONFIG_HOME": xdg, "POSSE_HOME": "/explicit"}); got != "/explicit" {
		t.Fatalf("explicit process home = %q", got)
	}
}
