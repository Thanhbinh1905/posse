//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// queuedAdmissionFixture holds t1 in the only Worker slot and queues t2 behind
// it. No hidden Project watch runs, so only the test's commands admit t2.
type queuedAdmissionFixture struct {
	*workerTabsFixture
}

func newQueuedAdmissionFixture(t *testing.T) queuedAdmissionFixture {
	t.Helper()
	return queueBehindSlot(t, newWorkerTabsFixtureWithManualWatchOwner(t))
}

// queueBehindSlot fills the only Worker slot of f with t1 and queues t2.
func queueBehindSlot(t *testing.T, f *workerTabsFixture) queuedAdmissionFixture {
	t.Helper()
	config := "[lead]\nkind = \"claude\"\n\n[defaults]\ndelivery = \"local\"\nauto_teardown = \"never\"\nmax_workers = 1\n\n[profiles.deep]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	f.start(t, "t1", "Holds the slot", "holds-slot")
	brief := filepath.Join(f.root, "queued.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Queued worker\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "queued-worker", "--queue"); !strings.Contains(output, "queued") {
		t.Fatalf("start --queue did not queue: %s", output)
	}
	f.waitState(t, "t2", store.StateQueued)
	return queuedAdmissionFixture{f}
}

// freeSlot tears t1 down, which makes room for the queued t2.
func (f queuedAdmissionFixture) freeSlot(t *testing.T) {
	t.Helper()
	f.fail(t, "t1")
	f.exitWorker(t, "t1")
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1", "--discard", "--user-approved", "User approved the queued admission test")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("teardown did not free the slot: %s", output)
	}
	if task := f.task(t, "t2"); task.State != store.StateQueued {
		t.Fatalf("t2 left the queue before any command reconciled: %#v", task.State)
	}
}

func (f queuedAdmissionFixture) heldSandboxes(t *testing.T, taskID int64) int {
	t.Helper()
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sandboxes, err := db.Sandboxes(context.Background(), f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	held := 0
	for _, sandbox := range sandboxes {
		if sandbox.TaskID == taskID && sandbox.State == "held" {
			held++
		}
	}
	return held
}

// TestQueuedTaskAdmittedAtFreedSlotStarts queues a Task at capacity, frees the
// slot by Teardown and expects the next command to admit and start it.
func TestQueuedTaskAdmittedAtFreedSlotStarts(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	runPosse(t, f.binary, f.repo, f.leadEnv, "list")
	f.waitState(t, "t2", store.StateWorking)
	if task := f.task(t, "t2"); task.Launches != 1 || task.PaneID == "" {
		t.Fatalf("admitted Task did not launch its Worker: %#v", task)
	}
}

func TestQueuedTaskCanReviseProfileBeforeAdmission(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	config := "[lead]\nkind = \"claude\"\n\n[defaults]\ndelivery = \"local\"\nauto_teardown = \"never\"\nmax_workers = 1\n\n[profiles.deep]\nkind = \"claude\"\n\n[profiles.fast]\nkind = \"claude\"\nmodel = \"fast-model\"\n\n[dispatch.default]\nuse = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(f.root, "dependent.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Dependent worker\ndone_when: the test tears it down\nafter: t1:landed\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "dependent-worker", "--queue"); !strings.Contains(output, "queued") {
		t.Fatalf("start --queue did not queue dependent Task: %s", output)
	}
	f.waitState(t, "t3", store.StateQueued)
	before := f.task(t, "t3")
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "queue", "profile", "t3", "--profile", "fast"); !strings.Contains(output, "profile: fast") {
		t.Fatalf("queue profile did not report selected Profile: %s", output)
	}
	revised := f.task(t, "t3")
	beforePlan, err := before.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	afterPlan, err := revised.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	if revised.ID != before.ID || revised.Seq != before.Seq || revised.State != store.StateQueued || afterPlan.Launch.ProfileName != "fast" || afterPlan.Launch.Profile.Model != "fast-model" || afterPlan.Review != beforePlan.Review || !reflect.DeepEqual(afterPlan.Grants, beforePlan.Grants) || !reflect.DeepEqual(afterPlan.Dependencies, beforePlan.Dependencies) {
		t.Fatalf("profile revision changed unrelated queued plan fields: before=%#v after=%#v", beforePlan, afterPlan)
	}
	runPosseExpectingFailure(t, f.workerTabsFixture, f.repo, f.leadEnv, "profile_unknown", "queue", "profile", "t3", "--profile", "missing")
	unchanged := f.task(t, "t3")
	unchangedPlan, err := unchanged.AdmittedPlan()
	if err != nil || unchanged.PlanRevision != revised.PlanRevision || unchangedPlan.Launch.ProfileName != "fast" {
		t.Fatalf("failed revision changed the admitted plan: task=%#v plan=%#v err=%v", unchanged, unchangedPlan, err)
	}
	f.freeSlot(t)
	runPosse(t, f.binary, f.repo, f.leadEnv, "list")
	f.waitState(t, "t2", store.StateWorking)
	f.fail(t, "t2")
	f.exitWorker(t, "t2")
	runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t2", "--discard", "--user-approved", "User approved the queued admission test")
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "queue", "prerequisites", "t3", "--clear")
	if !strings.Contains(output, "t3") {
		t.Fatalf("clear unmet prerequisite: %s", output)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "list")
	f.waitState(t, "t3", store.StateWorking)
	runPosseExpectingFailure(t, f.workerTabsFixture, f.repo, f.leadEnv, "task_not_queued", "queue", "profile", "t3", "--profile", "deep")
	launched, err := f.task(t, "t3").AdmittedPlan()
	if err != nil || launched.Launch.ProfileName != "fast" {
		t.Fatalf("admission did not use revised frozen Profile: plan=%#v err=%v", launched, err)
	}
}

func TestMovedQueuedTaskIsAdmittedFirst(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	brief := filepath.Join(f.root, "later.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Later worker\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "later-worker", "--queue"); !strings.Contains(output, "queued") {
		t.Fatalf("start --queue did not queue t3: %s", output)
	}
	f.waitState(t, "t3", store.StateQueued)
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "queue", "move", "t3"); !strings.Contains(output, "t3") {
		t.Fatalf("queue move did not move t3: %s", output)
	}
	laterBrief := filepath.Join(f.root, "latest.md")
	if err := os.WriteFile(laterBrief, []byte("---\ntype: change\ntitle: Latest worker\ndone_when: the test tears it down\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", laterBrief, "--name", "latest-worker", "--queue"); !strings.Contains(output, "queued") {
		t.Fatalf("start --queue did not queue t4: %s", output)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	queuedIDs, err := db.QueuedTaskIDs(t.Context(), f.projectID)
	db.Close()
	if err != nil || len(queuedIDs) != 3 {
		t.Fatalf("queued order=%v err=%v", queuedIDs, err)
	}
	for i, want := range []int64{f.task(t, "t3").ID, f.task(t, "t2").ID, f.task(t, "t4").ID} {
		if queuedIDs[i] != want {
			t.Fatalf("queued order=%v, want t3, t2, t4", queuedIDs)
		}
	}
	runPosseExpectingFailure(t, f.workerTabsFixture, f.repo, f.leadEnv, "queued", "queue", "move", "t1")
	f.freeSlot(t)
	runPosse(t, f.binary, f.repo, f.leadEnv, "list")
	f.waitState(t, "t3", store.StateWorking)
	if task := f.task(t, "t2"); task.State != store.StateQueued {
		t.Fatalf("moving t3 changed relative order: t2 state=%s", task.State)
	}
}

// TestQueuedTaskAdmittedByOneWatchPoll frees the slot and runs no reconciling
// command; a single Project watch poll must admit and start the queued Task.
func TestQueuedTaskAdmittedByOneWatchPoll(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	runPosse(t, f.binary, f.repo, setEnv(f.leadEnv, "POSSE_WATCH_TOKEN", ""), "watch", "--poll-only", "--timeout", "1")
	if task := f.task(t, "t2"); task.State == store.StateQueued {
		t.Fatalf("one watch poll left t2 queued with a free Worker slot: %#v", task.State)
	}
	f.waitState(t, "t2", store.StateWorking)
}

func TestWatchAdmitsQueuedTaskAfterDoneWorkerReleasesSlot(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixtureWithManualWatchOwner(t)
	t.Cleanup(func() { _ = f.db.Close() })
	runPosse(t, f.binary, f.repo, f.leadEnv, "config", "set", "defaults.max_workers", "1")
	brief := filepath.Join(f.root, "change.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Change\ndone_when: committed change exists\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := f.startAndComplete(t, brief, "t1")
	head := strings.TrimSpace(gitTest(t, f.env, done.WorktreePath, "rev-parse", "HEAD"))
	f.writeGraphQLPulls(t, fakePull{alias: "pr1", state: "OPEN", checks: "PENDING", review: "REVIEW_REQUIRED", mergeable: "MERGEABLE", head: head})
	runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "queued-change", "--queue")
	watchEnv := setEnv(f.leadEnv, "POSSE_WATCH_TOKEN", "")
	runPosse(t, f.binary, f.repo, watchEnv, "watch", "--poll-only", "--timeout", "1")
	if queued := f.mustTask(t, "t2"); queued.State != store.StateQueued || queued.SandboxID != 0 || queued.PaneID != "" || queued.Branch != "" {
		t.Fatalf("Watch admitted t2 while done t1 still held its slot: state=%s sandbox=%d pane=%q branch=%q", queued.State, queued.SandboxID, queued.PaneID, queued.Branch)
	}
	if show := runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t2"); !strings.Contains(show, "waiting for a Worker slot: 1 in use (max_workers=1)") {
		t.Errorf("queue wait did not name the configured limit: %s", show)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "pr", "release", "t1", "--policy", "release"); !strings.Contains(output, "sandbox_released: true") {
		t.Fatalf("release did not free t1's Sandbox: %s", output)
	}
	if count, err := f.db.ActiveWorkerCount(t.Context(), f.project.ID); err != nil || count != 0 {
		t.Fatalf("after release, slot accounting = %d, want 0: %v", count, err)
	}
	runPosse(t, f.binary, f.repo, watchEnv, "watch", "--poll-only", "--timeout", "1")
	if queued := f.mustTask(t, "t2"); queued.State == store.StateQueued {
		t.Fatalf("Watch left t2 queued after t1 released its Worker and Sandbox:\n%s", runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t2"))
	}
	f.waitTaskState(t, "t2", store.StateWorking)
	if active := f.mustTask(t, "t2"); active.Launches != 1 || active.SandboxID == 0 || active.PaneID == "" {
		t.Fatalf("Watch did not launch exactly one Worker with a Sandbox: launches=%d sandbox=%d pane=%q", active.Launches, active.SandboxID, active.PaneID)
	}
}

// TestHeldProjectWatchPollNamesTheGenerationBlocker records a Herdr generation
// the live server no longer has, as a missed `posse up --all` leaves it, with a
// block episode already three minutes old. The held Project stays inert per
// ADR 0035, but one watch poll raises one Notice naming the cause, and the
// queued Task's wait_reason shows it.
func TestHeldProjectWatchPollNamesTheGenerationBlocker(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	// A Herdr restart stops the Lead, so the Project stays held rather than
	// adopting the current generation.
	killServer(t, f.server)
	f.server = startServer(t, f.client)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.SetProjectServerStartedAt(ctx, f.projectID, "1:1"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordReconcileBlock(ctx, f.projectID, "earlier pass", time.Now().Add(-3*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	watchEnv := setEnv(f.leadEnv, "POSSE_WATCH_TOKEN", "")
	for range 2 {
		runPosse(t, f.binary, f.repo, watchEnv, "watch", "--poll-only", "--timeout", "1")
	}
	if task := f.task(t, "t2"); task.State != store.StateQueued {
		t.Fatalf("a held Project admitted t2: %#v", task.State)
	}
	notices, err := db.Notices(ctx, f.projectID, false)
	if err != nil {
		t.Fatal(err)
	}
	var blocked []string
	for _, notice := range notices {
		if notice.Kind == "reconcile_blocked" {
			blocked = append(blocked, notice.Summary)
		}
	}
	if len(blocked) != 1 || !strings.Contains(blocked[0], "replaced the recorded 1:1; run `posse up --all`") {
		t.Fatalf("held watch polls raised reconcile_blocked Notices %q, want one naming the generation", blocked)
	}
	show := runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t2")
	if !strings.Contains(show, "waiting for Project reconciliation") || !strings.Contains(show, "posse up --all") {
		t.Fatalf("held wait_reason does not name the blocker: %s", show)
	}
}

// TestQueuedTaskStartSurvivesKilledCaller kills the foreground command that
// admitted t2 while the start is under way. The start runs detached, so t2
// still reaches working.
func TestQueuedTaskStartSurvivesKilledCaller(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	marker := filepath.Join(f.root, "queued-start-paused")
	caller := exec.Command(f.binary, "list")
	caller.Dir = f.repo
	caller.Env = setEnv(setEnv(f.leadEnv, "POSSE_INTENT_PAUSE_AT", "start:after:pane.record"), "POSSE_INTENT_PAUSE_FILE", marker)
	caller.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var output bytes.Buffer
	caller.Stdout, caller.Stderr = &output, &output
	if err := caller.Start(); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(30*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		t.Fatalf("queued start never reached its pause: %s", output.String())
	}
	if task := f.task(t, "t2"); task.State != store.StateSpawning || task.PaneID == "" {
		t.Fatalf("t2 was not mid-start: %#v", task)
	}
	// The User interrupting the Lead kills the foreground command's group.
	if err := syscall.Kill(-caller.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = caller.Wait()
	if err := os.WriteFile(marker+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.waitState(t, "t2", store.StateWorking)
	if task := f.task(t, "t2"); task.Launches != 1 {
		t.Fatalf("detached start did not launch the Worker: %#v", task)
	}
}

// TestInterruptedQueuedStartIsCleanedUp crashes the start right after Posse
// opened t2's pane, which then holds only its own shell. Recovery fails t2 with
// a visible reason, closes that pane and releases the Sandbox.
func TestInterruptedQueuedStartIsCleanedUp(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	f.freeSlot(t)
	crash := exec.Command(f.binary, "list")
	crash.Dir, crash.Env = f.repo, setEnv(f.leadEnv, "POSSE_INTENT_CRASH_AT", "start:after:pane.record")
	_, _ = crash.CombinedOutput()
	list := runPosse(t, f.binary, f.repo, f.leadEnv, "list")
	f.waitState(t, "t2", store.StateFailed)
	crashed := f.task(t, "t2")
	if crashed.PaneID == "" || crashed.Launches != 0 {
		t.Fatalf("start did not crash after opening its pane: %#v", crashed)
	}
	for _, unwanted := range []string{"cleanup failed", "release failed", "shutdown failed"} {
		if strings.Contains(list, unwanted) || strings.Contains(runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t2"), unwanted) {
			t.Fatalf("cleanup of the shell-only pane failed (%q): %s", unwanted, list)
		}
	}
	show := runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t2")
	if !strings.Contains(show, "reason: start was interrupted before its Worker started") {
		t.Fatalf("show omitted the recorded failure reason: %s", show)
	}
	for _, pane := range f.snapshot(t).Panes {
		if pane.PaneID == crashed.PaneID {
			t.Fatalf("pane %s Posse opened is still open", pane.PaneID)
		}
	}
	if held := f.heldSandboxes(t, crashed.ID); held != 0 {
		t.Fatalf("failed start still holds %d Sandbox(es)", held)
	}
}

// TestShowFullRendersBriefInputsAsText expects frozen Brief inputs as readable
// text, not as a decimal byte array.
func TestShowFullRendersBriefInputsAsText(t *testing.T) {
	t.Parallel()
	f := newQueuedAdmissionFixture(t)
	show := runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t2", "--full")
	if !strings.Contains(show, "title: Queued worker") || strings.Contains(show, "bytes[") {
		t.Fatalf("show --full did not render the Brief input as text: %s", show)
	}
}
