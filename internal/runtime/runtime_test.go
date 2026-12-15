package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestReconcileRecordsUsageForWorkerWithMissingPane(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	ctx := context.Background()
	if _, err := db.NextTaskLaunch(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	observation := task.Observation()
	observation.AgentSession, observation.AgentSessionKind = `{"session_id":"ended-session"}`, "pi"
	if err := db.UpdateTaskObservation(ctx, task.ID, observation); err != nil {
		t.Fatal(err)
	}
	var observed store.Task
	recorder := func(_ context.Context, got store.Task) error {
		observed = got
		return nil
	}
	if err := reconcileSnapshot(ctx, db, project.ID, herdr.Snapshot{}, time.Now(), recorder); err != nil {
		t.Fatal(err)
	}
	if observed.ID != task.ID || observed.AgentSessionKind != "pi" || !strings.Contains(observed.AgentSession, "ended-session") {
		t.Fatalf("usage recorder saw Task session %q (%s), want ended session", observed.AgentSession, observed.AgentSessionKind)
	}
}

func TestReconcileObservationWritesReturnRetryableBusyUnderConcurrentWriter(t *testing.T) {
	db, project, first := createWorkingTask(t)
	defer db.Close()
	ctx := context.Background()
	tasks := []store.Task{first}
	for seq := 2; seq <= 4; seq++ {
		task := store.Task{Seq: seq, Type: "change", Title: fmt.Sprintf("Task %d", seq), MergeMode: "local", WorktreePath: first.WorktreePath, PaneID: fmt.Sprintf("w1:p%d", seq), PaneLabel: fmt.Sprintf("posse:shop:t%d", seq), HerdrWorkspaceID: "w1", AutonomyReview: "ask", AutonomyMerge: "ask"}
		id, err := db.CreateTask(ctx, project.ID, task)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Transition(ctx, id, store.StateSpawning, store.StateWorking, "cli", "agent ready"); err != nil {
			t.Fatal(err)
		}
		task.ID, task.ProjectID, task.State = id, project.ID, store.StateWorking
		tasks = append(tasks, task)
	}

	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()

	panes := make([]herdr.Pane, 0, len(tasks))
	for _, task := range tasks {
		panes = append(panes, herdr.Pane{PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, Label: task.PaneLabel, Agent: "claude", AgentStatus: "working"})
	}
	writeCtx, cancel := context.WithTimeout(ctx, ReconcileBudget)
	defer cancel()
	started := time.Now()
	err = ReconcileSnapshot(writeCtx, db, project.ID, herdr.Snapshot{ServerStartedAt: "generation-1", Panes: panes}, time.Now())
	if !store.IsBusy(err) {
		t.Fatalf("reconcile error = %v, want typed retryable store contention", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("reconcile still exposed context deadline: %v", err)
	}
	if elapsed := time.Since(started); elapsed >= ReconcileBudget {
		t.Fatalf("reconcile waited %s, want a result within its %s budget", elapsed, ReconcileBudget)
	}
	if got := strings.Count(err.Error(), "reconcile Task t"); got != len(tasks) {
		t.Fatalf("failed Task attributions = %d, want all %d Tasks: %v", got, len(tasks), err)
	}
}

func TestReconcileReAdoptsPaneByLabelAndHerdrIdleIsNotDone(t *testing.T) {
	db, project, _ := createWorkingTask(t)
	defer db.Close()
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{
		PaneID: "w2:p9", WorkspaceID: "w2", Label: "posse:shop:t1", Agent: "claude", AgentStatus: "done",
	}}}
	now := time.Now()
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, fake.SnapshotValue, now); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.PaneID != "w2:p9" || updated.HerdrWorkspaceID != "w2" {
		t.Fatalf("Task was not re-adopted by pane label: %#v", updated)
	}
	if updated.State != store.StateWorking {
		t.Fatalf("Herdr idle changed Task state to %q", updated.State)
	}
	if fake.CallCount("session.snapshot") != 0 {
		t.Fatal("ReconcileSnapshot unexpectedly called the adapter")
	}
}

func TestReconcileDoesNotRestoreStalePaneIDsAfterRecovery(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p3", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskLaunch(ctx, task.ID, task.WorktreePath, "w1", "w1:p2", task.PaneLabel, "recovered-agent"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectServerStartedAt(ctx, project.ID, "restored-generation"); err != nil {
		t.Fatal(err)
	}
	stale := herdr.Snapshot{ServerStartedAt: "pre-restart-generation", Panes: []herdr.Pane{
		{PaneID: "w1:p1", WorkspaceID: "w1", Label: task.PaneLabel, Agent: "claude", AgentStatus: "working"},
		{PaneID: "w1:p4", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "idle"},
	}}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, stale, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.PaneID != "w1:p2" {
		t.Fatalf("stale snapshot replaced the restored Worker pane: %#v, %v", updated, err)
	}
	currentProject, err := db.ProjectByID(ctx, project.ID)
	if err != nil || currentProject.LeadPaneID != "w1:p3" {
		t.Fatalf("stale snapshot replaced the restored Lead pane: %#v, %v", currentProject, err)
	}
}

func TestReconcileMarksUnrecoverableMissingPaneLost(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, herdr.Snapshot{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != store.StateLost || updated.WorktreePath != task.WorktreePath {
		t.Fatalf("unrecoverable missing Worker was not marked lost: task=%#v", updated)
	}
}

func TestReconcileWaitsBeforeMarkingMissingGroupedWorkerLost(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p2", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskLaunch(ctx, task.ID, task.WorktreePath, "w2", "w2:p1", task.PaneLabel, "test-agent"); err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByID(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Millisecond)
	snapshot := herdr.Snapshot{}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, snapshot, now); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != store.StateWorking || updated.AgentAbsentSince != now.UnixMilli() || updated.WorktreePath != task.WorktreePath {
		t.Fatalf("missing grouped Worker did not receive a recovery grace period: task=%#v", updated)
	}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, snapshot, now.Add(AgentAbsentGrace-time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	updated, err = db.Task(ctx, project.ID, "t1")
	if err != nil || updated.State != store.StateWorking {
		t.Fatalf("grouped Worker was marked lost before the grace period: task=%#v err=%v", updated, err)
	}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, snapshot, now.Add(AgentAbsentGrace)); err != nil {
		t.Fatal(err)
	}
	updated, err = db.Task(ctx, project.ID, "t1")
	if err != nil || updated.State != store.StateLost || updated.WorktreePath != task.WorktreePath {
		t.Fatalf("persistently missing grouped Worker was not marked lost: task=%#v err=%v", updated, err)
	}
}

func TestReconcileSkipsSpawningTaskBeforePaneCreation(t *testing.T) {
	db, project, err := createSpawningTask(t)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, herdr.Snapshot{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil || task.State != store.StateSpawning {
		t.Fatalf("in-progress spawn was reconciled as lost: %#v, %v", task, err)
	}
}

func TestLeadReconcileNeverStoresLivenessInProjectStatus(t *testing.T) {
	db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", filepath.Join(t.TempDir(), "repo"), "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, herdr.Snapshot{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err := db.ProjectByID(context.Background(), project.ID)
	if err != nil || updated.Status != "active" {
		t.Fatalf("Project status after missing Lead pane = %#v, %v", updated, err)
	}
	if err := db.UpdateProjectStatus(context.Background(), project.ID, "missing"); err != nil {
		t.Fatal(err)
	}
	if err := db.ClearLead(context.Background(), project.ID); err != nil {
		t.Fatal(err)
	}
	updated, err = db.ProjectByID(context.Background(), project.ID)
	if err != nil || updated.Status != "missing" {
		t.Fatalf("ClearLead overwrote repository status: %#v, %v", updated, err)
	}
}

func TestMissingLeadTabWaitsForGroupRecoveryInsteadOfMarkingWorkerLost(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p2", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	lead := herdr.Pane{PaneID: "w1:p2", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude"}
	present := herdr.Snapshot{ServerStartedAt: "server-start-1", Panes: []herdr.Pane{{PaneID: task.PaneID, WorkspaceID: "w1", Label: task.PaneLabel, Agent: "claude"}, lead}}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, present, time.Now()); err != nil {
		t.Fatal(err)
	}
	closed := herdr.Snapshot{ServerStartedAt: "server-start-1"}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, closed, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil || updated.State != store.StateWorking {
		t.Fatalf("Worker tab was marked lost while its Lead workspace was closed: task=%#v err=%v", updated, err)
	}
	if updated.AgentAbsentSince == 0 {
		t.Fatal("missing Worker observation was not recorded for later recovery")
	}
}

func TestAgentWithRecordedSessionIsLostAfterTwoMinutesWithoutServerRestart(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	start := time.Now().Truncate(time.Millisecond)
	session := json.RawMessage(`{"session_id":"s1"}`)
	present := herdr.Snapshot{ServerStartedAt: "server-start-1", Panes: []herdr.Pane{{PaneID: task.PaneID, WorkspaceID: "w1", Label: task.PaneLabel, Agent: "claude", AgentSession: session}}}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, present, start); err != nil {
		t.Fatal(err)
	}
	absent := herdr.Snapshot{ServerStartedAt: "server-start-1", Panes: []herdr.Pane{{PaneID: task.PaneID, WorkspaceID: "w1", Label: task.PaneLabel}}}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, absent, start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	updated, _ := db.Task(context.Background(), project.ID, "t1")
	if updated.State != store.StateWorking || updated.AgentAbsentSince != start.Add(time.Second).UnixMilli() || updated.AgentSession == "" || updated.AgentServerStartedAt != "server-start-1" {
		t.Fatalf("absence and last-seen server were not recorded: %#v", updated)
	}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, absent, start.Add(120*time.Second)); err != nil {
		t.Fatal(err)
	}
	updated, _ = db.Task(context.Background(), project.ID, "t1")
	if updated.State != store.StateWorking {
		t.Fatalf("Worker was marked lost before grace period: %q", updated.State)
	}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, absent, start.Add(121*time.Second)); err != nil {
		t.Fatal(err)
	}
	updated, _ = db.Task(context.Background(), project.ID, "t1")
	if updated.State != store.StateLost || updated.WorktreePath != task.WorktreePath {
		t.Fatalf("dead Worker was not marked lost: task=%#v", updated)
	}
}

func TestTeardownIntentOwnsMissingPaneUntilIntentFinishes(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	ctx := context.Background()
	start := time.Now().Truncate(time.Millisecond)
	if err := db.StartAction(ctx, project.ID, task.ID, "teardown", "in_progress:panes.close", `{"discard":true}`, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	intent, err := db.ActionByTask(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	absent := herdr.Snapshot{}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, absent, start); err != nil {
		t.Fatal(err)
	}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, absent, start.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.State != store.StateWorking {
		t.Fatalf("active discard intent did not retain transition ownership: task=%#v err=%v", updated, err)
	}
	if err := db.FinishAction(ctx, intent.ID, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, absent, start.Add(10*time.Minute+time.Second)); err != nil {
		t.Fatal(err)
	}
	updated, err = db.Task(ctx, project.ID, "t1")
	if err != nil || updated.State != store.StateLost {
		t.Fatalf("real loss was not detected after intent completion: task=%#v err=%v", updated, err)
	}
}

func TestRecordedSessionWaitsWhenHerdrRestartMakesResumePending(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	start := time.Now().Truncate(time.Millisecond)
	present := herdr.Snapshot{ServerStartedAt: "server-start-1", Panes: []herdr.Pane{{PaneID: task.PaneID, WorkspaceID: "w1", Label: task.PaneLabel, Agent: "claude", AgentSession: json.RawMessage(`{"session_id":"s1"}`)}}}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, present, start); err != nil {
		t.Fatal(err)
	}
	resuming := herdr.Snapshot{ServerStartedAt: "server-start-2", Panes: []herdr.Pane{{PaneID: task.PaneID, WorkspaceID: "w1", Label: task.PaneLabel}}}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, resuming, start.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := reconcileHookSnapshot(t, context.Background(), db, project.ID, resuming, start.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil || updated.State != store.StateWorking || updated.AgentServerStartedAt != "server-start-1" {
		t.Fatalf("pending Herdr resume was marked lost or server observation overwritten: %#v, %v", updated, err)
	}
}

func createSpawningTask(t *testing.T) (*store.DB, store.Project, error) {
	t.Helper()
	db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		return nil, store.Project{}, err
	}
	project, err := db.CreateProject(context.Background(), "shop", filepath.Join(t.TempDir(), "repo"), "main")
	if err != nil {
		_ = db.Close()
		return nil, store.Project{}, err
	}
	if _, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "change", Title: "Spawning", MergeMode: "local", PaneLabel: "posse:shop:t1"}); err != nil {
		_ = db.Close()
		return nil, store.Project{}, err
	}
	return db, project, nil
}

func TestIngestSanitizesReportedAgentSession(t *testing.T) {
	ctx := context.Background()
	db, project, task := createWorkingTask(t)
	defer db.Close()
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{
		PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, Label: task.PaneLabel,
		Agent: "pi", AgentStatus: "idle", AgentSession: json.RawMessage(`{"session_id":"{\"session_id\":\"nested\"}"}`),
	}}}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, fake.SnapshotValue, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.AgentSession != "" {
		t.Fatalf("invalid Herdr session propagated into the Task: %#v, %v", updated, err)
	}

	fake.SnapshotValue.Panes[0].AgentSession = json.RawMessage(`{"session_id":"session-123"}`)
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, fake.SnapshotValue, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err = db.Task(ctx, project.ID, "t1")
	if err != nil || updated.AgentSession != "session-123" || updated.AgentSessionKind != "pi" {
		t.Fatalf("valid Herdr session was not normalized with its owner kind: %#v, %v", updated, err)
	}

	fake.SnapshotValue.Panes[0].Agent = "claude"
	fake.SnapshotValue.Panes[0].AgentSession = nil
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, fake.SnapshotValue, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err = db.Task(ctx, project.ID, "t1")
	if err != nil || updated.AgentSession != "session-123" || updated.AgentSessionKind != "pi" {
		t.Fatalf("a pane without a reported session changed the stored session owner: %#v, %v", updated, err)
	}

	fake.SnapshotValue.Panes[0].AgentSession = json.RawMessage(`{"session_id":"claude-session"}`)
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, fake.SnapshotValue, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err = db.Task(ctx, project.ID, "t1")
	if err != nil || updated.AgentSession != "claude-session" || updated.AgentSessionKind != "claude" {
		t.Fatalf("reported Claude session was not recorded with its owner kind: %#v, %v", updated, err)
	}
}

func TestReconcileDoesNotProcessLostTaskSessionObservation(t *testing.T) {
	ctx := context.Background()
	db, project, task := createWorkingTask(t)
	defer db.Close()
	if err := db.Transition(ctx, task.ID, store.StateWorking, store.StateLost, "cli", "Worker pane disappeared"); err != nil {
		t.Fatal(err)
	}

	snapshot := herdr.Snapshot{Panes: []herdr.Pane{{
		PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, Label: task.PaneLabel,
		Agent: "claude", AgentStatus: "idle", AgentSession: json.RawMessage(`{"session_id":"empty-conversation"}`),
	}}}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, snapshot, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.AgentSession != "" || updated.AgentSessionKind != "" {
		t.Fatalf("lost Task session observation was processed: %#v, %v", updated, err)
	}
}

func TestIngestDoesNotEraseSessionOwnerWhenAgentIdentityIsMissing(t *testing.T) {
	ctx := context.Background()
	db, project, task := createWorkingTask(t)
	defer db.Close()
	if err := db.UpdateTaskObservation(ctx, task.ID, store.TaskObservation{PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, AgentSession: "claude-session", AgentSessionKind: "claude", AgentAbsentSince: 0, IdleSince: 0, AgentServerStartedAt: "generation-1"}); err != nil {
		t.Fatal(err)
	}

	snapshot := herdr.Snapshot{Panes: []herdr.Pane{{
		PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, Label: task.PaneLabel,
		AgentStatus: "idle", AgentSession: json.RawMessage(`{"session_id":"replacement-session"}`),
	}}}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, snapshot, time.Now()); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.AgentSession != "claude-session" || updated.AgentSessionKind != "claude" {
		t.Fatalf("session without a reported agent changed known ownership: %#v, %v", updated, err)
	}
}

func TestTaskGenerationStillGetsRestartGraceAfterProjectGenerationWasRecorded(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.UpdateTaskObservation(ctx, task.ID, store.TaskObservation{PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, AgentSession: "", AgentSessionKind: "", AgentAbsentSince: 0, IdleSince: 0, AgentServerStartedAt: "old-generation"}); err != nil {
		t.Fatal(err)
	}
	if err := db.RememberProjectServerStartedAt(ctx, project.ID, "new-generation"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Millisecond)
	snapshot := herdr.Snapshot{ServerStartedAt: "new-generation"}
	if err := reconcileHookSnapshot(t, ctx, db, project.ID, snapshot, now); err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != store.StateWorking || updated.AgentAbsentSince != now.UnixMilli() || updated.AgentServerStartedAt != "old-generation" {
		t.Fatalf("Task generation did not preserve restart grace and ownership generation: %#v", updated)
	}
}

func TestRunWithMissingGenerationPreservesLastObservedProjectAndAgentGenerations(t *testing.T) {
	db, project, task := createWorkingTask(t)
	defer db.Close()
	ctx := context.Background()
	if err := db.UpdateTaskObservation(ctx, task.ID, store.TaskObservation{PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, AgentSession: "", AgentSessionKind: "", AgentAbsentSince: 0, IdleSince: 0, AgentServerStartedAt: "generation-1"}); err != nil {
		t.Fatal(err)
	}
	if err := db.RememberProjectServerStartedAt(ctx, project.ID, "generation-1"); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, Label: task.PaneLabel, Agent: "claude", AgentStatus: "working"}}}
	if _, err := runHookSnapshot(t, ctx, db, fake, project.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	projectGeneration, err := db.ProjectServerStartedAt(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if projectGeneration != "generation-1" || updated.AgentServerStartedAt != "generation-1" {
		t.Fatalf("missing generation erased last observations: project=%q task=%#v", projectGeneration, updated)
	}
}

func createWorkingTask(t *testing.T) (*store.DB, store.Project, store.Task) {
	t.Helper()
	db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", filepath.Join(t.TempDir(), "repo"), "main")
	if err != nil {
		t.Fatal(err)
	}
	task := store.Task{Seq: 1, Type: "change", Title: "Fix issue", MergeMode: "local", WorktreePath: filepath.Join(t.TempDir(), "worktree"), PaneID: "w1:p1", PaneLabel: "posse:shop:t1", HerdrWorkspaceID: "w1", AutonomyReview: "ask", AutonomyMerge: "ask"}
	id, err := db.CreateTask(ctx, project.ID, task)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, store.StateSpawning, store.StateWorking, "cli", "agent ready"); err != nil {
		t.Fatal(err)
	}
	task.ID = id
	task.ProjectID = project.ID
	task.State = store.StateWorking
	return db, project, task
}
