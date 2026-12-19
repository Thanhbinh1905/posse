package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestTeardownObsoletesOpenDecisionsAndHidesThemFromListing(t *testing.T) {
	f := newPRMergeFixture(t, "local", stateDone)
	defer f.db.Close()
	ctx := context.Background()
	decision, err := f.db.RaiseDecision(ctx, store.DecisionRequest{
		ProjectID: f.project.ID, TaskID: f.task.ID, Origin: "lead:task-question",
		Kind: "question", Question: "Should this Task continue?", Options: []string{"continue", "stop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	discard, err := f.db.RaiseDecision(ctx, store.DecisionRequest{
		ProjectID: f.project.ID, TaskID: f.task.ID, Origin: "discard:posse/t1",
		Kind: "discard", Question: "Discard t1?", Options: []string{"approve", "keep"},
	})
	if err != nil {
		t.Fatal(err)
	}
	markPRFixtureWorkerExited(f.service.Herdr.(*herdr.Fake))
	removeFixtureTaskPane(f)
	if code, out, stderr := f.run("teardown", "t1", "--discard", "--user-approved", "Stop this Task"); code != 0 {
		t.Fatalf("teardown: %s %s", out, stderr)
	}
	tip, authorized, err := f.db.TaskBranchRemovalAuthorization(ctx, f.project.ID, f.task.ID, "refs/heads/posse/t1")
	if err != nil || !authorized || tip != f.headSHA {
		t.Fatalf("approved discard branch authorization = %s, %t, %v", tip, authorized, err)
	}
	pending, err := f.db.Decisions(ctx, f.project.ID, true)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending Decisions after teardown = %#v, %v", pending, err)
	}
	all, err := f.db.Decisions(ctx, f.project.ID, false)
	if err != nil || len(all) != 2 {
		t.Fatalf("historical Decisions after teardown = %#v, %v; want both Decisions", all, err)
	}
	for _, item := range all {
		if (item.ID == decision.ID || item.ID == discard.ID) && (item.ObsoleteAt == 0 || item.ObsoleteReason == "") {
			t.Fatalf("Task Decision was not obsoleted: %#v", item)
		}
	}
}

func TestReportedTeardownFailureKeepsFilesAndRaisesDecision(t *testing.T) {
	f := newPRMergeFixture(t, "local", stateDone)
	defer f.db.Close()
	ctx := context.Background()
	attachPRFixtureSandbox(t, f)
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET type='research' WHERE id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, f.db, f.task.ID, "reported"); err != nil {
		t.Fatal(err)
	}
	// The saved report already contains a different attachment at the same path.
	path := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "change.txt")
	if err := os.WriteFile(path, []byte("different"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "change.txt"), []byte("new edit"), 0600); err != nil {
		t.Fatal(err)
	}
	fake := f.service.Herdr.(*herdr.Fake)
	fake.SnapshotValue.Agents = []herdr.Agent{{Name: "posse-shop-t1-1", PaneID: "w2:p1"}}
	f.service.Herdr = &changingSnapshotAdapter{Fake: fake, snapshot: fake.SnapshotValue}
	removeFixtureTaskPane(f)
	task, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.service.teardownTask(ctx, f.db, f.project, cfg, task, false, "")
	if err == nil {
		t.Fatal("expected attachment conflict")
	}
	pending, err := f.db.Decisions(ctx, f.project.ID, true)
	if err != nil || len(pending) != 1 || pending[0].Kind != "discard" {
		t.Fatalf("no discard Decision: %#v %v", pending, err)
	}
	content, err := os.ReadFile(filepath.Join(f.worktree, "change.txt"))
	if err != nil || string(content) != "new edit" {
		t.Fatalf("Sandbox cleaned: %q %v", content, err)
	}
}
