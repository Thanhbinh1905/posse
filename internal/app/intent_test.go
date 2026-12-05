package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestIntentCrashHelperProcess(t *testing.T) {
	if os.Getenv("POSSE_INTENT_CRASH_HELPER") != "1" {
		return
	}
	ctx := context.Background()
	db, err := store.OpenAt(os.Getenv("POSSE_INTENT_CRASH_DB"))
	if err != nil {
		os.Exit(2)
	}
	intentID, _ := strconv.ParseInt(os.Getenv("POSSE_INTENT_CRASH_ID"), 10, 64)
	oldProcess, _ := strconv.Atoi(os.Getenv("POSSE_INTENT_CRASH_OWNER"))
	commandName := os.Getenv("POSSE_INTENT_CRASH_COMMAND")
	stepName := os.Getenv("POSSE_INTENT_CRASH_STEP")
	claimed, err := db.ClaimIntent(ctx, intentID, oldProcess, os.Getpid(), "child")
	if err != nil || !claimed {
		os.Exit(3)
	}
	intent := store.Intent{ID: intentID, ProcessID: os.Getpid(), Command: commandName}
	service := &Service{}
	err = service.runIntentStep(ctx, db, intent, stepName, func() error {
		return os.WriteFile(os.Getenv("POSSE_INTENT_CRASH_MARKER"), []byte("completed\n"), 0o600)
	})
	_ = db.Close()
	if err != nil {
		os.Exit(5)
	}
	os.Exit(0)
}

func TestFailedTeardownLockReleasesIntentForRetry(t *testing.T) {
	fixture, task, cfg := newMergedLocalTeardownFixture(t)
	fake := fixture.service.Herdr.(*herdr.Fake)
	snapshot := fake.SnapshotValue
	snapshot.Panes[1].Agent = ""
	adapter := &changingSnapshotAdapter{Fake: fake, snapshot: snapshot}
	adapter.snapshot.Panes = adapter.snapshot.Panes[:1]
	fixture.service.Herdr = adapter
	ctx := context.Background()
	root := t.TempDir()
	marker := filepath.Join(root, "pause")
	t.Setenv("POSSE_TEST_ROOT", root)
	t.Setenv("POSSE_INTENT_PAUSE_AT", "teardown:before:scratch.remove")
	t.Setenv("POSSE_INTENT_PAUSE_FILE", marker)
	result := make(chan error, 1)
	go func() {
		_, err := fixture.service.teardownTask(ctx, fixture.db, fixture.project, cfg, task, false, "")
		result <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); ; {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			select {
			case err := <-result:
				t.Fatalf("Teardown ended before scratch.remove: %v", err)
			default:
				t.Fatal("Teardown did not reach scratch.remove")
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	lock, err := acquireFileLock(ctx, fixture.db.Path+".mount-lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := os.WriteFile(marker+".continue", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err == nil || !strings.Contains(err.Error(), "timed out acquiring") {
		t.Fatalf("Teardown with a held mount lock returned %v, want lock timeout", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	intent, err := fixture.db.IntentByTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("lock-timeout Teardown did not retain retry state: %v", err)
	}
	if !strings.HasPrefix(intent.Step, "retryable:") {
		t.Fatalf("lock-timeout Teardown intent step = %q, want retryable", intent.Step)
	}
	if _, err := fixture.service.teardownTask(ctx, fixture.db, fixture.project, cfg, task, false, ""); err != nil {
		t.Fatalf("manual Teardown retry after lock timeout: %v", err)
	}
}

func TestRetryableTeardownIntentCanBeClaimedWhenOwnerAlive(t *testing.T) {
	fixture, task, cfg := newMergedLocalTeardownFixture(t)
	ctx := context.Background()
	owner := exec.Command("sleep", "60")
	if err := owner.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Process.Kill(); _ = owner.Wait() }()
	if err := fixture.db.StartIntent(ctx, fixture.project.ID, task.ID, "teardown", "started", `{"discard":false}`, owner.Process.Pid); err != nil {
		t.Fatal(err)
	}
	intent, err := fixture.db.IntentByTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := markTeardownIntentRetryable(ctx, fixture.db, intent); err != nil {
		t.Fatal(err)
	}
	fake := fixture.service.Herdr.(*herdr.Fake)
	snapshot := fake.SnapshotValue
	snapshot.Panes[1].Agent = ""
	adapter := &changingSnapshotAdapter{Fake: fake, snapshot: snapshot}
	adapter.snapshot.Panes = adapter.snapshot.Panes[:1]
	fixture.service.Herdr = adapter
	if _, err := fixture.service.teardownTask(ctx, fixture.db, fixture.project, cfg, task, false, ""); err != nil {
		t.Fatalf("manual Teardown could not claim retryable intent owned by live Watch process: %v", err)
	}
}

func TestTaskIntentClaimWaitsForSandboxStateLock(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", filepath.Join(t.TempDir(), "repo"), "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Lock test"})
	if err != nil {
		t.Fatal(err)
	}
	lock, err := acquireFileLock(ctx, db.Path+".mount-lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	service := testService(home, nil)
	started := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		close(started)
		_, err := service.startTaskIntent(ctx, db, project.ID, taskID, "teardown")
		result <- err
	}()
	<-started
	select {
	case err := <-result:
		t.Fatalf("Task intent claim bypassed the Sandbox-state lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if _, err := db.IntentByTask(ctx, taskID); err != nil {
		t.Fatalf("serialized Task intent was not recorded: %v", err)
	}
}

func TestTeardownHelperStopRunsOnceWithoutRewindingLegacyIntent(t *testing.T) {
	ctx := context.Background()
	for _, step := range []string{"done:approval.record", "done:sandbox.stop"} {
		t.Run(step, func(t *testing.T) {
			db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
			if err != nil {
				t.Fatal(err)
			}
			taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Legacy teardown"})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.StartIntent(ctx, project.ID, taskID, "teardown", step, marshalJSON(discardIntentPayload{Discard: true}), os.Getpid()); err != nil {
				t.Fatal(err)
			}
			intent, err := db.IntentByTask(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			called := 0
			service := &Service{}
			stop := func() error { called++; return nil }
			if err := service.runIntentStep(ctx, db, intent, "task.helpers.stop", stop); err != nil {
				t.Fatal(err)
			}
			current, err := db.IntentByTask(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			if called != 1 || current.Step != step {
				t.Fatalf("helper stop called %d times and intent step became %q; want once and preserved %q", called, current.Step, step)
			}
			var payload discardIntentPayload
			if err := json.Unmarshal([]byte(current.PayloadJSON), &payload); err != nil {
				t.Fatal(err)
			}
			if !payload.TaskHelpersStopped {
				t.Fatal("legacy intent did not record completed helper shutdown")
			}
			if err := service.runIntentStep(ctx, db, intent, "task.helpers.stop", stop); err != nil {
				t.Fatal(err)
			}
			if called != 1 {
				t.Fatalf("helper stop ran %d times after replay, want once", called)
			}
		})
	}
}

func TestTeardownResumesCandidateCleanupAfterLegacyScratchStep(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Legacy teardown"})
	if err != nil {
		t.Fatal(err)
	}
	step := "done:scratch.remove"
	if err := db.StartIntent(ctx, project.ID, taskID, "teardown", step, marshalJSON(discardIntentPayload{Discard: true}), os.Getpid()); err != nil {
		t.Fatal(err)
	}
	intent, err := db.IntentByTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	called := 0
	service := &Service{}
	if err := service.runIntentStep(ctx, db, intent, "candidates.remove", func() error { called++; return nil }); err != nil {
		t.Fatal(err)
	}
	current, err := db.IntentByTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if called != 1 || current.Step != step {
		t.Fatalf("candidate cleanup called %d times and intent step became %q; want once without rewinding %q", called, current.Step, step)
	}
}

func TestIntentProcessAliveChecksBootAndStartTime(t *testing.T) {
	bootID, startTime, err := store.ProcessIdentityForPID(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	intent := store.Intent{ProcessID: os.Getpid(), ProcessBootID: bootID, ProcessStartTime: startTime}
	if !intentProcessAlive(intent) {
		t.Fatal("current process with matching boot id and start time was reported dead")
	}
	intent.ProcessBootID = "different-boot"
	if intentProcessAlive(intent) {
		t.Fatal("PID reuse from another boot was reported alive")
	}
	intent.ProcessBootID = bootID
	intent.ProcessStartTime = "different-start"
	if intentProcessAlive(intent) {
		t.Fatal("PID reuse with a different process start time was reported alive")
	}
}

func TestIntentCrashHookExitsAfterPersistingCompletedStep(t *testing.T) {
	ctx := context.Background()
	checkpoints := map[string][]string{
		"start":           {"scratch.create", "sandbox.acquire", "pane.open", "pane.record", "scratch.environment", "repository.prepare", "agent.sequence", "agent.record", "pane.label", "agent.start", "brief.write", "launch.write", "branch-author.handoff", "agent.prompt", "pane.metadata", "task.working"},
		"merge --execute": {"gate.record", "task.merging", "notice.create", "approval.record", "merge", "merged_ref.record", "task.merged"},
		"teardown":        {"approval.record", "discard.capture", "process.stop", "panes.close", "sandbox.stop", "report.attachments", "candidates.remove", "scratch.remove", "sandbox.release", "branch.remove", "task.torn_down"},
		"relaunch":        {"git.inspect", "pane.open", "agent.stop", "pane.label", "scratch.environment", "agent.sequence", "agent.record", "pane.metadata", "agent.start", "relaunch.write", "agent.prompt", "task.working", "task.progress"},
	}
	dbPath := filepath.Join(t.TempDir(), "posse.db")
	var taskID int64
	var projectID int64
	seq := 1
	for commandName, steps := range checkpoints {
		for _, stepName := range steps {
			db, err := store.OpenAt(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			if projectID == 0 {
				project, err := db.CreateProject(ctx, "shop", "/repo", "main")
				if err != nil {
					t.Fatal(err)
				}
				projectID = project.ID
			}
			taskID, err = db.CreateTask(ctx, projectID, store.Task{Seq: seq, Type: "change", Title: "crash", MergeMode: "local"})
			if err != nil {
				t.Fatal(err)
			}
			owner := os.Getpid()
			if err := db.StartIntent(ctx, projectID, taskID, commandName, "started", `{}`, owner); err != nil {
				t.Fatal(err)
			}
			intent, err := db.IntentByTask(ctx, taskID)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "side-effect")
			command := exec.Command(os.Args[0], "-test.run=^TestIntentCrashHelperProcess$")
			command.Env = append(os.Environ(),
				"POSSE_INTENT_CRASH_HELPER=1",
				"POSSE_INTENT_CRASH_DB="+dbPath,
				"POSSE_INTENT_CRASH_ID="+strconv.FormatInt(intent.ID, 10),
				"POSSE_INTENT_CRASH_OWNER="+strconv.Itoa(owner),
				"POSSE_INTENT_CRASH_MARKER="+marker,
				"POSSE_INTENT_CRASH_COMMAND="+commandName,
				"POSSE_INTENT_CRASH_STEP="+stepName,
				"POSSE_INTENT_CRASH_AT="+commandName+":"+stepName,
			)
			output, err := command.CombinedOutput()
			var exitError *exec.ExitError
			if !errors.As(err, &exitError) || exitError.ExitCode() != 86 {
				t.Fatalf("%s at %s crash helper exit = %v, output=%s", commandName, stepName, err, output)
			}
			if contents, err := os.ReadFile(marker); err != nil || string(contents) != "completed\n" {
				t.Fatalf("%s at %s side effect did not complete before process exit: %q, %v", commandName, stepName, contents, err)
			}
			db, err = store.OpenAt(dbPath)
			if err != nil {
				t.Fatal(err)
			}
			intent, err = db.IntentByTask(ctx, taskID)
			if err != nil || intent.Step != "done:"+stepName || intent.ProcessID == owner {
				t.Fatalf("%s at %s checkpoint was not durable after process death: %#v, %v", commandName, stepName, intent, err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			seq++
		}
	}
}
