package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/greenhouse"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestGreenhouseSizeErrorsRaiseNeedsDecision(t *testing.T) {
	for _, tc := range []struct {
		name, reason, measured string
	}{
		{name: "intent", reason: "intent_too_long: 8193 bytes exceeds 8192", measured: "8193 bytes"},
		{name: "prompt", reason: "prompt_exceeds_context (12000 tokens > 8192)", measured: "12000 tokens > 8192"},
		{name: "reviewer", reason: "context_overflow (12000 tokens > 8192)", measured: "12000 tokens > 8192"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPRMergeFixture(t, "local", store.StateWorking)
			freezeCILoopWithReview(t, f, 0, 0, "full-pipeline")
			plan, err := f.task.AdmittedPlan()
			if err != nil {
				t.Fatal(err)
			}
			plan.ReviewProvider = store.GreenhouseReviewProvider
			encoded, err := plan.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.db.SetProjectLead(context.Background(), f.project.ID, "fixture", "lead-pane", "lead"); err != nil {
				t.Fatal(err)
			}
			f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			f.service.greenhouseRound = func(context.Context, greenhouse.Round) (greenhouse.RoundResult, error) {
				calls++
				return greenhouse.RoundResult{}, errors.New(tc.reason)
			}
			binDir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "gb")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(binDir) })
			if err := os.Symlink("/usr/bin/true", filepath.Join(binDir, "greenhouse")); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			if code, output, stderr := f.run("_greenhouse", "review", "t1"); code == 0 {
				t.Fatalf("size error unexpectedly succeeded: %s %s", output, stderr)
			}
			if calls != 1 {
				t.Fatalf("Greenhouse called %d times, want one", calls)
			}
			notices, err := f.db.Notices(context.Background(), f.project.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			if len(notices) != 1 || notices[0].Kind != "needs_decision" || !strings.Contains(notices[0].Summary, tc.reason) || !strings.Contains(notices[0].Summary, tc.measured) {
				t.Fatalf("size-error Notices = %+v, want one needs_decision naming %q and %q", notices, tc.reason, tc.measured)
			}
		})
	}
}

func TestGreenhousePartialReviewCLIEmitsActionableExactHeadNotice(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateWorking)
	freezeCILoopWithReview(t, f, 0, 0, "full-pipeline")
	plan, err := f.task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	plan.ValidationLoops.ReviewParallel = "greenhouse"
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetProjectLead(context.Background(), f.project.ID, "fixture", "lead-pane", "lead"); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(gitTest(t, f.task.WorktreePath, "rev-parse", "HEAD"))
	if _, err := f.db.AddSignal(context.Background(), f.task.ID, "done", "Review requested", map[string]string{"greenhouse_pending_head": head}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transition(context.Background(), f.task.ID, store.StateWorking, store.StateDone, "worker", "Review requested"); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.greenhouseRound = func(context.Context, greenhouse.Round) (greenhouse.RoundResult, error) {
		return greenhouse.RoundResult{Outcome: greenhouse.Settled, Grant: "shop/t1/shop/r1", Result: &greenhouse.HostResult{
			Head: head, Target: head, Verdict: "partial",
			Uncovered: []greenhouse.UncoveredPath{{Path: "large.sql", Reason: "hunk windows exceed 65536 bytes"}},
		}}, nil
	}
	binDir := t.TempDir()
	if err := os.Symlink("/usr/bin/true", filepath.Join(binDir, "greenhouse")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	code, output, stderr := f.run("_greenhouse", "review", "t1")
	if code != 0 || !strings.Contains(output, "verdict: partial") {
		t.Fatalf("partial Greenhouse review CLI = %d %s %s", code, output, stderr)
	}
	verdicts, err := f.db.VerdictsFor(context.Background(), f.task.ID)
	if err != nil || len(verdicts) != 1 || verdicts[0].Outcome != "inconclusive" || verdicts[0].Mode != "gate" || verdicts[0].Blocking != 0 {
		t.Fatalf("persisted partial Greenhouse Verdict = %+v, %v", verdicts, err)
	}
	notices, err := f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil || len(notices) != 1 || notices[0].Kind != "greenhouse_partial_review" {
		t.Fatalf("partial review Notice = %+v, %v", notices, err)
	}
	for _, want := range []string{f.project.Name, head, "large.sql", "hunk windows exceed 65536 bytes"} {
		if !strings.Contains(notices[0].Summary, want) {
			t.Errorf("Notice summary %q does not contain %q", notices[0].Summary, want)
		}
	}
	if err := f.service.raiseNoticeDecisions(context.Background(), f.db, f.project); err != nil {
		t.Fatal(err)
	}
	decisions, err := f.db.Decisions(context.Background(), f.project.ID, true)
	if err != nil || len(decisions) != 1 {
		t.Fatalf("partial coverage Decision = %+v, %v", decisions, err)
	}
	for _, want := range []string{f.project.Name, head, "large.sql", "hunk windows exceed 65536 bytes"} {
		if !strings.Contains(decisions[0].Question, want) {
			t.Errorf("Lead-facing Decision %q does not contain %q", decisions[0].Question, want)
		}
	}
	if code, output, stderr := f.run("watch", "--timeout", "1"); code != 0 || !strings.Contains(output, head) || !strings.Contains(output, "large.sql") {
		t.Fatalf("Lead CLI Notice view = %d %s %s", code, output, stderr)
	}
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.reconcileGreenhouseRepositoryPrepublication(context.Background(), f.db, f.home, f.project, cfg); err != nil {
		t.Fatal(err)
	}
	messages, err := f.db.UndeliveredTaskMessages(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if strings.Contains(message.Body, "Publish this exact head") {
			t.Fatalf("partial Verdict queued publication: %+v", messages)
		}
	}
}

func TestGreenhousePartialReviewWithoutCoverageReportsMissingDetails(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateWorking)
	freezeCILoopWithReview(t, f, 0, 0, "full-pipeline")
	plan, err := f.task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	plan.ValidationLoops.ReviewParallel = "greenhouse"
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetProjectLead(context.Background(), f.project.ID, "fixture", "lead-pane", "lead"); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(gitTest(t, f.task.WorktreePath, "rev-parse", "HEAD"))
	if _, err := f.db.AddSignal(context.Background(), f.task.ID, "done", "Review requested", map[string]string{"greenhouse_pending_head": head}); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transition(context.Background(), f.task.ID, store.StateWorking, store.StateDone, "worker", "Review requested"); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.service.greenhouseRound = func(context.Context, greenhouse.Round) (greenhouse.RoundResult, error) {
		return greenhouse.RoundResult{Outcome: greenhouse.Settled, Grant: "shop/t1/shop/r1", Result: &greenhouse.HostResult{
			Head: head, Target: head, Status: "partial-review", Verdict: "partial", Current: true, UncoveredSource: "result",
		}}, nil
	}
	binDir := t.TempDir()
	if err := os.Symlink("/usr/bin/true", filepath.Join(binDir, "greenhouse")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if code, output, stderr := f.run("_greenhouse", "review", "t1"); code != 0 || !strings.Contains(output, "verdict: partial") {
		t.Fatalf("partial review with omitted coverage = %d %s %s", code, output, stderr)
	}
	verdicts, err := f.db.VerdictsFor(context.Background(), f.task.ID)
	if err != nil || len(verdicts) != 1 || verdicts[0].Outcome != "inconclusive" || verdicts[0].Mode != "gate" {
		t.Fatalf("partial Verdict without coverage = %+v, %v", verdicts, err)
	}
	notices, err := f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil || len(notices) != 1 || notices[0].Kind != "greenhouse_review_failed" {
		t.Fatalf("partial review without coverage Notice = %+v, %v", notices, err)
	}
	for _, want := range []string{f.project.Name, head, "partial review", "no uncovered-path details", "Publication remains blocked"} {
		if !strings.Contains(notices[0].Summary, want) {
			t.Errorf("Notice summary %q does not contain %q", notices[0].Summary, want)
		}
	}
	if err := f.service.raiseNoticeDecisions(context.Background(), f.db, f.project); err != nil {
		t.Fatal(err)
	}
	decisions, err := f.db.Decisions(context.Background(), f.project.ID, true)
	if err != nil || len(decisions) != 0 {
		t.Fatalf("missing coverage created an acceptance Decision: %+v, %v", decisions, err)
	}
	if code, output, stderr := f.run("watch", "--timeout", "1"); code != 0 || !strings.Contains(output, "no uncovered-path details") || !strings.Contains(output, head) {
		t.Fatalf("Lead CLI missing-coverage Notice = %d %s %s", code, output, stderr)
	}
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.reconcileGreenhouseRepositoryPrepublication(context.Background(), f.db, f.home, f.project, cfg); err != nil {
		t.Fatal(err)
	}
	messages, err := f.db.UndeliveredTaskMessages(context.Background(), f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if strings.Contains(message.Body, "Publish this exact head") {
			t.Fatalf("partial review without coverage queued publication: %+v", messages)
		}
	}
}

func TestGateModeGreenhouseUsageIsPersisted(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	truePath, err := exec.LookPath("true")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(truePath, filepath.Join(binDir, "greenhouse")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	f := newPRMergeFixture(t, "local", store.StateWorking)
	cost := 0.004
	f.service.greenhouseRound = func(context.Context, greenhouse.Round) (greenhouse.RoundResult, error) {
		return greenhouse.RoundResult{Outcome: greenhouse.Stale, Result: &greenhouse.HostResult{Usage: &greenhouse.TokenUsage{InputTokens: 10, OutputTokens: 4, CachedInputTokens: 2, CacheWriteTokens: 1, CostUSD: &cost}}}, nil
	}
	if code, output, stderr := f.run("_greenhouse", "review", "t1"); code != 0 {
		t.Fatalf("Greenhouse review: %d %s %s", code, output, stderr)
	}
	total, err := f.db.TaskUsageTotal(context.Background(), f.task.ID)
	if err != nil || !total.Known || !total.KnownCost || total.Input != 30 || total.Output != 12 || total.CacheRead != 6 || total.CacheWrite != 3 || total.CostUSD == nil || *total.CostUSD != cost*3 {
		t.Fatalf("gate-mode review usage = %+v, err=%v", total, err)
	}
}

func TestLegacyInconclusiveQuotaFailureIsBounded(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateWorking)
	freezeCILoopWithReview(t, f, 0, 0, "full-pipeline")
	plan, err := f.task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE task_plan_revisions SET plan_json=? WHERE task_id=? AND revision=1`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetProjectLead(context.Background(), f.project.ID, "fixture", "lead-pane", "lead"); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(context.Background(), f.task.WorktreePath, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	f.service.greenhouseRound = func(context.Context, greenhouse.Round) (greenhouse.RoundResult, error) {
		return greenhouse.RoundResult{}, &greenhouse.TerminalReviewError{Status: "inconclusive", Reason: "quota exhausted"}
	}
	binDir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "gb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(binDir) })
	if err := os.Symlink("/usr/bin/true", filepath.Join(binDir, "greenhouse")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if code, output, stderr := f.run("_greenhouse", "review", "t1"); code == 0 || !strings.Contains(output+stderr, "greenhouse_failed") {
		t.Fatalf("legacy inconclusive quota review: %d %s %s; want bounded failure", code, output, stderr)
	}
	requests, err := f.db.GreenhouseReviewRequests(context.Background(), f.project.ID)
	if err != nil || len(requests) != 1 || requests[0].Outcome != "failed" {
		t.Fatalf("legacy inconclusive quota requests = %+v, %v; want one failed request", requests, err)
	}
	notices, err := f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil || len(notices) != 1 || !strings.Contains(notices[0].Summary, "quota exhausted") {
		t.Fatalf("legacy inconclusive quota notices = %+v, %v; want one explicit failure Notice", notices, err)
	}
	starts := 0
	previous := selfExecCommand
	selfExecCommand = func(...string) (*exec.Cmd, error) {
		starts++
		return exec.Command("true"), nil
	}
	t.Cleanup(func() { selfExecCommand = previous })
	started := false
	if err := f.service.startParallelGreenhouseReviewsTracked(context.Background(), f.db, f.home, f.project, f.task, []store.ReviewTarget{{Repository: f.project.Name, Commit: head}}, &started, false); err != nil {
		t.Fatal(err)
	}
	if started || starts != 0 {
		t.Fatalf("automatic review restarted before quota retry backoff: started=%t, children=%d", started, starts)
	}
	notices, err = f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil || countNoticeKind(notices, "needs_decision") != 0 {
		t.Fatalf("inconclusive quota needs_decision Notices = %+v, %v; want none", notices, err)
	}
}

func TestGreenhouseReviewRecordsCancelledTerminalRunAsFailure(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateWorking)
	freezeCILoopWithReview(t, f, 0, 0, "full-pipeline")
	plan, err := f.task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE task_plan_revisions SET plan_json=? WHERE task_id=? AND revision=1`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetProjectLead(context.Background(), f.project.ID, "fixture", "lead-pane", "lead"); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(context.Background(), f.task.WorktreePath, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	grant := "shop/t1/shop/r1"
	reason := "executor exceeded its 10-minute limit"
	f.service.greenhouseRound = func(context.Context, greenhouse.Round) (greenhouse.RoundResult, error) {
		return greenhouse.RoundResult{Grant: grant, RunID: "cancelled-run"}, &greenhouse.TerminalReviewError{Status: "cancelled", Reason: reason}
	}
	binDir, err := os.MkdirTemp(os.Getenv("TMPDIR"), "gb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(binDir) })
	if err := os.Symlink("/usr/bin/true", filepath.Join(binDir, "greenhouse")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	code, output, stderr := f.run("_greenhouse", "review", "t1")
	if code == 0 {
		t.Fatalf("cancelled Greenhouse review unexpectedly succeeded: %s %s", output, stderr)
	}
	requests, err := f.db.GreenhouseReviewRequests(context.Background(), f.project.ID)
	if err != nil || len(requests) != 1 || requests[0].Outcome != "failed" || requests[0].Grant != grant || requests[0].RequestedHead != head {
		t.Fatalf("cancelled Greenhouse request ledger = %+v, %v; CLI exit=%d stdout=%s stderr=%s", requests, err, code, output, stderr)
	}
	notices, err := f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(notices) != 1 || notices[0].Kind != "greenhouse_review_failed" || !strings.Contains(notices[0].Summary, `status "cancelled"`) || !strings.Contains(notices[0].Summary, reason) {
		t.Fatalf("cancelled Greenhouse failure Notice = %+v", notices)
	}
}
