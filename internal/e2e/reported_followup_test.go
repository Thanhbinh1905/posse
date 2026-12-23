//go:build e2e

package e2e

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
)

// TestReportedResearchReopensForAFollowUp covers #2008: a reported Research or
// Review Task takes a question after the User closed its pane and reports again,
// until its Task is closed.
func TestReportedResearchReopensForAFollowUp(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	report := func(task contractTask, text string, args ...string) {
		t.Helper()
		contractWrite(t, filepath.Join(task.Worktree, "answer.md"), text, 0o600)
		f.done(t, task, append([]string{"--report", "answer.md"}, args...)...)
	}
	task := f.start(t, "t1", "research", "report_kind: spec\n")
	report(task, "first answer")
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), f.env...)}
	askClosedPane := func(id, pane string) {
		t.Helper()
		if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": pane}); err != nil {
			t.Fatal(err)
		}
		if out := f.ok(t, f.repo, f.leadEnv, "send", id, "Which source supports it?"); !strings.Contains(out, "worker_reopening") {
			t.Fatalf("send to a reported %s = %s", id, out)
		}
		if !waitForWatchPasses(t, f.binary, f.repo, f.leadEnv, 20, func() bool {
			return f.show(t, id).Pane != pane && !strings.Contains(f.ok(t, f.repo, f.leadEnv, "status", id), "undelivered_messages")
		}) {
			t.Fatalf("the question did not reopen the Worker:\n%s", f.ok(t, f.repo, f.leadEnv, "status", id))
		}
	}
	askClosedPane("t1", task.Pane)
	report(f.show(t, "t1"), "second answer")
	if out := f.ok(t, f.repo, f.leadEnv, "status", "t1"); !strings.Contains(out, "second answer") {
		t.Fatalf("status kept the old Report:\n%s", out)
	}
	f.ok(t, f.repo, f.leadEnv, "close", "t1")
	if out, err := f.command(t, f.repo, f.leadEnv, "send", "t1", "One more"); err == nil || !strings.Contains(out, "posse status t1") {
		t.Fatalf("send to a closed Research Task: %v\n%s", err, out)
	}
	// A Review of a Report points at a Research Task, not a Change.
	review := f.start(t, "t2", "review", "review_of: t1\n")
	report(review, "first verdict", "--verdict", "pass")
	askClosedPane("t2", review.Pane)
	report(f.show(t, "t2"), "second verdict", "--verdict", "pass")
}
