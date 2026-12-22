package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestMergeTeardownWaitRefusesOtherAction(t *testing.T) {
	fixture, task, cfg := newMergedLocalTeardownFixture(t)
	if err := fixture.db.StartAction(context.Background(), fixture.project.ID, task.ID, "start", "started", "{}", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := fixture.service.teardownTaskAndWait(context.Background(), fixture.db, fixture.project, cfg, task, "", teardownOptions{}); err == nil || !strings.Contains(err.Error(), "active action") {
		t.Fatalf("merged teardown did not refuse another Task command: %v", err)
	}
}

func TestConcurrentCLIReportsTeardownInProgressInsteadOfMerged(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateDone)
	defer f.db.Close()
	ctx := context.Background()
	if err := declareForTest(ctx, f.db, f.task.ID, "merging"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, f.db, f.task.ID, "merged"); err != nil {
		t.Fatal(err)
	}
	if err := f.db.StartAction(ctx, f.project.ID, f.task.ID, "teardown", "sandbox.stop", "{}", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	intent, err := f.db.ActionByTask(ctx, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	previous := teardownWaitTimeout
	teardownWaitTimeout = 750 * time.Millisecond
	defer func() { teardownWaitTimeout = previous }()
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := waitForActiveTeardowns(limited, f.db, f.project.ID); err == nil || !strings.Contains(err.Error(), "Teardown is in progress") {
		t.Fatalf("half-torn-down Task was presented as merged: %v", err)
	}
	if err := f.db.FinishAction(ctx, intent.ID, intent.ProcessID); err != nil {
		t.Fatal(err)
	}
	if err := waitForActiveTeardowns(ctx, f.db, f.project.ID); err != nil {
		t.Fatal(err)
	}
}

func TestWatchMaintenanceTreatsActiveTeardownAsRoutine(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateDone)
	defer f.db.Close()
	ctx := context.Background()
	if err := declareForTest(ctx, f.db, f.task.ID, "merging"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, f.db, f.task.ID, "merged"); err != nil {
		t.Fatal(err)
	}
	owner := exec.Command("sleep", "30")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Process.Kill(); _ = owner.Wait() }()
	if err := f.db.StartAction(ctx, f.project.ID, f.task.ID, "teardown", "sandbox.stop", "{}", owner.Process.Pid); err != nil {
		t.Fatal(err)
	}
	previous := teardownWaitTimeout
	teardownWaitTimeout = 200 * time.Millisecond
	defer func() { teardownWaitTimeout = previous }()
	if err := f.service.maintainProjectWatch(ctx, f.db, f.project); err != nil {
		t.Fatalf("a Teardown in progress failed Watch maintenance: %v", err)
	}
	notices, err := f.db.Notices(ctx, f.project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "pr_watch_failing" {
			t.Fatalf("a Teardown in progress raised %#v", notice)
		}
	}
}

func TestMergedTeardownRetriesAfterFailedOwner(t *testing.T) {
	fixture, task, cfg := newMergedLocalTeardownFixture(t)
	fake := fixture.service.Herdr.(*herdr.Fake)
	fake.SnapshotValue.Panes = nil
	ctx := context.Background()
	owner := exec.Command("sleep", "30")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Process.Kill(); _ = owner.Wait() }()
	if err := fixture.db.StartAction(ctx, fixture.project.ID, task.ID, "teardown", "started", "{}", owner.Process.Pid); err != nil {
		t.Fatal(err)
	}
	intent, err := fixture.db.ActionByTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = fixture.db.FailAction(ctx, intent, errors.New("simulated busy lock"))
	}()
	_, completedElsewhere, err := fixture.service.teardownTaskAndWait(ctx, fixture.db, fixture.project, cfg, task, "", teardownOptions{})
	if err != nil || completedElsewhere {
		t.Fatalf("merged Teardown after its owner stopped: completedElsewhere=%t err=%v", completedElsewhere, err)
	}
	current, err := fixture.db.TaskByID(ctx, fixture.project.ID, task.ID)
	if err != nil || current.State != store.StateClosed {
		t.Fatalf("Task after Teardown retry = %s, %v", current.State, err)
	}
}

func TestMergedTeardownRunsPastWaitLimit(t *testing.T) {
	fixture, task, _ := newMergedLocalTeardownFixture(t)
	fake := fixture.service.Herdr.(*herdr.Fake)
	snapshot := fake.SnapshotValue
	snapshot.Panes[1].Agent = ""
	adapter := &changingSnapshotAdapter{Fake: fake, snapshot: snapshot}
	adapter.snapshot.Panes = adapter.snapshot.Panes[:1]
	fixture.service.Herdr = adapter
	marker := filepath.Join(t.TempDir(), "pause")
	t.Setenv("POSSE_TEST_ROOT", t.TempDir())
	t.Setenv("POSSE_INTENT_PAUSE_AT", "teardown:after:process.stop")
	t.Setenv("POSSE_INTENT_PAUSE_FILE", marker)
	previous := teardownWaitTimeout
	teardownWaitTimeout = 50 * time.Millisecond
	defer func() { teardownWaitTimeout = previous }()
	type outcome struct {
		code   int
		output string
		stderr string
	}
	finished := make(chan outcome, 1)
	go func() {
		code, output, stderr := fixture.run("close", "t1")
		finished <- outcome{code, output, stderr}
	}()
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Teardown did not reach process.stop")
		}
		time.Sleep(teardownPollInterval)
	}
	time.Sleep(100 * time.Millisecond)
	if err := os.WriteFile(marker+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	out := <-finished
	if out.code != 0 || !strings.Contains(out.output, `state: torn-down`) {
		t.Fatalf("close after slow Teardown = %d %s %s", out.code, out.output, out.stderr)
	}
	current, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, task.ID)
	if err != nil || current.State != store.StateClosed {
		t.Fatalf("Task after slow Teardown = %s, %v", current.State, err)
	}
}

func TestMergedTeardownReturnsFailureAfterWaitLimit(t *testing.T) {
	fixture, task, cfg := newMergedLocalTeardownFixture(t)
	fake := fixture.service.Herdr.(*herdr.Fake)
	snapshot := fake.SnapshotValue
	snapshot.Panes[1].Agent = ""
	adapter := &changingSnapshotAdapter{Fake: fake, snapshot: snapshot}
	adapter.snapshot.Panes = adapter.snapshot.Panes[:1]
	fixture.service.Herdr = adapter
	marker := filepath.Join(t.TempDir(), "pause")
	t.Setenv("POSSE_TEST_ROOT", t.TempDir())
	t.Setenv("POSSE_INTENT_PAUSE_AT", "teardown:after:process.stop")
	t.Setenv("POSSE_INTENT_PAUSE_FILE", marker)
	previous := teardownWaitTimeout
	teardownWaitTimeout = 50 * time.Millisecond
	defer func() { teardownWaitTimeout = previous }()
	finished := make(chan error, 1)
	go func() {
		_, _, err := fixture.service.teardownTaskAndWait(context.Background(), fixture.db, fixture.project, cfg, task, "", teardownOptions{})
		finished <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Teardown did not reach process.stop")
		}
		time.Sleep(teardownPollInterval)
	}
	adapter.mu.Lock()
	adapter.snapshot.Panes = append(adapter.snapshot.Panes, snapshot.Panes[1])
	adapter.mu.Unlock()
	if err := os.WriteFile(marker+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err == nil || !strings.Contains(err.Error(), "remains open") {
		t.Fatalf("slow failed Teardown = %v, want pane verification failure", err)
	}
}

func TestTeardownCompletesSettledIntentOfLiveOwner(t *testing.T) {
	fixture, task, cfg := newMergedLocalTeardownFixture(t)
	ctx := context.Background()
	// The owner reached torn-down after this caller read the Task as merged,
	// then never finished its intent while its process stayed alive.
	owner := exec.Command("sleep", "30")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Process.Kill(); _ = owner.Wait() }()
	if err := fixture.db.StartAction(ctx, fixture.project.ID, task.ID, "teardown", "done:task.torn_down", `{"discard":false}`, owner.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, fixture.db, task.ID, "torn-down"); err != nil {
		t.Fatal(err)
	}
	result, err := fixture.service.teardownTask(ctx, fixture.db, fixture.project, cfg, task, false, "")
	if err != nil || !result.AlreadyTornDown {
		t.Fatalf("Teardown of a settled intent = %#v, %v", result, err)
	}
	if intent, err := fixture.db.ActionByTask(ctx, task.ID); !store.IsNotFound(err) {
		t.Fatalf("settled Teardown intent stayed active: %#v, %v", intent, err)
	}
}

func TestTeardownCommandCompletesSettledIntentOfTornDownTask(t *testing.T) {
	fixture, task, _ := newMergedLocalTeardownFixture(t)
	ctx := context.Background()
	owner := exec.Command("sleep", "30")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Process.Kill(); _ = owner.Wait() }()
	if err := fixture.db.StartAction(ctx, fixture.project.ID, task.ID, "teardown", "done:task.torn_down", `{"discard":false}`, owner.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, fixture.db, task.ID, "torn-down"); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := fixture.run("close", "t1"); code != 0 || !strings.Contains(output, "already_torn_down") {
		t.Fatalf("teardown of a torn-down Task = %d %s %s", code, output, stderr)
	}
	if intent, err := fixture.db.ActionByTask(ctx, task.ID); !store.IsNotFound(err) {
		t.Fatalf("settled Teardown intent stayed active: %#v, %v", intent, err)
	}
}

func TestConcurrentSameProcessTeardownsSerialize(t *testing.T) {
	fixture, task, cfg := newMergedLocalTeardownFixture(t)
	fake := fixture.service.Herdr.(*herdr.Fake)
	snapshot := fake.SnapshotValue
	snapshot.Panes[1].Agent = ""
	adapter := &changingSnapshotAdapter{Fake: fake, snapshot: snapshot}
	adapter.snapshot.Panes = adapter.snapshot.Panes[:1]
	fixture.service.Herdr = adapter
	ctx := context.Background()
	marker := filepath.Join(t.TempDir(), "pause")
	t.Setenv("POSSE_TEST_ROOT", t.TempDir())
	t.Setenv("POSSE_INTENT_PAUSE_AT", "teardown:after:process.stop")
	t.Setenv("POSSE_INTENT_PAUSE_FILE", marker)
	type outcome struct {
		result teardownResult
		err    error
	}
	teardown := func(results chan<- outcome) {
		result, err := fixture.service.teardownTask(ctx, fixture.db, fixture.project, cfg, task, false, "")
		results <- outcome{result, err}
	}
	first := make(chan outcome, 1)
	go teardown(first)
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			select {
			case got := <-first:
				t.Fatalf("first Teardown never reached process.stop: %v", got.err)
			default:
				t.Fatal("first Teardown never reached process.stop")
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	second := make(chan outcome, 1)
	go teardown(second)
	select {
	case got := <-second:
		t.Fatalf("second Teardown returned while the first held the Task: %v", got.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := os.WriteFile(marker+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	firstOutcome := <-first
	var secondOutcome outcome
	select {
	case secondOutcome = <-second:
	case <-time.After(30 * time.Second):
		t.Fatal("second Teardown never returned")
	}
	if firstOutcome.err != nil || secondOutcome.err != nil {
		t.Fatalf("concurrent Teardowns failed: first=%v second=%v", firstOutcome.err, secondOutcome.err)
	}
	if firstOutcome.result.AlreadyTornDown || !secondOutcome.result.AlreadyTornDown {
		t.Fatalf("second Teardown did not return the first result: first=%#v second=%#v", firstOutcome.result, secondOutcome.result)
	}
	notices, err := fixture.db.Notices(ctx, fixture.project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "teardown_incomplete" {
			t.Fatalf("concurrent Teardowns raised %#v", notice)
		}
	}
	current, err := fixture.db.TaskByID(ctx, fixture.project.ID, task.ID)
	if err != nil || current.State != store.StateClosed {
		t.Fatalf("Task after concurrent Teardowns = %s, %v", current.State, err)
	}
	if intent, err := fixture.db.ActionByTask(ctx, task.ID); !store.IsNotFound(err) {
		t.Fatalf("Teardown intent stayed active: %#v, %v", intent, err)
	}
}

func TestTaskCommandIgnoresAnotherTasksTeardown(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateDone)
	ctx := context.Background()
	otherID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{Seq: 2, Type: "change", Title: "Other Task", State: store.StateActive, MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		from, to store.State
		source   string
	}{{stateSpawning, stateWorking, "cli"}, {stateWorking, stateDone, "worker"}, {stateDone, stateMerging, "cli"}, {stateMerging, stateMerged, "cli"}} {
		if err := declareForTest(ctx, f.db, otherID, string(step.to)); err != nil {
			t.Fatal(err)
		}
	}
	owner := exec.Command("sleep", "30")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Process.Kill(); _ = owner.Wait() }()
	if err := f.db.StartAction(ctx, f.project.ID, otherID, "teardown", "sandbox.stop", "{}", owner.Process.Pid); err != nil {
		t.Fatal(err)
	}
	previous := teardownWaitTimeout
	teardownWaitTimeout = 200 * time.Millisecond
	defer func() { teardownWaitTimeout = previous }()
	if code, output, stderr := f.run("status", "t1"); code != 0 {
		t.Fatalf("show t1 failed on t2's Teardown: %d %s %s", code, output, stderr)
	}
	if code, output, stderr := f.run("status"); code != 0 || !strings.Contains(output, `state: tearing_down`) {
		t.Fatalf("list did not show t2 as tearing down while returning: %d %s %s", code, output, stderr)
	}
}
