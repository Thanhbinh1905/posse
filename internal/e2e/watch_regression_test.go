//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func watchPanes(t *testing.T, client *herdr.Client) []herdr.Pane {
	t.Helper()
	snapshot, err := client.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var panes []herdr.Pane
	for _, pane := range snapshot.Panes {
		if pane.Label == "posse:shop:watch" {
			panes = append(panes, pane)
		}
	}
	return panes
}

// watchPIDs lists the Posse daemon and foreground poll-only Watch processes
// that belong to this fixture.
func watchPIDs(root string) []int {
	entries, _ := os.ReadDir("/proc")
	var pids []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		processRoot := filepath.Join("/proc", entry.Name())
		stat, err := os.ReadFile(filepath.Join(processRoot, "stat"))
		if err != nil {
			continue // The process exited between ReadDir and inspection.
		}
		if closeParen := strings.LastIndexByte(string(stat), ')'); closeParen >= 0 {
			fields := strings.Fields(string(stat[closeParen+1:]))
			if len(fields) > 0 && fields[0] == "Z" {
				continue // An exited zombie is not a running Watch.
			}
		}
		cmdline, _ := os.ReadFile(filepath.Join(processRoot, "cmdline"))
		args := strings.Split(strings.TrimRight(string(cmdline), "\x00"), "\x00")
		if len(args) < 2 || args[1] != "_daemon" && (args[1] != "watch" || !strings.Contains(string(cmdline), "--poll-only")) {
			continue
		}
		environ, _ := os.ReadFile(filepath.Join(processRoot, "environ"))
		if fixtureHasPOSSEHome(environ, root) {
			pids = append(pids, pid)
		}
	}
	return pids
}

func stopFixtureWatchRuntimes(root string) error {
	stop := func(signal syscall.Signal) error {
		for _, pid := range watchPIDs(root) {
			if err := syscall.Kill(pid, signal); err != nil && err != syscall.ESRCH {
				return fmt.Errorf("signal fixture Watch %d with %s: %w", pid, signal, err)
			}
		}
		return nil
	}
	if err := stop(syscall.SIGTERM); err != nil {
		return err
	}
	if waitForCondition(3*time.Second, func() bool { return len(watchPIDs(root)) == 0 }) {
		return nil
	}
	if err := stop(syscall.SIGKILL); err != nil {
		return err
	}
	if !waitForCondition(2*time.Second, func() bool { return len(watchPIDs(root)) == 0 }) {
		return fmt.Errorf("fixture poll-only Watches remain: %v", watchPIDs(root))
	}
	return nil
}

func TestFixtureCleanupStopsDirectPollOnlyWatch(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	if err := stopFixtureWatchRuntimes(f.root); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(f.binary, "watch", "--poll-only")
	command.Dir, command.Env = f.repo, f.env
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatalf("start direct fixture Watch: %v", err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
			_ = command.Wait()
		}
	}()
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(f.root)) == 1 }) {
		t.Fatalf("direct poll-only Watch did not start: %v", watchPIDs(f.root))
	}
	if err := stopFixtureWatchRuntimes(f.root); err != nil {
		t.Fatal(err)
	}
	_ = command.Wait() // SIGTERM is an expected exit after fixture cleanup.
	waited = true
	if got := watchPIDs(f.root); len(got) != 0 {
		t.Fatalf("fixture poll-only Watches survived cleanup: %v", got)
	}
	if err := stopFixtureWatchRuntimes(f.root); err != nil {
		t.Fatalf("repeated fixture Watch cleanup was not idempotent: %v", err)
	}
}

func TestWatchDoesNotOpenLoginShellOrVisiblePane(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixtureWithSlowLoginShell(t)
	defer f.db.Close()
	client := herdr.NewWithEnv("herdr", f.env)
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(f.root)) == 1 }) {
		t.Fatalf("hidden Project watch did not start: %v", watchPIDs(f.root))
	}
	if panes := watchPanes(t, client); len(panes) != 0 {
		t.Fatalf("Watch opened visible panes: %#v", panes)
	}
	if starts := lineCount(filepath.Join(f.root, "slow-login-starts")); starts != 0 {
		t.Fatalf("hidden watch started %d login shells", starts)
	}
}

func lineCount(path string) int {
	contents, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	return strings.Count(string(contents), "started\n")
}

func TestHiddenWatchRuntimeDeliversNoticesWhenLeadHasNoWait(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixtureWithLead(t, true)
	defer f.db.Close()
	client := herdr.NewWithEnv("herdr", f.env)
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(f.root)) == 1 }) {
		t.Fatalf("hidden Project watch did not start: %v", watchPIDs(f.root))
	}
	if _, err := client.Run(context.Background(), "pane", "report-agent", f.project.LeadPaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
		t.Fatalf("mark idle Lead: %v", err)
	}
	other, err := createTab(client, f.project.HerdrWorkspaceID, f.repo, "fixture:other")
	if err != nil {
		t.Fatalf("create unfocused pane: %v", err)
	}
	if _, err := client.Call(context.Background(), "pane.focus", map[string]any{"pane_id": other.RootPane.PaneID}); err != nil {
		t.Fatalf("unfocus Lead: %v", err)
	}
	noticeID, err := f.db.CreateNotice(context.Background(), store.Notice{ProjectID: f.project.ID, Kind: "task_done", Summary: "Worker finished"})
	if err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(10*time.Second, func() bool {
		return noticeDeliveredAt(t, f.db, f.project.ID, noticeID) != 0
	}) {
		notices, _ := f.db.Notices(context.Background(), f.project.ID, false)
		t.Fatalf("hidden watch did not deliver a Notice without a Lead-side wait: %#v", notices)
	}
	contents, err := os.ReadFile(filepath.Join(f.root, "lead-prompts.log"))
	if err != nil || !strings.Contains(string(contents), "Worker finished") {
		t.Fatalf("hidden watch did not wake the idle Lead: %s (%v)", contents, err)
	}
}

func noticeDeliveredAt(t *testing.T, db *store.DB, projectID, noticeID int64) int64 {
	t.Helper()
	notices, err := db.Notices(context.Background(), projectID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.ID == noticeID {
			return notice.DeliveredAt
		}
	}
	return 0
}

func TestWatchRestartsAfterHerdrRestart(t *testing.T) {
	t.Parallel()
	checkWatchRestore(t, false)
}

func TestWatchRestartsWithoutRecordedGeneration(t *testing.T) {
	t.Parallel()
	checkWatchRestore(t, true)
}

func checkWatchRestore(t *testing.T, clearGeneration bool) {
	t.Helper()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	client := herdr.NewWithEnv("herdr", f.env)
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(f.root)) == 1 }) {
		t.Fatal("hidden watch missing before Herdr restart")
	}
	if len(watchPanes(t, client)) != 0 {
		t.Fatal("Project has a visible Watch pane before Herdr restart")
	}
	if clearGeneration {
		if _, err := f.db.ExecContext(context.Background(), `DELETE FROM project_runtime WHERE project_id=?`, f.project.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := client.StopIsolatedServer(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(5*time.Second, func() bool {
		_, err := client.Snapshot(context.Background())
		return err != nil
	}) {
		t.Fatal("isolated Herdr server remained available after stop")
	}
	startServer(t, client)
	env := f.env
	for _, key := range []string{"HERDR_PANE_ID", "HERDR_WORKSPACE_ID", "HERDR_TAB_ID"} {
		env = setEnv(env, key, "")
	}
	command := exec.Command(f.binary, "up", "--all")
	command.Dir, command.Env = f.repo, env
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("up --all after Herdr restart: %v\n%s", err, output)
	}
	if !waitForCondition(15*time.Second, func() bool { return len(watchPIDs(f.root)) == 1 }) {
		t.Fatalf("hidden watch missing after Herdr restart: %v\n%s", watchPIDs(f.root), output)
	}
	if panes := watchPanes(t, client); len(panes) != 0 {
		t.Fatalf("Herdr restart restored %d visible Watch panes: %#v", len(panes), panes)
	}
}

func TestConcurrentWatchTeardownRaisesNoFalseReason(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	brief := filepath.Join(f.root, "watch-follow-up.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR follow-up\ndone_when: committed change exists\n---\nMake a PR change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.startAndComplete(t, brief, "t1")
	runPosse(t, f.binary, f.repo, f.leadEnv, "merge", "t1")
	candidate := f.mustTask(t, "t1")
	merge := f.mergeOnLocalOrigin(t, candidate, "t1")
	f.writeGraphQL(t, "pr1", "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", merge, candidate.GatedSHA)
	showAfterActiveTeardown(t, f, "t1")
	assertNoValidationFixRound(t, f, "t1", "gate")
	assertNoValidationFixRound(t, f, "t1", "freshness")
	notices, err := f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "teardown_incomplete" {
			t.Errorf("state=%s false reason: %s", f.mustTask(t, "t1").State, notice.Summary)
		}
	}
}

func TestPassiveWatchLeavesCommandBoundaryIntentsForNormalRecovery(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(f.root)) == 1 }) {
		t.Fatalf("Project watch did not start: %v", watchPIDs(f.root))
	}
	ctx := context.Background()
	for sequence, command := range []string{"merge --execute", "teardown"} {
		taskID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{
			Seq: sequence + 1, Type: "change", Title: command, MergeMode: "local",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.db.StartIntent(ctx, f.project.ID, taskID, command, "started", `{}`, 2147483000+sequence); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(3 * time.Second)
	intents, err := f.db.Intents(ctx, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 2 {
		t.Fatalf("passive Watch recovered command-boundary intents: %#v", intents)
	}
}

// startFixtureDaemon starts the Posse daemon of the fixture home directly, as
// `posse up` would; it never creates a systemd unit.
func startFixtureDaemon(t *testing.T, binary, dir string, env []string) {
	t.Helper()
	command := exec.Command(binary, "_daemon")
	command.Dir, command.Env = dir, env
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		t.Fatalf("start fixture daemon: %v", err)
	}
	go func() { _ = command.Wait() }()
	t.Cleanup(func() { _ = command.Process.Signal(syscall.SIGTERM) })
	home := envValue(env, "POSSE_HOME")
	if !waitForCondition(10*time.Second, func() bool { return daemon.Running(home) == command.Process.Pid }) {
		t.Fatalf("fixture daemon did not take its lock in %s", home)
	}
}
