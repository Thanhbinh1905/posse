//go:build e2e

package e2e

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (f *contractFixture) pendingDecision(t *testing.T, kind string) store.Decision {
	t.Helper()
	t.Logf("posse decisions:\n%s", f.ok(t, f.repo, f.leadEnv, "decisions"))
	var decisions []store.Decision
	f.withDB(t, func(db *store.DB, project store.Project) {
		var err error
		if decisions, err = db.Decisions(context.Background(), project.ID, true); err != nil {
			t.Fatal(err)
		}
	})
	if len(decisions) != 1 || decisions[0].Kind != kind {
		t.Fatalf("want one pending %s Decision, got %#v", kind, decisions)
	}
	return decisions[0]
}

func (f *contractFixture) withDB(t *testing.T, use func(*store.DB, store.Project)) {
	t.Helper()
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.ProjectByName(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	use(db, project)
}

func TestMergeDecisionApprovalLetsTheLeadMerge(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	head := f.commit(t, task, "approved.txt")
	f.done(t, task)
	f.state(t, "t1", "done")
	f.ok(t, f.repo, f.leadEnv, "merge", "t1")
	decision := f.pendingDecision(t, "merge")
	if strings.Join(decision.Options, ",") != "approve,decline" {
		t.Fatalf("merge Decision options = %v", decision.Options)
	}
	f.refused(t, f.repo, f.leadEnv, "merge", "t1", "--execute")
	id := strconv.FormatInt(decision.ID, 10)
	f.refused(t, f.repo, f.leadEnv, "decide", id, "approve")
	f.ok(t, f.repo, f.leadEnv, "decide", id, "approve", "--user-approved", "Merge it")
	f.ok(t, f.repo, f.leadEnv, "merge", "t1", "--execute")
	f.state(t, "t1", "merged")
	if got := f.head(t, f.repo, "main"); got != head {
		t.Fatalf("merged %s, want done head %s", got, head)
	}
}

func TestWorkerQuestionAnsweredByTheLead(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "ask", "Which file name should the change use?")
	f.idle(t, task)
	decision := f.pendingDecision(t, "question")
	if decision.Question != "Which file name should the change use?" || len(decision.Options) != 0 {
		t.Fatalf("question Decision = %#v", decision)
	}
	out := f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(decision.ID, 10), "Use answer.txt")
	if !strings.Contains(out, "answer_actor: lead") {
		t.Fatalf("Lead answer was not recorded as the Lead's:\n%s", out)
	}
	f.withDB(t, func(db *store.DB, project store.Project) {
		var body string
		if err := db.QueryRowContext(context.Background(), `SELECT body FROM messages WHERE task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1) ORDER BY id DESC LIMIT 1`, project.ID).Scan(&body); err != nil || !strings.Contains(body, "Use answer.txt") {
			t.Fatalf("answer was not queued to the Worker: %q %v", body, err)
		}
		if pending, err := db.Decisions(context.Background(), project.ID, true); err != nil || len(pending) != 0 {
			t.Fatalf("answered question still pending: %#v %v", pending, err)
		}
	})
}

// A Task merged outside Posse with work beyond its merged head is an orphan:
// its close stops and asks the User through a discard Decision (I2).
func TestOrphanAfterMergeBecomesDiscardDecision(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "pr")
	task := f.start(t, "t1", "change", "")
	head := f.commit(t, task, "merged.txt")
	f.publish(t, task)
	f.done(t, task, "--pr", "https://github.com/acme/shop/pull/17")
	f.state(t, "t1", "done")
	contractWrite(t, filepath.Join(task.Worktree, "leftover.txt"), "work after the merge\n", 0600)
	gitTest(t, f.env, f.remote, "update-ref", "refs/heads/main", head)
	f.forge(t, "MERGED", head, head)
	f.state(t, "t1", "done")
	f.refused(t, f.repo, f.leadEnv, "teardown", "t1")
	decision := f.pendingDecision(t, "discard")
	if !strings.Contains(decision.Question, "It merged, but unmerged work remains") || strings.Join(decision.Options, ",") != "approve,keep" {
		t.Fatalf("orphan discard Decision = %#v", decision)
	}
	if current := f.show(t, "t1"); current.State != "active" || readTestFile(t, filepath.Join(task.Worktree, "leftover.txt")) == "" {
		t.Fatalf("orphan close did not stop before deleting work: %+v", current)
	}
	f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(decision.ID, 10), "approve", "--user-approved", "Drop the leftover file")
	f.state(t, "t1", "merged")
	bundles, err := filepath.Glob(filepath.Join(f.home, "projects", "shop", "tasks", "t1", "discard", "*"))
	if err != nil || len(bundles) == 0 {
		t.Fatalf("approved orphan discard kept no bundle: %v %v", bundles, err)
	}
}
