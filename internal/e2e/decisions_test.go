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
	"testing"
	"time"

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
	f.done(t, task)
	f.ok(t, f.repo, f.leadEnv, "decide", id, "approve", "--user-approved", "Merge it")
	f.ok(t, f.repo, f.leadEnv, "merge", "t1", "--execute")
	f.state(t, "t1", "merged")
	if got := f.head(t, f.repo, "main"); got != head {
		t.Fatalf("merged %s, want done head %s", got, head)
	}
}

func TestQueuedMessageDoesNotObsoleteWorkerQuestion(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	worker := f.workerEnv(t, task)
	f.ok(t, f.repo, f.leadEnv, "send", "t1", "Older queued message", "--queue")
	f.refused(t, task.Worktree, worker, "signal", "ask", "Which choice should I make?")
	f.ok(t, task.Worktree, worker, "signal", "ask", "Which choice should I make?")
	decision := f.pendingDecision(t, "question")
	f.idle(t, task)
	if !waitForCondition(15*time.Second, func() bool {
		f.ok(t, f.repo, f.leadEnv, "status", "t1")
		var delivered int
		f.withDB(t, func(db *store.DB, project store.Project) {
			if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1) AND body='Older queued message' AND status='delivered'`, project.ID).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
		})
		return delivered == 1
	}) {
		t.Fatal("queued message was not delivered")
	}
	f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(decision.ID, 10), "Choose option A")
	answer := fmt.Sprintf("Answer to your question (Decision #%d): Choose option A", decision.ID)
	f.idle(t, task)
	if !waitForCondition(15*time.Second, func() bool {
		var delivered int
		f.withDB(t, func(db *store.DB, project store.Project) {
			if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1) AND body=? AND status='delivered'`, project.ID, answer).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
		})
		return delivered == 1
	}) {
		t.Fatal("Lead's answer was not delivered")
	}
	busyCmd := exec.Command("herdr", "pane", "report-agent", task.Pane, "--source", "posse.fake", "--agent", "claude", "--state", "working")
	busyCmd.Env = f.env
	if out, err := busyCmd.CombinedOutput(); err != nil {
		t.Fatalf("mark Worker busy: %v\n%s", err, out)
	}
	f.ok(t, f.repo, f.leadEnv, "send", "t1", "Queued before done", "--queue")
	if out, err := f.command(t, task.Worktree, worker, "signal", "done", "Finished before queued message"); err == nil || !strings.Contains(out, "Queued before done") {
		t.Fatalf("done did not return the unseen queued message: %v\n%s", err, out)
	}
	f.ok(t, task.Worktree, worker, "signal", "done", "Read the queued message")
	f.idle(t, task)
	f.ok(t, f.repo, f.leadEnv, "status", "t1")
	if got := f.show(t, "t1").Declared; got != "done" {
		t.Fatalf("done did not stay current: declared=%q", got)
	}
}

func TestMergeApprovalCoversOnlyTheHeadTheUserApproved(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	refusal := func(want ...string) {
		t.Helper()
		out, err := f.command(t, f.repo, f.leadEnv, "merge", "t1", "--execute")
		t.Logf("posse merge t1 --execute:\n%s", out)
		for _, text := range want {
			if err == nil || !strings.Contains(out, text) {
				t.Fatalf("refusal does not say %q: %v\n%s", text, err, out)
			}
		}
	}
	base := f.head(t, f.repo, "main")
	first := f.commit(t, task, "first.txt")
	f.done(t, task)
	f.state(t, "t1", "done")
	approved := f.pendingDecision(t, "merge")
	f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(approved.ID, 10), "approve", "--user-approved", "Merge it")

	second := f.commit(t, task, "second.txt")
	f.done(t, task)
	refusal(fmt.Sprintf("Decision %d", approved.ID), first, second, "posse decide")
	pending := f.pendingDecision(t, "merge")
	if pending.ID == approved.ID {
		t.Fatalf("no new Decision for the new head: %#v", pending)
	}

	f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "ask", "One more thing?")
	f.pendingDecision(t, "question")
	f.done(t, task)
	refusal(fmt.Sprintf("posse decide %d", f.pendingDecision(t, "merge").ID))

	f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(f.pendingDecision(t, "merge").ID, 10), "decline", "--user-approved", "Keep it for now")
	refusal("declined", "posse merge t1 --execute --user-approved")
	if got := f.head(t, f.repo, "main"); got != base {
		t.Fatalf("refused merge moved main to %s", got)
	}
	f.ok(t, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge it now")
	if got := f.head(t, f.repo, "main"); got != second {
		t.Fatalf("merged %s, want %s", got, second)
	}
}

func TestWorkerQuestionAnsweredByTheLead(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	stopBackgroundWatch(t, f.prLifecycleFixture)
	task := f.start(t, "t1", "change", "")
	// A redirect that expired before submission is withdrawn, also by a refused Signal.
	f.withDB(t, func(db *store.DB, project store.Project) {
		if _, err := db.ExecContext(context.Background(), `INSERT INTO messages(task_id,body,created_at,status,claim_token,claimed_at) SELECT id,'Expired redirect',1,'interrupting','gone',1 FROM tasks WHERE project_id=? AND seq=1`, project.ID); err != nil {
			t.Fatal(err)
		}
	})
	out, err := f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "ask", "Which file?", "--findings", "/no/such/file")
	if err == nil || strings.Contains(out, "Expired redirect") {
		t.Fatalf("Signal was not refused, or printed an expired redirect: %v\n%s", err, out)
	}
	f.withDB(t, func(db *store.DB, project store.Project) {
		var status string
		if err := db.QueryRowContext(context.Background(), `SELECT status FROM messages WHERE body='Expired redirect'`).Scan(&status); err != nil || status != "withdrawn" {
			t.Fatalf("expired redirect = %q, %v; want withdrawn", status, err)
		}
	})
	f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "ask", "Which file name should the change use?")
	f.idle(t, task)
	decision := f.pendingDecision(t, "question")
	if decision.Question != "Which file name should the change use?" || len(decision.Options) != 0 {
		t.Fatalf("question Decision = %#v", decision)
	}
	answer := "Use answer.txt\n\n```go\nconst answer = \"quoted\"\n```\nTiếng Việt: đầy đủ nội dung. " + strings.Repeat("answer ", 190)
	out = f.ok(t, f.repo, f.leadEnv, "decide", strconv.FormatInt(decision.ID, 10), answer)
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
	answer = fmt.Sprintf("Answer to your question (Decision #%d): %s", decision.ID, answer)
	// However its output is cut, status consumes nothing; only a delivery does.
	worker := f.workerEnv(t, task)
	piped := exec.Command("sh", "-c", f.binary+" status t1 | tail -c 200")
	piped.Dir, piped.Env = task.Worktree, worker
	if out, err := piped.CombinedOutput(); err != nil {
		t.Fatalf("piped status: %v\n%s", err, out)
	}
	if status := f.ok(t, task.Worktree, worker, "status", "t1"); !strings.Contains(status, "undelivered_messages") {
		t.Fatalf("status consumed the queued answer:\n%s", status)
	}
	refused, err := f.command(t, task.Worktree, worker, "signal", "fail", "No answer arrived")
	if err == nil || !strings.Contains(refused, "Tiếng Việt") || !strings.Contains(refused, "was not recorded") {
		t.Fatalf("fail did not return the waiting answer: %v\n%s", err, refused)
	}
	if got := f.show(t, "t1").Declared; got != "ask" && got != "" {
		t.Fatalf("refused fail was recorded: %q", got)
	}
	if status := f.ok(t, task.Worktree, worker, "status", "t1"); !strings.Contains(status, "recent_instructions") || !strings.Contains(status, "Tiếng Việt") {
		t.Fatalf("status cannot show the answer again:\n%s", status)
	}
	task = f.show(t, "t1")
	f.idle(t, task)
	f.ok(t, f.repo, f.leadEnv, "send", "t1", "Trigger normal Decision-answer delivery")
	if !waitForCondition(15*time.Second, func() bool {
		var delivered int
		f.withDB(t, func(db *store.DB, project store.Project) {
			if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1) AND body=? AND status='delivered'`, project.ID, answer).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
		})
		return delivered == 1
	}) {
		t.Fatal("Decision answer did not arrive exactly once")
	}
	const queued = "Queued before relaunch"
	f.ok(t, f.repo, f.leadEnv, "send", "t1", queued, "--queue")
	f.ok(t, f.repo, f.leadEnv, "relaunch", "t1")
	relaunchPath := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "relaunch.md")
	relaunch, err := os.ReadFile(relaunchPath)
	if err != nil || !strings.Contains(string(relaunch), answer) || strings.Contains(string(relaunch), queued) {
		t.Fatalf("relaunch lost a delivered answer or included a queued message: %v, relaunch=%q", err, relaunch)
	}
	task = f.show(t, "t1")
	f.idle(t, task)
	f.ok(t, f.repo, f.leadEnv, "send", "t1", "Trigger normal queued-message delivery")
	if !waitForCondition(15*time.Second, func() bool {
		var delivered int
		f.withDB(t, func(db *store.DB, project store.Project) {
			if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1) AND body=? AND status='delivered'`, project.ID, queued).Scan(&delivered); err != nil {
				t.Fatal(err)
			}
		})
		return delivered == 1
	}) {
		t.Fatal("queued message did not arrive exactly once after relaunch")
	}
	task = f.show(t, "t1")
	f.idle(t, task)
	f.ok(t, f.repo, f.leadEnv, "relaunch", "t1")
	second, err := os.ReadFile(relaunchPath)
	if err != nil || strings.Count(string(second), answer) != 1 || strings.Count(string(second), queued) != 1 {
		t.Fatalf("second relaunch repeated or lost a message: %v", err)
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
