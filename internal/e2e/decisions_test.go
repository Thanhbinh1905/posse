//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (f *contractFixture) pendingDecision(t *testing.T, kind string) store.Decision {
	t.Helper()
	t.Logf("posse status:\n%s", f.ok(t, f.repo, f.leadEnv, "status"))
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
	answer := "Use answer.txt\n\n```go\nconst answer = \"quoted\"\n```\nTiếng Việt: đầy đủ nội dung. " + strings.Repeat("answer ", 190)
	out := f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(decision.ID, 10), answer)
	if !strings.Contains(out, "answer_actor: lead") {
		t.Fatalf("Lead answer was not recorded as the Lead's:\n%s", out)
	}
	f.withDB(t, func(db *store.DB, project store.Project) {
		var body string
		want := fmt.Sprintf("Answer to your question (Decision #%d): %s", decision.ID, answer)
		if err := db.QueryRowContext(context.Background(), `SELECT body FROM messages WHERE task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1) ORDER BY id DESC LIMIT 1`, project.ID).Scan(&body); err != nil || body != want {
			t.Fatalf("answer was not queued intact to the Worker: %q %v", body, err)
		}
		if pending, err := db.Decisions(context.Background(), project.ID, true); err != nil || len(pending) != 0 {
			t.Fatalf("answered question still pending: %#v %v", pending, err)
		}
	})
	f.idle(t, task)
	f.ok(t, f.repo, f.leadEnv, "relaunch", "t1")
	relaunchPath := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "relaunch.md")
	relaunch, err := os.ReadFile(relaunchPath)
	want := fmt.Sprintf("Answer to your question (Decision #%d): %s", decision.ID, answer)
	if err != nil || !strings.Contains(string(relaunch), want) {
		t.Fatalf("relaunch did not preserve the complete Decision answer: %v", err)
	}
	task = f.show(t, "t1")
	f.idle(t, task)
	for index := 0; index < 33; index++ {
		f.ok(t, f.repo, f.leadEnv, "send", "t1", fmt.Sprintf("queued message %d", index), "--queue")
	}
	f.ok(t, f.repo, f.leadEnv, "relaunch", "t1")
	second, err := os.ReadFile(relaunchPath)
	older, olderErr := os.ReadFile(filepath.Join(filepath.Dir(relaunchPath), "relaunch-older.md"))
	var messageCount int
	f.withDB(t, func(db *store.DB, project store.Project) {
		if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1) AND status='delivered'`, project.ID).Scan(&messageCount); err != nil {
			t.Fatal(err)
		}
	})
	omitted := max(0, messageCount-32)
	if err != nil || olderErr != nil || !strings.Contains(string(second), fmt.Sprintf("%d earlier delivered Lead messages", omitted)) || !strings.Contains(string(second), "queued message 32") || strings.Count(string(older), want) != 1 {
		t.Fatalf("second relaunch lost archived messages: %v %v", err, olderErr)
	}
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
	f.refused(t, f.repo, f.leadEnv, "close", "t1")
	decision := f.pendingDecision(t, "discard")
	if !strings.Contains(decision.Question, "It merged, but unmerged work remains") || strings.Join(decision.Options, ",") != "approve,keep" {
		t.Fatalf("orphan discard Decision = %#v", decision)
	}
	if current := f.show(t, "t1"); current.State != "active" || readTestFile(t, filepath.Join(task.Worktree, "leftover.txt")) == "" {
		t.Fatalf("orphan close did not stop before deleting work: %+v", current)
	}
	f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(decision.ID, 10), "approve", "--user-approved", "Drop the leftover file")
	f.state(t, "t1", "merged")
	for path := range f.archivedTaskFiles(t, "t1") {
		if strings.HasPrefix(path, "discard/") && strings.HasSuffix(path, ".bundle") {
			return
		}
	}
	t.Fatal("approved orphan discard kept no archived bundle")
}
