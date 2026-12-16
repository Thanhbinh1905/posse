package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/dispatch"
)

func TestTaskDependencyReadinessRequiresSealedReportAndExplicitAcceptance(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	reportID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "research", Title: "Ticket Report", ReportKind: "tickets"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state='closed',close_reason='reported',report_digest='sealed-digest' WHERE id=?`, reportID); err != nil {
		t.Fatal(err)
	}
	accepted := []dispatch.Dependency{{TaskID: "t1", Milestone: "accepted"}}
	unmet, err := db.UnmetTaskDependencies(ctx, project.ID, accepted)
	if err != nil || len(unmet) != 1 {
		t.Fatalf("unaccepted Report prerequisite was treated as ready: unmet=%v err=%v", unmet, err)
	}
	reported := []dispatch.Dependency{{TaskID: "t1", Milestone: "reported"}}
	unmet, err = db.UnmetTaskDependencies(ctx, project.ID, reported)
	if err != nil || len(unmet) != 0 {
		t.Fatalf("sealed reported prerequisite remained unmet: unmet=%v err=%v", unmet, err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO report_acceptances(report_task_id,report_digest,accepted_by,recorded_by,provenance,user_quote,accepted_at) VALUES(?,'sealed-digest','user','user','user-command','',1)`, reportID); err != nil {
		t.Fatal(err)
	}
	unmet, err = db.UnmetTaskDependencies(ctx, project.ID, accepted)
	if err != nil || len(unmet) != 0 {
		t.Fatalf("explicitly accepted Report prerequisite remained unmet: unmet=%v err=%v", unmet, err)
	}
}

func TestQueuedTaskClaimIsAtomicCapacityBoundAndSingleUse(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	activeID, _, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", Title: "Active", ShortName: "active"}, func(int) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	queuedID, queuedSeq, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", Title: "Queued", ShortName: "queued", State: StateQueued}, func(int) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := db.ClaimQueuedTask(ctx, project.ID, queuedID, 0, 1, TaskBranchName(queuedSeq), os.Getpid())
	if err != nil || claimed {
		t.Fatalf("queued Task claimed while capacity was full: claimed=%v err=%v", claimed, err)
	}
	if err := declareForTest(ctx, db, activeID, "failed"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	claimResults := make(chan struct {
		claimed bool
		err     error
	}, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed, err := db.ClaimQueuedTask(ctx, project.ID, queuedID, 0, 1, TaskBranchName(queuedSeq), os.Getpid())
			claimResults <- struct {
				claimed bool
				err     error
			}{claimed: claimed, err: err}
		}()
	}
	wg.Wait()
	close(claimResults)
	claims := 0
	for result := range claimResults {
		if result.err != nil {
			t.Fatalf("concurrent queued claim: %v", result.err)
		}
		if result.claimed {
			claims++
		}
	}
	if claims != 1 {
		t.Fatalf("concurrent claim winners=%d, want exactly one", claims)
	}
	task, err := db.TaskByID(ctx, project.ID, queuedID)
	if err != nil || task.State != StateActive || task.Branch != TaskBranchName(queuedSeq) {
		t.Fatalf("claim did not atomically set Task state and branch: task=%+v err=%v", task, err)
	}
	intent, err := db.ActionByTask(ctx, queuedID)
	if err != nil || intent.Command != "start" {
		t.Fatalf("claim did not create normal start intent: intent=%+v err=%v", intent, err)
	}
	claimed, err = db.ClaimQueuedTask(ctx, project.ID, queuedID, 0, 1, TaskBranchName(queuedSeq), os.Getpid())
	if err != nil || claimed {
		t.Fatalf("claim was not single-use: claimed=%v err=%v", claimed, err)
	}
	if _, _, err := db.CreateTaskWithSequenceAndIntentWithinLimit(ctx, project.ID, project.Name, Task{Type: "change", Title: "Over limit", ShortName: "over-limit"}, "start", os.Getpid(), 1, func(int) (bool, error) { return false, nil }); !errors.Is(err, ErrWorkerLimit) {
		t.Fatalf("new spawn admission ignored the reserved slot: %v", err)
	}
}

func TestQueuedTaskIsDurableAndResourceFree(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	id, seq, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "research", Title: "Queued research", ShortName: "queued-research", State: StateQueued}, func(int) (bool, error) { return false, nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.TaskByID(ctx, project.ID, id)
	if err != nil {
		t.Fatal(err)
	}
	if task.Seq != seq || task.State != StateQueued || task.Branch != "" || task.WorktreePath != "" || task.SandboxID != 0 || task.PaneID != "" {
		t.Fatalf("queued Task is not durable and resource-free: %+v", task)
	}
	count, err := db.ActiveWorkerCount(ctx, project.ID)
	if err != nil || count != 0 {
		t.Fatalf("queued Task consumes a Worker slot: count=%d err=%v", count, err)
	}
	if err := declareForTest(ctx, db, id, "spawning"); err != nil {
		t.Fatalf("queued Task cannot be dispatched: %v", err)
	}
}

func TestPreexistingQueuedMessagesRetainWaitForIdle(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(context.Background(), project.ID, Task{Seq: 1, Type: "change", Title: "Old", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO messages(task_id, body, created_at, status) VALUES (?, 'old instruction', 1, 'queued')`, id); err != nil {
		t.Fatal(err)
	}
	message, err := db.OldestQueuedMessage(context.Background(), id)
	if err != nil || !message.WaitForIdle {
		t.Fatalf("legacy message=%#v err=%v", message, err)
	}
}

func latestEmbeddedMigrationVersion(t *testing.T) int64 {
	t.Helper()
	sources, err := embeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	var latest int64
	for _, source := range sources {
		if source.version > latest {
			latest = source.version
		}
	}
	return latest
}

func TestOpenAtAppliesGooseMigrations(t *testing.T) {
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(version_id), 0) FROM goose_db_version WHERE is_applied = 1`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != latestEmbeddedMigrationVersion(t) {
		t.Fatalf("applied Goose migration version = %d, want %d", version, latestEmbeddedMigrationVersion(t))
	}
	var applied int
	if err := db.QueryRow(`SELECT COUNT(*) FROM goose_db_version WHERE is_applied=1 AND version_id>0`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	sources, err := embeddedMigrations()
	if err != nil {
		t.Fatal(err)
	}
	wantApplied := 0
	for _, source := range sources {
		if source.version >= baselineMigrationVersion {
			wantApplied++
		}
	}
	if applied != wantApplied {
		t.Fatalf("fresh home applied %d migrations, want %d", applied, wantApplied)
	}
}

func TestTaskShortNamePersistsThroughDatabaseAndSnapshot(t *testing.T) {
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "Fix", ShortName: "worker-tree", MergeMode: "local", TargetBranch: "staging"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, project.ID, id)
	if err != nil || task.ShortName != "worker-tree" || task.TargetBranch != "staging" {
		t.Fatalf("Task short name or target branch = %q / %q, %v", task.ShortName, task.TargetBranch, err)
	}
	data, err := os.ReadFile(db.TaskSnapshotPath(project.Name, task.Seq))
	if err != nil || !strings.Contains(string(data), "short_name = \"worker-tree\"") || !strings.Contains(string(data), "target_branch = \"staging\"") {
		t.Fatalf("Task snapshot short name or target branch missing: %q, %v", data, err)
	}
}

func TestConcurrentOpenWaitsForSchemaMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "posse.db")
	const openers = 12
	start := make(chan struct{})
	errors := make(chan error, openers)
	var group sync.WaitGroup
	for range openers {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			db, err := OpenAt(path)
			if err == nil {
				err = db.Close()
			}
			errors <- err
		}()
	}
	close(start)
	group.Wait()
	close(errors)
	for err := range errors {
		if err != nil {
			t.Fatalf("concurrent OpenAt failed: %v", err)
		}
	}
}

func TestProjectRecoveryClaimCompareAndSet(t *testing.T) {
	ctx := context.Background()
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	claimed, previous, err := db.ClaimProjectRecovery(ctx, project.ID, "generation-1", 101, 10, 0)
	if err != nil || !claimed || previous.Generation != "" {
		t.Fatalf("initial recovery claim = %v %#v %v", claimed, previous, err)
	}
	claimed, active, err := db.ClaimProjectRecovery(ctx, project.ID, "generation-1", 202, 11, 0)
	if err != nil || claimed || active.OwnerPID != 101 {
		t.Fatalf("overlapping recovery claim = %v %#v %v", claimed, active, err)
	}
	if err := db.FinishProjectRecovery(ctx, project.ID, "generation-1", 101, "", true); err != nil {
		t.Fatal(err)
	}
	claimed, completed, err := db.ClaimProjectRecovery(ctx, project.ID, "generation-1", 202, 12, 0)
	if err != nil || claimed || completed.OwnerPID != 0 {
		t.Fatalf("completed generation was claimed twice = %v %#v %v", claimed, completed, err)
	}
	claimed, previous, err = db.ClaimProjectRecovery(ctx, project.ID, "generation-2", 202, 13, 0)
	if err != nil || !claimed || previous.Generation != "generation-1" {
		t.Fatalf("new generation claim = %v %#v %v", claimed, previous, err)
	}
}

func TestIntentProgressIsOwnedAndClaimedWithCAS(t *testing.T) {
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "intent", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartAction(ctx, project.ID, taskID, "start", "sandbox.acquire", `{}`, 1001); err != nil {
		t.Fatal(err)
	}
	if err := db.StartAction(ctx, project.ID, taskID, "start", "pane.open", `{}`, 1002); err != nil {
		t.Fatal(err)
	}
	intent, err := db.ActionByTask(ctx, taskID)
	if err != nil || intent.ProcessID != 1001 {
		t.Fatalf("a later action ran ahead of the first: %#v %v", intent, err)
	}
	if err := db.UpdateActionStep(ctx, intent.ID, 1001, "pane.open"); err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.ClaimAction(ctx, intent.ID, 1002, 2001, "recover"); err != nil || claimed {
		t.Fatalf("intent claim ignored the recorded process id: claimed=%t err=%v", claimed, err)
	}
	if claimed, err := db.ClaimAction(ctx, intent.ID, 1001, 2001, "recover"); err != nil || !claimed {
		t.Fatalf("recovery could not claim the abandoned intent: claimed=%t err=%v", claimed, err)
	}
	if err := db.FinishAction(ctx, intent.ID, 1001); !errors.Is(err, ErrActionOwned) {
		t.Fatalf("former owner finished a claimed intent: %v", err)
	}
	if err := db.FinishAction(ctx, intent.ID, 2001); err != nil {
		t.Fatal(err)
	}
}

func TestIntentStoresProcessBootAndStartIdentity(t *testing.T) {
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "identity", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartAction(ctx, project.ID, taskID, "start", "started", `{}`, os.Getpid()); err != nil {
		t.Fatal(err)
	}
	intent, err := db.ActionByTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	bootID, startTime, err := ProcessIdentityForPID(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if intent.ProcessBootID != bootID || intent.ProcessStartTime != startTime {
		t.Fatalf("intent identity = (%q, %q), want (%q, %q)", intent.ProcessBootID, intent.ProcessStartTime, bootID, startTime)
	}
	if claimed, err := db.ClaimAction(ctx, intent.ID, os.Getpid(), os.Getpid(), "recovered"); err != nil || !claimed {
		t.Fatalf("claim same owner = %t, %v", claimed, err)
	}
	claimedIntent, err := db.ActionByTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if claimedIntent.ProcessBootID != bootID || claimedIntent.ProcessStartTime != startTime {
		t.Fatalf("claimed intent identity = (%q, %q), want (%q, %q)", claimedIntent.ProcessBootID, claimedIntent.ProcessStartTime, bootID, startTime)
	}
}

func TestUnmergedTeardownRequiresRecordedUserApproval(t *testing.T) {
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "Fix", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, id, "failed"); err != nil {
		t.Fatal(err)
	}
	if err := db.CloseTaskDiscarded(ctx, id, ""); err == nil {
		t.Fatal("unmerged Task was closed without an approval record")
	}
	if err := db.CloseTaskDiscarded(ctx, id, "Please discard this failed Task"); err != nil {
		t.Fatal(err)
	}
	var approvals int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE task_id=?`, id).Scan(&approvals); err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, project.ID, id)
	if err != nil || approvals != 1 || task.State != StateClosed || task.CloseReason != ClosedDiscarded {
		t.Fatalf("approvals=%d task=%s/%s err=%v", approvals, task.State, task.CloseReason, err)
	}
}

func TestTaskLookupUsesCanonicalPublicIDAndExcludesTornDownPane(t *testing.T) {
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, Task{Seq: 5, Type: "change", Title: "Fix", MergeMode: "local", PaneID: "w2:p5", PaneLabel: "posse:shop:t5"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Task(ctx, project.ID, "5"); !IsNotFound(err) {
		t.Fatalf("bare database or sequence id resolved as a public Task id: %v", err)
	}
	if task, err := db.Task(ctx, project.ID, "t5"); err != nil || task.ID != id {
		t.Fatalf("canonical Task id did not resolve: %#v, %v", task, err)
	}
	if err := declareForTest(ctx, db, id, "working"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, id, "done"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, id, "merging"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, id, "merged"); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, id, "torn-down"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.TaskByPane(ctx, "w2:p5"); !IsNotFound(err) {
		t.Fatalf("torn-down Worker pane still resolves: %v", err)
	}
}

func TestWorkerSignalAndNoticeRollBackTogether(t *testing.T) {
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "Fix", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TRIGGER reject_task_done_notice BEFORE INSERT ON notices WHEN NEW.kind='task_done' BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Declare(ctx, task, Declaration{Verb: "done", Note: "committed"}); err == nil {
		t.Fatal("Signal committed despite Notice failure")
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.Declared != "" {
		t.Fatalf("failed Signal changed Task state: %#v, %v", updated, err)
	}
	var signals, notices int
	for query, destination := range map[string]*int{
		`SELECT COUNT(*) FROM signals WHERE task_id=?`: &signals,
		`SELECT COUNT(*) FROM notices WHERE task_id=?`: &notices,
	} {
		if err := db.QueryRowContext(ctx, query, taskID).Scan(destination); err != nil {
			t.Fatal(err)
		}
	}
	if signals != 0 || notices != 0 {
		t.Fatalf("failed Signal left partial records: signals=%d notices=%d", signals, notices)
	}
}

func TestLeadStartClaimAllowsOnlyOneConcurrentLead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "posse.db")
	first, err := OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ctx := context.Background()
	project, err := first.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	start := make(chan struct{})
	results := make(chan bool, 2)
	errors := make(chan error, 2)
	var group sync.WaitGroup
	for _, db := range []*DB{first, second} {
		group.Add(1)
		go func(db *DB) {
			defer group.Done()
			<-start
			claimed, err := db.ClaimLeadStart(ctx, project.ID, now, now-2*time.Minute.Milliseconds(), "up", os.Getpid())
			results <- claimed
			errors <- err
		}(db)
	}
	close(start)
	group.Wait()
	close(results)
	close(errors)
	claims := 0
	for claimed := range results {
		if claimed {
			claims++
		}
	}
	for err := range errors {
		if err != nil {
			t.Fatal(err)
		}
	}
	if claims != 1 {
		t.Fatalf("concurrent Lead claims = %d, want 1", claims)
	}
	claimed, err := second.ClaimLeadStart(ctx, project.ID, now+3*time.Minute.Milliseconds(), now+time.Minute.Milliseconds(), "restore", os.Getpid())
	if err != nil || !claimed {
		t.Fatalf("stale Lead start claim was not recovered = %t, %v", claimed, err)
	}
	claimed, err = first.ClaimLeadStart(ctx, project.ID, now+3*time.Minute.Milliseconds()+1, now+time.Minute.Milliseconds(), "up", os.Getpid())
	if err != nil || claimed {
		t.Fatalf("fresh Lead start claim allowed a second owner = %t, %v", claimed, err)
	}
}

func TestReleaseLeadStartRetriesTransientContention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "posse.db")
	db, err := OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	locker, err := OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer locker.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if claimed, err := db.ClaimLeadStart(ctx, project.ID, now, now-2*time.Minute.Milliseconds(), "up", os.Getpid()); err != nil || !claimed {
		t.Fatalf("seed Lead start claim = %t, %v", claimed, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=25`); err != nil {
		t.Fatal(err)
	}
	tx, err := locker.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET name=name WHERE id=?`, project.ID); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() { released <- db.ReleaseLeadStart(ctx, project.ID, "up", os.Getpid()) }()
	time.Sleep(70 * time.Millisecond)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-released; err != nil {
		t.Fatalf("release did not retry after transient contention: %v", err)
	}
	if _, err := db.LeadStartClaim(ctx, project.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claim after successful retry = %v, want no row", err)
	}
}

func TestReleaseLeadStartReturnsPersistentFailure(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseLeadStart(context.Background(), 1, "up", os.Getpid()); err == nil {
		t.Fatal("ReleaseLeadStart discarded a persistent database failure")
	}
}

func TestLeadStartClaimReclaimsDeadProcessImmediately(t *testing.T) {
	if _, err := os.Stat("/proc"); err != nil {
		t.Skip("immediate dead-process reclamation requires procfs")
	}
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	claimed, err := db.ClaimLeadStart(ctx, project.ID, now, now-2*time.Minute.Milliseconds(), "restore", 2147483647)
	if err != nil || !claimed {
		t.Fatalf("seed dead-process claim = %t, %v", claimed, err)
	}
	claimed, err = db.ClaimLeadStart(ctx, project.ID, now+1, now+1-2*time.Minute.Milliseconds(), "up", os.Getpid())
	if err != nil || !claimed {
		t.Fatalf("live caller could not immediately reclaim dead-process claim = %t, %v", claimed, err)
	}
	claim, err := db.LeadStartClaim(ctx, project.ID)
	if err != nil || claim.Holder != "up" || claim.PID != int64(os.Getpid()) {
		t.Fatalf("reclaimed claim = %+v, %v", claim, err)
	}
}

func TestTaskSequenceRejectsReusedBranchWithoutCreatingTask(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	occupied := func(int) (bool, error) { return false, nil }
	if _, _, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", ShortName: "same-name", Branch: "posse/reused-ref"}, occupied); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", ShortName: "same-name", Branch: "posse/reused-ref"}, occupied); !errors.Is(err, ErrTaskBranchExists) {
		t.Fatalf("reused Task branch error = %v", err)
	}
	tasks, err := db.Tasks(ctx, project.ID, true)
	if err != nil || len(tasks) != 1 || tasks[0].Branch != "posse/reused-ref" {
		t.Fatalf("Tasks after collision = %#v, %v", tasks, err)
	}
}

func TestTaskBranchIsBoundToAllocatedSequence(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	occupied := func(int) (bool, error) { return false, nil }
	if _, _, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", ShortName: "same-name", Branch: "posse/t2"}, occupied); !errors.Is(err, ErrTaskBranchSequenceMismatch) {
		t.Fatalf("branch for another sequence was admitted: %v", err)
	}
	firstID, firstSeq, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", ShortName: "same-name"}, occupied)
	if err != nil || firstSeq != 1 {
		t.Fatalf("first Task branch allocation = %d, %v", firstSeq, err)
	}
	secondID, secondSeq, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", ShortName: "same-name"}, occupied)
	if err != nil || secondSeq != 2 {
		t.Fatalf("second Task branch allocation = %d, %v", secondSeq, err)
	}
	first, err := db.TaskByID(ctx, project.ID, firstID)
	if err != nil || first.Branch != "posse/t1" || first.ShortName != "same-name" {
		t.Fatalf("first Task identity = %#v, %v", first, err)
	}
	second, err := db.TaskByID(ctx, project.ID, secondID)
	if err != nil || second.Branch != "posse/t2" || second.ShortName != "same-name" {
		t.Fatalf("second Task identity = %#v, %v", second, err)
	}
}

func TestConcurrentTaskSequenceAllocationSerializesAndBothTasksSucceed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "posse.db")
	first, err := OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ctx := context.Background()
	project, err := first.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	type result struct {
		sequence int
		err      error
	}
	results := make(chan result, 2)
	for index, db := range []*DB{first, second} {
		go func(db *DB, index int) {
			<-start
			_, sequence, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", Title: fmt.Sprintf("Concurrent %d", index), ShortName: fmt.Sprintf("concurrent-%d", index)}, func(int) (bool, error) {
				return false, nil
			})
			results <- result{sequence: sequence, err: err}
		}(db, index)
	}
	close(start)
	seen := map[int]bool{}
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("concurrent Task allocation failed: %v", result.err)
		}
		seen[result.sequence] = true
	}
	if !seen[1] || !seen[2] {
		t.Fatalf("allocated sequences = %#v, want 1 and 2", seen)
	}
}

func TestActiveWorkerCountReleasesDoneChangeWithoutSandbox(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	var firstID int64
	for _, state := range []State{StateDone, StateMerging} {
		id, _, err := db.CreateTaskWithSequence(ctx, project.ID, project.Name, Task{Type: "change", Title: "Change " + string(state), ShortName: "change-" + string(state)}, func(int) (bool, error) { return false, nil })
		if err != nil {
			t.Fatal(err)
		}
		if firstID == 0 {
			firstID = id
		}
		if err := declareForTest(ctx, db, id, "working"); err != nil {
			t.Fatal(err)
		}
		if err := declareForTest(ctx, db, id, "done"); err != nil {
			t.Fatal(err)
		}
		if state == StateMerging {
			if err := declareForTest(ctx, db, id, "merging"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if count, err := db.ActiveWorkerCount(ctx, project.ID); err != nil || count != 0 {
		t.Fatalf("released done and merging Change Tasks must not hold slots: count=%d err=%v", count, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET pane_id='worker-pane' WHERE id=?`, firstID); err != nil {
		t.Fatal(err)
	}
	if count, err := db.ActiveWorkerCount(ctx, project.ID); err != nil || count != 1 {
		t.Fatalf("done Change with a live Worker must hold a slot: count=%d err=%v", count, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET pane_id='' WHERE id=?`, firstID); err != nil {
		t.Fatal(err)
	}
	sandbox, err := db.AcquireSandbox(ctx, project.ID, firstID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if count, err := db.ActiveWorkerCount(ctx, project.ID); err != nil || count != 1 {
		t.Fatalf("done Change with a held Sandbox must hold a slot: count=%d err=%v", count, err)
	}
	if err := db.BeginSandboxRelease(ctx, sandbox.ID, firstID); err != nil {
		t.Fatal(err)
	}
	if count, err := db.ActiveWorkerCount(ctx, project.ID); err != nil || count != 1 {
		t.Fatalf("done Change must hold its slot until Sandbox release finishes: count=%d err=%v", count, err)
	}
	start := func() error {
		_, _, err := db.CreateTaskWithSequenceAndIntentWithinLimit(ctx, project.ID, project.Name, Task{Type: "change", Title: "Next", ShortName: "next"}, "start", os.Getpid(), 1, func(int) (bool, error) { return false, nil })
		return err
	}
	if err := start(); !errors.Is(err, ErrWorkerLimit) {
		t.Fatalf("ordinary start did not respect the slot held during release: %v", err)
	}
	if err := db.FinishSandboxRelease(ctx, sandbox.ID, firstID); err != nil {
		t.Fatal(err)
	}
	if err := start(); err != nil {
		t.Fatalf("ordinary start refused the slot after release finished: %v", err)
	}
}
