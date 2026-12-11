package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func TestPublishMapsDeadlineAfterStaleHeadToRetryableLagTimeout(t *testing.T) {
	ctx := context.Background()
	pollCtx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer cancel()

	got := mapPullRequestHeadPollError(context.DeadlineExceeded, ctx, pollCtx, true, true, "previous-head", "expected-head")
	var failure *axi.Error
	if !errors.As(got, &failure) || failure.Code != "pr_head_lag_timeout" || !failure.Retryable || !strings.Contains(failure.Message, "expected-head") {
		t.Fatalf("deadline while waiting for stale head returned %v, want retryable pr_head_lag_timeout", got)
	}
}

func TestGreenhousePRReleaseDoesNotRequirePrivateCandidatePromotion(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	defer fixture.db.Close()
	freezeCILoopWithReview(t, fixture, 0, 0, "full-pipeline")
	plan, err := fixture.task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	attachPRFixtureSandbox(t, fixture)
	if _, err := fixture.db.ClaimBranchAuthor(context.Background(), fixture.repo, fixture.task.Branch, fixture.task.ID, 1, fixture.headSHA, fixture.headSHA, false); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "push", "origin", fixture.task.Branch)
	prURL := "https://github.com/acme/shop/pull/17"
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET pr_url=?,profile='worker',launches=1 WHERE id=?`, prURL, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fixture.task.PRURL = prURL
	fixture.task.Profile = "worker"
	fixture.task.Launches = 1
	if _, err := fixture.db.EnsureDelivery(context.Background(), fixture.task.ID, "", prURL, "publish"); err != nil {
		t.Fatal(err)
	}
	fixture.setGraphQLState(t, "OPEN", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", fixture.headSHA)
	removeFixtureTaskPane(fixture)
	if code, output, stderr := fixture.run("pr", "release", "t1", "--policy", "release"); code != 0 {
		t.Fatalf("release Greenhouse full-pipeline PR while CI is pending: %d %s %s", code, output, stderr)
	}
	otherID, err := fixture.db.CreateTask(context.Background(), fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "reuse released Sandbox", State: store.StateSpawning, MergeMode: "pr", Branch: "posse/t2", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	other := store.Task{ID: otherID, ProjectID: fixture.project.ID, Seq: 2, Type: "change", Branch: "posse/t2", BaseRef: "main"}
	reused, err := acquireSandbox(context.Background(), fixture.db, fixture.project, other, fixture.home, "warm", nil)
	if err != nil {
		t.Fatalf("queued Task could not acquire the released Worker slot: %v", err)
	}
	if reused.Path != fixture.worktree {
		t.Fatalf("queued Task acquired %s, want released Sandbox %s", reused.Path, fixture.worktree)
	}
}

func TestPRMergeRefusesStaleHeadBeforeGate(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	gateMarker := filepath.Join(fixture.root, "gate-ran")
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\nmerge_mode = \"pr\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\ngate = [\"touch "+gateMarker+"\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.requireCurrentTarget(t)
	targetTip := fixture.advanceTarget(t, false, true)
	code, output, stderr := fixture.run("merge", "t1")
	if code == 0 || !strings.Contains(output, "pr_branch_behind") || !strings.Contains(output, targetTip) {
		t.Fatalf("stale PR did not refuse before its Gate: exit=%d output=%s error=%s", code, output, stderr)
	}
	if _, err := os.Stat(gateMarker); !os.IsNotExist(err) {
		t.Fatalf("Gate ran for a branch that was already behind origin/main: %v", err)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || task.State != store.StateDone || task.GatedSHA != "" {
		t.Fatalf("stale branch acquired final Gate evidence: task=%#v err=%v", task, err)
	}
}

func TestMergeRefusesLiveNoMistakesTask(t *testing.T) {
	fixture := newLegacyNoMistakesFixture(t, store.StateDone)
	if err := fixture.db.UpdateTaskMerge(context.Background(), fixture.task.ID, "https://github.com/acme/shop/pull/17", ""); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := fixture.run("merge", "t1")
	if code == 0 || !strings.Contains(output, "no_mistakes_removed") || !strings.Contains(output, "posse teardown t1 --discard") {
		t.Fatalf("Merge accepted a live no-mistakes Task: exit=%d output=%s error=%s", code, output, stderr)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || task.State != store.StateDone || task.GatedSHA != "" {
		t.Fatalf("refused no-mistakes Task acquired merging evidence: task=%#v err=%v", task, err)
	}
}

func TestPRMergePushesGatedBranchAndOpensPullRequest(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	fixture.setGraphQLState(t, "OPEN", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", fixture.task.GatedSHA)

	code, output, errOutput := fixture.run("merge", "t1")
	if code != 0 {
		t.Fatalf("PR merge exit=%d output=%s error=%s", code, output, errOutput)
	}

	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || task.State != store.StateMerging || task.GatedSHA == "" || task.PRURL != "https://github.com/acme/shop/pull/17" {
		t.Fatalf("PR Task was not recorded in merging: %#v, %v", task, err)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.remote, "show-ref", "--hash", "refs/heads/posse/t1")); got != task.GatedSHA {
		t.Fatalf("pushed PR head=%q want gated SHA %q", got, task.GatedSHA)
	}
	notices, err := fixture.db.Notices(context.Background(), fixture.project.ID, false)
	if err != nil || len(notices) != 1 || notices[0].Kind != "pr_opened" {
		t.Fatalf("PR opened Notices = %#v, %v", notices, err)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"pr create", "## Summary", "Worker completion summary", "## Changes", "- worker change", "## Documentation"} {
		if !strings.Contains(string(log), expected) {
			t.Fatalf("gh pr create omitted %q from the structured body: %q", expected, log)
		}
	}
	if !strings.Contains(string(log), "--title E2E Brief title") {
		t.Fatalf("PR title did not come from the Brief: %q", log)
	}
}

func TestPRDescriptionChangesUseRemoteDefaultBranchWhenLocalDefaultIsBehind(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	localBase := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "main"))
	gitTest(t, fixture.repo, "checkout", "--detach", localBase)
	gitTest(t, fixture.repo, "commit", "--allow-empty", "-m", "upstream change")
	gitTest(t, fixture.repo, "push", "origin", "HEAD:main")
	gitTest(t, fixture.worktree, "fetch", "origin")
	gitTest(t, fixture.worktree, "rebase", "--onto", "origin/main", localBase)

	if got := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "main")); got != localBase {
		t.Fatalf("local main moved to %s, want stale base %s", got, localBase)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/remotes/origin/main")); got == localBase {
		t.Fatalf("origin/main did not advance beyond stale local main %s", localBase)
	}
	_, body, err := prDetails(context.Background(), fixture.db, fixture.project, fixture.task, fixture.service.homePath, "", "Worker completion summary", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	changes := strings.SplitN(strings.SplitN(body, "## Changes\n\n", 2)[1], "\n\n## Verification", 2)[0]
	if strings.Contains(changes, "upstream change") || !strings.Contains(changes, "worker change") {
		t.Fatalf("PR Changes should list only commits beyond origin/main, got %q", changes)
	}
}

func TestPublishWritesSevenSectionPullRequestBody(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	brief := "---\ntype: change\ntitle: E2E Brief title\ndone_when: commit exists\nissues: [12]\nrefs: [14]\n---\nE2E intent\n"
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.worktree, "proof.md"), []byte("proof\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "add", "proof.md")
	gitTest(t, fixture.worktree, "commit", "-m", "document proof template")
	fixture.headSHA = strings.TrimSpace(gitTest(t, fixture.worktree, "rev-parse", "HEAD"))
	fixture.setGHHead(t, fixture.headSHA)

	verification := "go test ./internal/app -> pass\ngo vet ./... -> pass"
	proof := "![Updated settings](https://example.com/settings.png)\n\nTests passed in CI."
	risk := "Risk: low\nRollback: revert the merge commit"
	if code, output, stderr := fixture.run("publish", "Worker completion summary", "--verify", verification, "--proof", "## Proof\n\n"+proof, "--risk", "## Risk and rollback\n\n"+risk); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	expectedBody := "## Summary\n\nWorker completion summary\n\n" +
		"## Issue Link\n\nCloses #12\nRefs #14\n\n" +
		"## Changes\n\n- worker change\n- document proof template\n\n" +
		"## Verification\n\n- [x] go test ./internal/app -> pass\n- [x] go vet ./... -> pass\n\n" +
		"## Proof\n\n" + proof + "\n\n" +
		"## Risk And Rollback\n\n" + risk + "\n\n" +
		"## Documentation\n\n- [x] Documentation updated for this change\n- [ ] CLAUDE.md/AGENTS.md updated if needed\n"
	expectedBody = withValidationBlock(expectedBody, fixture.headSHA)
	token := managedPublishTokenFromLog(string(log))
	if token == "" || !strings.Contains(string(log), "--body "+managedPublishBody(expectedBody, token)) {
		t.Fatalf("PR body did not match the tokenized seven-section template: %q", log)
	}
}

func TestPublishAcceptsProseFieldsFromFilesAndStdin(t *testing.T) {
	t.Run("files", func(t *testing.T) {
		fixture := newPRMergeFixture(t, "pr", store.StateWorking)
		values := map[string]string{"summary": "Summary with `$literal`", "verify": "test command -> passed", "proof": "Markdown `proof`", "risk": "Risk: low\nRollback: revert"}
		args := []string{"publish"}
		for field, flag := range map[string]string{"summary": "summary-file", "verify": "verify-file", "proof": "proof-file", "risk": "risk-file"} {
			path := filepath.Join(fixture.root, field+".md")
			if err := os.WriteFile(path, []byte(values[field]), 0o600); err != nil {
				t.Fatal(err)
			}
			args = append(args, "--"+flag, path)
		}
		if code, output, stderr := fixture.run(args...); code != 0 {
			t.Fatalf("publish from files: %d %s %s", code, output, stderr)
		}
		log, err := os.ReadFile(fixture.ghLog)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(log), "Summary with `$literal`") || !strings.Contains(string(log), "test command -> passed") || !strings.Contains(string(log), "Markdown `proof`") {
			t.Fatalf("publish body lost file prose: %s", log)
		}
	})
	t.Run("stdin", func(t *testing.T) {
		fixture := newPRMergeFixture(t, "pr", store.StateWorking)
		old := os.Stdin
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.WriteString("Summary with `$stdin`"); err != nil {
			t.Fatal(err)
		}
		w.Close()
		os.Stdin = r
		t.Cleanup(func() { os.Stdin = old; r.Close() })
		if code, output, stderr := fixture.run("publish", "--summary-file", "-"); code != 0 {
			t.Fatalf("publish from stdin: %d %s %s", code, output, stderr)
		}
		log, err := os.ReadFile(fixture.ghLog)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(log), "Summary with `$stdin`") {
			t.Fatalf("publish body lost stdin summary: %s", log)
		}
	})
}

func TestPublishRefreshOnBehindBranchExplainsTargetMerge(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	if code, output, stderr := fixture.run("publish", "Initial publication"); code != 0 {
		t.Fatalf("initial publish: code=%d output=%s stderr=%s", code, output, stderr)
	}
	if err := fixture.db.UpdateTaskMerge(context.Background(), fixture.task.ID, "https://github.com/acme/shop/pull/17", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.repo, "target-update.txt"), []byte("target update\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.repo, "add", "target-update.txt")
	gitTest(t, fixture.repo, "commit", "-m", "advance target")
	gitTest(t, fixture.repo, "push", "origin", "main")
	code, output, stderr := fixture.run("publish", "--refresh", "Refreshed publication")
	if code == 0 || !strings.Contains(output+stderr, "Merge origin/main into the Task branch") {
		t.Fatalf("refresh did not tell the Worker to merge the behind target: code=%d output=%s stderr=%s", code, output, stderr)
	}
}

func TestPublishWithoutOptionalBodyFieldsWritesDefaults(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	if code, output, stderr := fixture.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	expectedBody := "## Summary\n\nWorker completion summary\n\n" +
		"## Issue Link\n\n" +
		"## Changes\n\n- worker change\n\n" +
		"## Verification\n\n- [ ] Not run; reason: not supplied\n\n" +
		"## Proof\n\n_No proof supplied._\n\n" +
		"## Risk And Rollback\n\nRisk: not stated\nRollback: revert this PR\n\n" +
		"## Documentation\n\n- [ ] Documentation updated for this change\n- [ ] CLAUDE.md/AGENTS.md updated if needed\n"
	expectedBody = withValidationBlock(expectedBody, fixture.headSHA)
	token := managedPublishTokenFromLog(string(log))
	if token == "" || !strings.Contains(string(log), "--body "+managedPublishBody(expectedBody, token)) {
		t.Fatalf("PR body did not include the tokenized optional-field defaults: %q", log)
	}
}

func TestPublishWritesClosingAndReferenceKeywordsToPullRequestBody(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	brief := "---\ntype: change\ntitle: E2E Brief title\ndone_when: commit exists\nticket: 12\nrefs: [18]\n---\nE2E intent\n"
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := fixture.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, keyword := range []string{"Closes #12", "Refs #18"} {
		if !strings.Contains(string(log), keyword) {
			t.Fatalf("PR body omitted %q: %s", keyword, log)
		}
	}
	if strings.Contains(string(log), "Closes #18") {
		t.Fatalf("non-closing reference became a closing link: %s", log)
	}
}

func TestPublishAddsIssueLinksWhenReusingAnExistingPullRequest(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	brief := "---\ntype: change\ntitle: E2E Brief title\ndone_when: commit exists\nissues: [12]\nrefs: [14]\n---\nE2E intent\n"
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	_, currentBody, err := prDetails(context.Background(), fixture.db, fixture.project, fixture.task, fixture.service.homePath, "", "Worker completion summary", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	prURL := "https://github.com/acme/shop/pull/17"
	token, err := fixture.db.EnsurePRBodyMarker(context.Background(), fixture.task.ID, "", prURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GH_BODY", "Maintainer intro\n\n"+managedPublishBody(currentBody, token)+"\n\nMaintainer footer")
	openPR := fmt.Sprintf(`[{"url":"https://github.com/acme/shop/pull/17","headRefName":"posse/t1","headRefOid":"%s"}]`, fixture.headSHA)
	if err := os.WriteFile(fixture.ghOpenPRs, []byte(openPR), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := fixture.run("publish", "Updated worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"pr edit https://github.com/acme/shop/pull/17 --title", "Updated worker completion summary", "Maintainer intro", "Maintainer footer", "Closes #12", "Refs #14"} {
		if !strings.Contains(string(log), expected) {
			t.Fatalf("reused PR body update omitted %q: %s", expected, log)
		}
	}
}

func TestSendToMergeWithoutFailureNoticeReturnsToWorking(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("PR merge exit=%d output=%s error=%s", code, output, errOutput)
	}

	ctx := context.Background()
	notices, err := fixture.db.Notices(ctx, fixture.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "pr_checks_failed" || notice.Kind == "pr_changes_requested" || notice.Kind == "pr_conflict" {
			t.Fatalf("unexpected failure Notice before follow-up send: %#v", notice)
		}
	}
	before, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil || before.State != store.StateMerging || before.GatedSHA == "" {
		t.Fatalf("PR Task was not gated before follow-up send: %#v, %v", before, err)
	}

	code, output, errOutput := fixture.run("send", "t1", "Add the expanded follow-up work.")
	if code != 0 || !strings.Contains(output, "delivered") {
		t.Fatalf("merging follow-up send exit=%d output=%s error=%s", code, output, errOutput)
	}
	after, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil || after.State != store.StateWorking || after.GatedSHA != "" || after.PRURL != before.PRURL {
		t.Fatalf("merging follow-up did not return the same PR Task to working and clear its gated SHA: before=%#v after=%#v err=%v", before, after, err)
	}
}

func TestSendResearchFollowUpNamesResearchAndPriorReport(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateReported)
	defer fixture.db.Close()
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET type='research',state='reported' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks", "t1", "report.md")
	if err := os.MkdirAll(filepath.Dir(reportPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reportPath, []byte("prior findings\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output, errOutput := fixture.run("send", "t1", "Continue the investigation")
	if code != 1 || !strings.Contains(output, "message_refused") || !strings.Contains(output, "Research Task") || !strings.Contains(output, reportPath) || strings.Contains(output, "Change Task") {
		t.Fatalf("Research follow-up guidance exit=%d output=%s error=%s", code, output, errOutput)
	}
}

func TestSendRefusesTerminalTasksWithNextSteps(t *testing.T) {
	cases := []struct {
		name     string
		state    store.State
		taskType string
		next     string
	}{
		{name: "merged", state: store.StateMerged, taskType: "change", next: "Create a new Change Task"},
		{name: "torn-down", state: store.StateTornDown, taskType: "change", next: "Create a new Change Task"},
		{name: "failed", state: store.StateFailed, taskType: "change", next: "posse relaunch t1"},
		{name: "lost", state: store.StateLost, taskType: "change", next: "posse relaunch t1"},
		{name: "failed research", state: store.StateFailed, taskType: "research", next: "posse relaunch t1"},
		{name: "lost research", state: store.StateLost, taskType: "research", next: "posse relaunch t1"},
		{name: "reported", state: store.StateReported, taskType: "research", next: "Research Task"},
		{name: "done non-change", state: store.StateDone, taskType: "research", next: "Research Task"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPRMergeFixture(t, "pr", store.StateDone)
			if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET state=?,type=? WHERE id=?`, tc.state, tc.taskType, fixture.task.ID); err != nil {
				t.Fatal(err)
			}
			code, output, errOutput := fixture.run("send", "t1", "Follow up")
			if code != 1 || !strings.Contains(output, "message_refused") || !strings.Contains(output, "state "+string(tc.state)) || !strings.Contains(output, tc.next) {
				t.Fatalf("send refusal for %s exit=%d output=%s error=%s", tc.state, code, output, errOutput)
			}
		})
	}
}

func TestSendToMergeRefusesWhileMergeIntentRuns(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("PR merge exit=%d output=%s error=%s", code, output, errOutput)
	}
	if err := fixture.db.StartIntent(context.Background(), fixture.project.ID, fixture.task.ID, "merge --execute", "merge", `{}`, os.Getpid()); err != nil {
		t.Fatal(err)
	}

	code, output, errOutput := fixture.run("send", "t1", "Do not interrupt the merge.")
	if code != 1 || !strings.Contains(output, "intent_active") || !strings.Contains(output, "merge --execute") || !strings.Contains(output, "finish") {
		t.Fatalf("send during merge exit=%d output=%s error=%s", code, output, errOutput)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	var queued int
	if queryErr := fixture.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=?`, fixture.task.ID).Scan(&queued); queryErr != nil {
		t.Fatal(queryErr)
	}
	if err != nil || task.State != store.StateMerging || task.GatedSHA == "" || queued != 0 {
		t.Fatalf("send interrupted or queued work during merge: task=%#v queued=%d err=%v", task, queued, err)
	}
}

func TestPRMergeRequiresCleanSandboxAndDoesNotRunLegacyGates(t *testing.T) {
	dirty := newPRMergeFixture(t, "pr", store.StateDone)
	if err := os.WriteFile(filepath.Join(dirty.worktree, "uncommitted.txt"), []byte("uncommitted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, _ := dirty.run("merge", "t1"); code != 1 || !strings.Contains(output, "Task worktree is not clean") {
		t.Fatalf("PR merging did not reject a dirty Sandbox: exit=%d output=%s", code, output)
	}
	if _, err := os.Stat(filepath.Join(dirty.remote, "refs", "heads", "posse", "t1")); !os.IsNotExist(err) {
		t.Fatalf("dirty Sandbox was pushed to origin: %v", err)
	}

	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	configText := "[defaults]\nmerge_mode = \"pr\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\ngate = [\"touch " + filepath.Join(fixture.root, "gate-ran") + "\"]\n"
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("PR merging with a passing Gate exit=%d output=%s error=%s", code, output, errOutput)
	}
	if _, err := os.Stat(filepath.Join(fixture.root, "gate-ran")); !os.IsNotExist(err) {
		t.Fatalf("removed Gate command ran: %v", err)
	}
}

func TestPRMergeIgnoresLegacyFailingGateAndOpensPR(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\nmerge_mode = \"pr\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\ngate = [\"exit 1\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output, _ := fixture.run("merge", "t1")
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	notices, noticeErr := fixture.db.Notices(context.Background(), fixture.project.ID, false)
	remotePRRefs := strings.TrimSpace(gitTest(t, fixture.remote, "for-each-ref", "--format=%(refname)", "refs/heads/posse/"))
	ghLog, readErr := os.ReadFile(fixture.ghLog)
	if code != 0 || err != nil || task.State != store.StateMerging || task.GatedSHA == "" || task.PRURL == "" || noticeErr != nil || countNoticeKind(notices, "gate_failed") != 0 || remotePRRefs == "" || readErr != nil || !strings.Contains(string(ghLog), "pr create") {
		t.Fatalf("legacy Gate blocked or altered PR delivery: exit=%d output=%s task=%#v notices=%#v refs=%q gh=%q errors=%v/%v/%v", code, output, task, notices, remotePRRefs, ghLog, err, noticeErr, readErr)
	}
}

func TestGreenhouseMergeRefusesStaleTarget(t *testing.T) {
	fixture := newPRMergeFixture(t, "greenhouse", store.StateDone)
	ctx := context.Background()
	url := "https://github.com/acme/shop/pull/17"
	if err := fixture.db.UpdateTaskMerge(ctx, fixture.task.ID, url, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.AddSignal(ctx, fixture.task.ID, "done", "Greenhouse pipeline passed", map[string]any{
		"greenhouse_run_id": "run-1", "greenhouse_pending_head": fixture.headSHA, "pr_url": url,
	}); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "push", "origin", "posse/t1:refs/heads/posse/t1")
	fixture.pushGreenhouseCandidate(t)
	fixture.requireCurrentTarget(t)
	targetTip := fixture.advanceTarget(t, false, true)

	code, output, stderr := fixture.run("merge", "t1")
	if code == 0 || !strings.Contains(output, "pr_branch_behind") || !strings.Contains(output, targetTip) {
		t.Fatalf("stale Greenhouse PR did not refuse before merge: exit=%d output=%s error=%s", code, output, stderr)
	}
	task, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil || task.State != store.StateDone || task.GatedSHA != "" {
		t.Fatalf("stale Greenhouse PR acquired merge evidence: task=%#v err=%v", task, err)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil || strings.Contains(string(log), "pr merge") {
		t.Fatalf("stale Greenhouse PR reached forge merge: %q, %v", log, err)
	}
}

func TestGreenhouseMergeUsesPullRequestLifecycle(t *testing.T) {
	fixture := newPRMergeFixture(t, "greenhouse", store.StateDone)
	ctx := context.Background()
	url := "https://github.com/acme/shop/pull/17"
	if err := fixture.db.UpdateTaskMerge(ctx, fixture.task.ID, url, ""); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.SetTaskGatedSHA(ctx, fixture.task.ID, fixture.headSHA); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.AddSignal(ctx, fixture.task.ID, "done", "Greenhouse pipeline passed", map[string]any{
		"greenhouse_run_id": "run-1", "greenhouse_pending_head": fixture.headSHA, "pr_url": url,
	}); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transition(ctx, fixture.task.ID, store.StateDone, store.StateMerging, "cli", "Greenhouse PR ready"); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "push", "origin", "posse/t1:refs/heads/posse/t1")
	fixture.pushGreenhouseCandidate(t)
	fixture.setGHHead(t, fixture.headSHA)
	fixture.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", fixture.headSHA)
	observation := store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: fixture.task.ID, PRURL: url,
		HeadSHA: fixture.headSHA, State: "OPEN", Checks: marshalJSON(checkSnapshot{State: "SUCCESS"}),
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}
	if _, err := fixture.db.RecordPRObservation(ctx, observation, store.PRObservationEffect{}, fixture.task); err != nil {
		t.Fatal(err)
	}

	code, output, stderr := fixture.run("merge", "t1", "--execute", "--user-approved", "User approved the Greenhouse PR")
	if code != 0 {
		t.Fatalf("Greenhouse PR merge exit=%d output=%s error=%s", code, output, stderr)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil || !strings.Contains(string(log), "pr merge") || !strings.Contains(string(log), "--match-head-commit "+fixture.headSHA) {
		t.Fatalf("Greenhouse Task did not use forge merge pinned to gated head: %q, %v", log, err)
	}
	if intent, err := fixture.db.IntentByTask(ctx, fixture.task.ID); err == nil {
		t.Fatalf("Greenhouse PR merge left its merge intent active: %+v", intent)
	} else if !store.IsNotFound(err) {
		t.Fatal(err)
	}
}

func TestPreparePullRequestMergeUsesLiveAuthorityPrecheck(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	ctx := context.Background()
	staleConfig, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(fixture.home, "projects", fixture.project.Name, "config.toml")
	if err := os.WriteFile(configPath, []byte("[autonomy]\nmerge = \"auto\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	task := fixture.task
	task.State = store.StateMerging
	task.AutonomyMerge = "auto"
	err = fixture.service.preparePullRequestMerge(&axi.Context{Context: ctx, Out: &bytes.Buffer{}}, fixture.db, fixture.project, staleConfig, task, true, "", nil)
	var failure *axi.Error
	if !errors.As(err, &failure) || failure.Code != "intent_active" {
		t.Fatalf("PR merge with a newly granted live config = %v, want to pass the authority precheck", err)
	}
}

func TestPRMergeUsesPRTitleInsteadOfItsSingleCommitMessage(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	if err := fixture.db.SetTaskPRTitle(context.Background(), fixture.task.ID, "fix: E2E PR title"); err != nil {
		t.Fatal(err)
	}
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("open PR exit=%d output=%s error=%s", code, output, errOutput)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	fixture.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", task.GatedSHA)
	fixture.setGHHead(t, task.GatedSHA)
	if _, err := fixture.db.RecordPRObservation(context.Background(), store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: task.ID, PRURL: task.PRURL,
		HeadSHA: task.GatedSHA, State: "OPEN", Checks: marshalJSON(checkSnapshot{State: "SUCCESS"}),
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}

	if code, output, _ := fixture.run("merge", "t1", "--execute"); code != 1 || !strings.Contains(output, "merge_approval_required") {
		t.Fatalf("merge without approval exit=%d output=%s", code, output)
	}
	if code, output, errOutput := fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR"); code != 0 {
		t.Fatalf("approved PR merge exit=%d output=%s error=%s", code, output, errOutput)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil || !strings.Contains(string(log), "--squash") || !strings.Contains(string(log), "--match-head-commit "+task.GatedSHA) || !strings.Contains(string(log), "--subject fix: E2E PR title (#17)") {
		t.Fatalf("gh pr merge did not use the PR title, pin the gated SHA and configured method: %q, %v", log, err)
	}
}

func TestAlreadyMergedPRDoesNotRecordUnauthorizedMergeApproval(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	ctx := context.Background()
	if code, output, stderr := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("prepare PR merge: %d %s %s", code, output, stderr)
	}
	task, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(fixture.home, "projects", fixture.project.Name, "config.toml")
	if err := os.WriteFile(configPath, []byte("[autonomy]\nmerge = \"auto\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleConfig, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, []byte("[autonomy]\nmerge = \"ask\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET autonomy_land='auto' WHERE id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	task, err = fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	fixture.setGHHead(t, task.GatedSHA)
	t.Setenv("POSSE_TEST_GH_MERGE_COMMIT", task.GatedSHA)
	fixture.setGraphQLState(t, "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", task.GatedSHA, task.GatedSHA)
	if _, err := fixture.db.RecordPRObservation(ctx, store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: task.ID, PRURL: task.PRURL,
		HeadSHA: task.GatedSHA, State: "OPEN", Checks: `{"state":"SUCCESS"}`,
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = fixture.service.mergePullRequest(&axi.Context{Context: ctx, Out: &output}, fixture.db, fixture.project, staleConfig, task, "", store.Intent{})
	var failure *axi.Error
	if !errors.As(err, &failure) || failure.Code != "merge_approval_required" {
		t.Fatalf("already-merged PR without live authority or User quote = %v, want merge_approval_required", err)
	}
	var approvals int
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE task_id=? AND action='merge'`, task.ID).Scan(&approvals); err != nil || approvals != 0 {
		t.Fatalf("unauthorized external merge was recorded as authorized: approvals=%d err=%v", approvals, err)
	}
	quote := "User approved the already-merged PR"
	if err := fixture.service.mergePullRequest(&axi.Context{Context: ctx, Out: &output}, fixture.db, fixture.project, staleConfig, task, quote, store.Intent{}); err != nil {
		t.Fatalf("reconcile already-merged PR with User approval: %v", err)
	}
	var actor, recordedQuote string
	if err := fixture.db.QueryRowContext(ctx, `SELECT actor,user_quote FROM approvals WHERE task_id=? AND action='merge' ORDER BY id DESC LIMIT 1`, task.ID).Scan(&actor, &recordedQuote); err != nil || actor != "user" || recordedQuote != quote {
		t.Fatalf("approved external merge audit = actor %q quote %q err %v", actor, recordedQuote, err)
	}
}

func TestPRMergeRequiresGreenObservationForGatedHead(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("open PR exit=%d output=%s error=%s", code, output, errOutput)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET autonomy_land='auto' WHERE id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "projects", "shop", "config.toml"), []byte("[autonomy]\nmerge = \"auto\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.setGHHead(t, task.GatedSHA)

	code, output, _ := fixture.run("merge", "t1", "--execute")
	if code != 1 || !strings.Contains(output, "checks_not_green") {
		t.Fatalf("merge without an observation exit=%d output=%s", code, output)
	}
	pending := store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: task.ID, PRURL: task.PRURL,
		HeadSHA: task.GatedSHA, State: "OPEN", Checks: marshalJSON(checkSnapshot{State: "PENDING"}),
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}
	if _, err := fixture.db.RecordPRObservation(context.Background(), pending, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}

	code, output, _ = fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR")
	if code != 1 || !strings.Contains(output, "checks_not_green") {
		t.Fatalf("merge with pending checks exit=%d output=%s", code, output)
	}
	if approved, err := fixture.db.HasApproval(context.Background(), task.ID, "merge"); err != nil || approved {
		t.Fatalf("pending checks recorded merge approval: approved=%v err=%v", approved, err)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil || strings.Contains(string(log), "pr merge") {
		t.Fatalf("pending PR was merged: log=%q err=%v", log, err)
	}

	green := pending
	green.Checks = marshalJSON(checkSnapshot{State: "SUCCESS"})
	if _, err := fixture.db.RecordPRObservation(context.Background(), green, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
	differentHead := green
	differentHead.HeadSHA = strings.Repeat("f", 40)
	if _, err := fixture.db.RecordPRObservation(context.Background(), differentHead, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
	code, output, _ = fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR")
	if code != 1 || !strings.Contains(output, "checks_not_green") {
		t.Fatalf("merge with a green observation of a different head exit=%d output=%s", code, output)
	}
	log, err = os.ReadFile(fixture.ghLog)
	if err != nil || strings.Contains(string(log), "pr merge") {
		t.Fatalf("PR with a different latest head observation was merged: log=%q err=%v", log, err)
	}

	if _, err := fixture.db.RecordPRObservation(context.Background(), green, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
	if code, output, errOutput := fixture.run("merge", "t1", "--execute"); code != 0 {
		t.Fatalf("merge with green checks exit=%d output=%s error=%s", code, output, errOutput)
	}
	log, err = os.ReadFile(fixture.ghLog)
	if err != nil || !strings.Contains(string(log), "pr merge") || !strings.Contains(string(log), "--match-head-commit "+task.GatedSHA) {
		t.Fatalf("green PR was not merged at the gated SHA: log=%q err=%v", log, err)
	}
}

func TestPRMergeReturnsTaskToDoneWhenRemoteHeadMoved(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("open PR exit=%d output=%s error=%s", code, output, errOutput)
	}
	taskBefore, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	fixture.setGraphQLState(t, "OPEN", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", taskBefore.GatedSHA)
	fixture.setGHHead(t, strings.Repeat("f", 40))

	code, output, _ := fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR")
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if code != 1 || !strings.Contains(output, "branch_moved") || err != nil || task.State != store.StateDone || task.GatedSHA != "" {
		t.Fatalf("moved PR head did not return Task to done: exit=%d output=%s task=%#v err=%v", code, output, task, err)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil || strings.Contains(string(log), "pr merge") {
		t.Fatalf("moved PR head was merged: log=%q err=%v", log, err)
	}
}

func TestNoMistakesDoneSignalIsRefused(t *testing.T) {
	fixture := newLegacyNoMistakesFixture(t, store.StateWorking)
	code, output, errOutput := fixture.run("signal", "done", "Worker completion summary", "--pr", "https://github.com/acme/shop/pull/17")
	if code == 0 || !strings.Contains(output, "no_mistakes_removed") {
		t.Fatalf("no-mistakes done Signal was accepted: exit=%d output=%s error=%s", code, output, errOutput)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || task.State != store.StateWorking || task.PRURL != "" {
		t.Fatalf("refused no-mistakes Signal changed the Task: %#v, %v", task, err)
	}
}

func TestTeardownRemovesExactMergedNoMistakesBranch(t *testing.T) {
	fixture := newLegacyNoMistakesFixture(t, store.StateWorking)
	ctx := context.Background()

	sandboxBase := filepath.Join(fixture.home, "pool", fixture.project.Name)
	if err := os.MkdirAll(sandboxBase, 0o700); err != nil {
		t.Fatal(err)
	}
	sandbox, err := fixture.db.AcquireSandbox(ctx, fixture.project.ID, fixture.task.ID, sandboxBase)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.repo, "worktree", "move", fixture.worktree, sandbox.Path)
	if err := lockSandbox(ctx, fixture.repo, sandbox.Path, fixture.task.Seq); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, fixture.repo, "merge", "--squash", fixture.task.Branch); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.repo, "commit", "-m", "squash merge no-mistakes PR")
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state='merged' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO pr_observations(project_id,task_id,pr_url,head_sha,state,observed_at) VALUES(?,?,?,?,?,?)`, fixture.project.ID, fixture.task.ID, "", fixture.headSHA, "MERGED", 1); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.service.Herdr.(*herdr.Fake).SnapshotValue = herdr.Snapshot{}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	result, err := fixture.service.teardownTask(ctx, fixture.db, fixture.project, cfg, task, false, "")
	if err != nil || !result.BranchRemoved {
		t.Fatalf("Teardown did not remove the exact merged no-mistakes branch: result=%#v err=%v", result, err)
	}
	if _, err := gitOutput(ctx, fixture.repo, "rev-parse", "--verify", "refs/heads/"+task.Branch); !isMissingGitRef(err) {
		t.Fatalf("merged no-mistakes branch remains: %v", err)
	}
}

func TestTeardownPreservesAdvancedMergedNoMistakesBranch(t *testing.T) {
	fixture := newLegacyNoMistakesFixture(t, store.StateWorking)
	ctx := context.Background()

	sandboxBase := filepath.Join(fixture.home, "pool", fixture.project.Name)
	if err := os.MkdirAll(sandboxBase, 0o700); err != nil {
		t.Fatal(err)
	}
	sandbox, err := fixture.db.AcquireSandbox(ctx, fixture.project.ID, fixture.task.ID, sandboxBase)
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.repo, "worktree", "move", fixture.worktree, sandbox.Path)
	if err := lockSandbox(ctx, fixture.repo, sandbox.Path, fixture.task.Seq); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sandbox.Path, "follow-up.txt"), []byte("follow-up after merged head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, sandbox.Path, "add", "follow-up.txt")
	gitTest(t, sandbox.Path, "commit", "-m", "follow-up after merged no-mistakes PR")
	advancedSHA := strings.TrimSpace(gitTest(t, sandbox.Path, "rev-parse", "HEAD"))
	gitTest(t, fixture.repo, "cherry-pick", fixture.headSHA)
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state='merged' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO pr_observations(project_id,task_id,pr_url,head_sha,state,observed_at) VALUES(?,?,?,?,?,?)`, fixture.project.ID, fixture.task.ID, "", fixture.headSHA, "MERGED", 1); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.service.Herdr.(*herdr.Fake).SnapshotValue = herdr.Snapshot{}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.teardownTask(ctx, fixture.db, fixture.project, cfg, task, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/"+task.Branch)); got != advancedSHA {
		t.Fatalf("Teardown changed the advanced no-mistakes branch tip to %s, want %s", got, advancedSHA)
	}
}

func TestPRMergeDoesNotWriteBranchTrackingConfig(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("PR merge exit=%d output=%s error=%s", code, output, errOutput)
	}
	config, err := os.ReadFile(filepath.Join(fixture.repo, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), `[branch "posse/t1"]`) || strings.Contains(string(config), "merge = refs/heads/posse/t1") {
		t.Fatalf("PR merging added branch tracking config to the User's Project: %s", config)
	}
}

func TestPublishRefusesExistingPRToDifferentFrozenTarget(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "config.toml"), []byte("[defaults]\nmerge_mode = \"pr\"\ntarget_branch = \"staging\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prURL := "https://github.com/acme/shop/pull/105"
	openPRs := fmt.Sprintf(`[{"url":%q,"headRefName":%q,"headRefOid":%q,"baseRefName":"staging","headRepository":{"nameWithOwner":"acme/shop"}}]`, prURL, f.task.Branch, f.headSHA)
	if err := os.WriteFile(f.ghOpenPRs, []byte(openPRs), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GH_FILTER_BASE", "1")

	code, output, stderr := f.run("publish", "Worker completion summary")
	if code != 1 || !strings.Contains(output, "pr_target_mismatch") || !strings.Contains(output, prURL) || !strings.Contains(output, "staging") || !strings.Contains(output, "main") {
		t.Fatalf("publish did not refuse the PR to a different target: exit=%d output=%s stderr=%s", code, output, stderr)
	}
	log, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(log), "pr create") {
		t.Fatalf("publish created a duplicate PR instead of refusing: %s", log)
	}
}

func TestWorkerPublishesPRToFrozenNonDefaultTarget(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	sandbox := attachPRFixtureSandbox(t, f)
	gitTest(t, f.repo, "branch", "staging", "main")
	gitTest(t, f.repo, "push", "origin", "staging")
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET target_branch='staging' WHERE id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	f.task.TargetBranch = "staging"
	t.Setenv("POSSE_TEST_GH_BASE_BRANCH", "staging")
	url := "https://github.com/acme/shop/pull/17"

	for i := 0; i < 2; i++ {
		if i == 1 {
			openPRs := fmt.Sprintf(`[{"url":%q,"headRefName":"posse/t1","headRefOid":%q}]`, url, f.headSHA)
			if err := os.WriteFile(f.ghOpenPRs, []byte(openPRs), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 || !strings.Contains(output, url) {
			t.Fatalf("publish attempt %d: %d %s %s", i+1, code, output, stderr)
		}
	}
	log, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(log), "pr create") != 1 || !strings.Contains(string(log), "--base staging") {
		t.Fatalf("publish did not reuse one PR with frozen target staging: %s", log)
	}

	if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "config.toml"), []byte("[defaults]\nmerge_mode = \"pr\"\ntarget_branch = \"main\"\nauto_teardown = \"finished\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := f.run("signal", "done", "Worker completion summary", "--pr", url); code != 0 {
		t.Fatalf("done against frozen target: %d %s %s", code, output, stderr)
	}
	if code, output, stderr := f.run("merge", "t1"); code != 0 {
		t.Fatalf("merge against frozen target: %d %s %s", code, output, stderr)
	}
	f.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", f.headSHA)
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, cfg, true); err != nil {
		t.Fatalf("watch PR on frozen target: %v", err)
	}
	task, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || task.TargetBranch != "staging" || task.State != store.StateMerging {
		t.Fatalf("frozen target or merging state changed: %+v %v", task, err)
	}
	if code, output, stderr := f.run("merge", "t1", "--execute", "--user-approved", "User approved the PR"); code != 0 {
		t.Fatalf("merge: %d %s %s", code, output, stderr)
	}
	gitTest(t, f.worktree, "push", "origin", "posse/t1:refs/heads/staging")
	f.setGraphQLState(t, "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", f.headSHA, f.headSHA)
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, cfg, true); err != nil {
		t.Fatalf("watch merged PR: %v", err)
	}
	fake, ok := f.service.Herdr.(*herdr.Fake)
	if !ok {
		t.Fatal("fixture does not use the fake Herdr adapter")
	}
	fake.SnapshotValue.Agents = []herdr.Agent{{Name: "posse-shop-t1-1", PaneID: "w2:p1"}}
	adapter := &changingSnapshotAdapter{Fake: fake, snapshot: fake.SnapshotValue}
	f.service.Herdr = adapter
	removeFixtureTaskPane(f)
	t.Chdir(f.repo)
	if err := f.service.autoTeardownMergedTasks(context.Background(), f.db, f.project, cfg); err != nil {
		t.Fatalf("teardown merged Task: %v", err)
	}
	task, err = f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || task.State != store.StateTornDown || task.TargetBranch != "staging" {
		notices, _ := f.db.Notices(context.Background(), f.project.ID, false)
		t.Fatalf("non-default target Task teardown = %+v, notices=%+v, panes=%+v calls=%+v, err=%v", task, notices, adapter.currentSnapshot().Panes, fake.Calls, err)
	}
	if _, err := f.db.SandboxByTask(context.Background(), task.ID); err == nil || sandbox.ID == 0 {
		t.Fatalf("Task sandbox was not released: sandbox=%+v err=%v", sandbox, err)
	}
}

func TestGreenhouseStaleRefreshNamesReviewCommand(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("[defaults]\nmerge_mode = \"pr\"\nmerge_method = \"squash\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
	if _, err := f.db.ExecContext(context.Background(), `INSERT OR REPLACE INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, f.task.ID, encoded); err != nil {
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
	if code, output, stderr := f.run("signal", "done", "Request Greenhouse review", "--head", head); code != 0 {
		t.Fatalf("request Greenhouse review: %d %s %s", code, output, stderr)
	}
	gitTest(t, f.repo, "commit", "--allow-empty", "-m", "advance target")
	gitTest(t, f.repo, "push", "origin", "main")
	if code, output, _ := f.run("publish", "--refresh", "Greenhouse review"); code == 0 || !strings.Contains(output, "pr_branch_behind") || !strings.Contains(output, "posse signal done") || !strings.Contains(output, "--head <sha>") || !strings.Contains(output, "do not pass --pr") {
		t.Fatalf("stale-target refresh did not name the review request command: %d %s", code, output)
	}
}

func TestGreenhouseFullPipelineAcceptHeadPublishesAndMergesExactHead(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("[defaults]\nmerge_mode = \"pr\"\nmerge_method = \"squash\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	freezeCILoopWithReview(t, f, 2, 0, "full-pipeline")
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
	if _, err := f.db.ExecContext(context.Background(), `INSERT OR REPLACE INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, f.task.ID, encoded); err != nil {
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
	if code, output, _ := f.run("signal", "done", "Greenhouse prepublication test", "--pr", "https://github.com/acme/shop/pull/17"); code == 0 || !strings.Contains(output, "signal_invalid") || !strings.Contains(output, "posse signal done") || !strings.Contains(output, "--head") || !strings.Contains(output, "omit --pr") {
		t.Fatalf("unpublished Greenhouse head refusal omitted its next command: %d %s", code, output)
	}
	if code, output, stderr := f.run("signal", "done", "Greenhouse prepublication test", "--head", head); code != 0 {
		t.Fatalf("prepublication done: %d %s %s", code, output, stderr)
	}
	task, err := f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil || task.State != store.StateDone || task.PRURL != "" {
		t.Fatalf("prepublication Signal state = %+v, %v", task, err)
	}
	if code, output, _ := f.run("publish", "Greenhouse prepublication test"); code == 0 || !strings.Contains(output, "full-pipeline requires a passing Greenhouse Verdict") || !strings.Contains(output, "without --pr") {
		t.Fatalf("publish without Verdict did not name the review request command: %d %s", code, output)
	}
	findings := store.Verdict{TaskID: task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Head: head, Target: head, ReviewBase: head, Outcome: "findings", Blocking: 1, Mode: "gate"}
	if recorded, err := f.db.RecordGreenhouseVerdict(context.Background(), findings, func(context.Context) (string, error) { return head, nil }); err != nil || !recorded {
		t.Fatalf("record no-blocker findings Verdict = %v, %v", recorded, err)
	}
	if code, output, _ := f.run("publish", "Greenhouse prepublication test"); code == 0 || !strings.Contains(output, "full-pipeline requires a passing Greenhouse Verdict") {
		t.Fatalf("publish after findings Verdict was not refused: %d %s", code, output)
	}
	quote := "I accept the remaining Greenhouse findings on this exact head."
	decision, err := f.db.RaiseDecision(context.Background(), store.DecisionRequest{ProjectID: f.project.ID, TaskID: task.ID, Kind: "review_cap", Origin: reviewCapOrigin(task, head), Question: "Accept this exact head?", Options: []string{"accept-head"}})
	if err != nil {
		t.Fatal(err)
	}
	decision, err = f.db.AnswerDecision(context.Background(), f.project.ID, decision.ID, "accept-head", quote)
	if err != nil {
		t.Fatal(err)
	}
	result, err := f.db.ExecContext(context.Background(), `INSERT INTO review_patterns(ship_task_id,seq,key,title,rule,root_cause,fix_guidance,created_round) VALUES(?,1,'P-1','Validate accepted input','Validate external input','Missing validation','Add validation',1)`, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	patternID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `INSERT INTO review_findings(ship_task_id,seq,pattern_id,fingerprint,round,repository,path,symbol,excerpt,line_at_report,head_sha,severity,origin,in_scope,state) VALUES(?,1,?,?,1,?,'internal/input.go','parseInput','unvalidated value',1,?,'P1','introduced',1,'open')`, task.ID, patternID, strings.Repeat("a", 64), f.project.Name, head); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := f.run("apply", fmt.Sprint(decision.ID)); code != 0 {
		t.Fatalf("apply exact-head acceptance: %d %s %s", code, output, stderr)
	}
	messages, err := f.db.UndeliveredTaskMessages(context.Background(), task.ID)
	if err != nil || len(messages) == 0 || !strings.Contains(messages[len(messages)-1].Body, "Publish it unchanged") {
		t.Fatalf("accept-head did not queue publication instruction: %+v %v", messages, err)
	}
	if code, output, stderr := f.run("publish", "Greenhouse prepublication test"); code != 0 {
		t.Fatalf("publish after exact-head acceptance: %d %s %s", code, output, stderr)
	}
	if body, err := os.ReadFile(f.ghLog); err != nil || !strings.Contains(string(body), quote) || !strings.Contains(string(body), "Validate accepted input") {
		t.Fatalf("PR body omitted the accepted finding or User quote: %s %v", body, err)
	}
	if got := strings.TrimSpace(gitTest(t, f.remote, "rev-parse", "refs/heads/posse/t1")); got != head {
		t.Fatalf("published head %s, want %s", got, head)
	}
	if code, output, stderr := f.run("signal", "working", "Publication instruction received"); code != 0 {
		t.Fatalf("reopen after publication: %d %s %s", code, output, stderr)
	}
	turn, err := f.db.TaskTurnToken(context.Background(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := f.run("signal", "done", "Published exact Greenhouse head", "--head", head, "--pr", "https://github.com/acme/shop/pull/17", "--turn", turn); code != 0 {
		t.Fatalf("done after publication: %d %s %s", code, output, stderr)
	}
	publishedTask, err := f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil || publishedTask.State != store.StateDone || publishedTask.GatedSHA != head {
		t.Fatalf("published Greenhouse head was not gated on done: task=%+v err=%v", publishedTask, err)
	}
	cfgForCI, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	forge, err := forgeForRepository(context.Background(), f.project.Root, cfgForCI, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.processCIObservation(context.Background(), f.db, f.project, publishedTask, store.PRObservation{PRURL: publishedTask.PRURL, State: "OPEN", HeadSHA: head}, []failedCheck{{Name: "integration", URL: "https://checks.example/integration", RunID: "123", JobID: "456"}}, forge, ""); err != nil {
		t.Fatalf("queue failed check on published Greenhouse head: %v", err)
	}
	var ciMessages, ciRounds, ciNotices int
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=? AND body LIKE '%Required CI checks failed%'`, task.ID).Scan(&ciMessages); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM validation_fix_rounds WHERE ship_task_id=? AND kind='ci'`, task.ID).Scan(&ciRounds); err != nil {
		t.Fatal(err)
	}
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='ci_fix_queued'`, task.ID).Scan(&ciNotices); err != nil {
		t.Fatal(err)
	}
	if ciMessages != 1 || ciRounds != 1 || ciNotices != 1 {
		t.Fatalf("published Greenhouse CI repair: messages=%d rounds=%d ci_fix_queued=%d, want 1/1/1", ciMessages, ciRounds, ciNotices)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE messages SET status='delivered',delivered_at=? WHERE task_id=? AND body LIKE '%Required CI checks failed%'`, time.Now().UnixMilli(), task.ID); err != nil {
		t.Fatal(err)
	}
	cfgForReconcile, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.reconcileGreenhouseRepositoryPrepublication(context.Background(), f.db, f.home, f.project, cfgForReconcile); err != nil {
		t.Fatalf("reconcile published completion: %v", err)
	}
	notices, err := f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "greenhouse_review_failed" {
			t.Fatalf("published completion raised a Greenhouse failure Notice: %+v", notice)
		}
	}
	latestSignals, err := f.db.TaskSignals(context.Background(), task.ID, 2)
	if err != nil || len(latestSignals) < 2 || latestSignals[0].Note != "Published exact Greenhouse head" || strings.Contains(latestSignals[0].DataJSON, "greenhouse_pending_head") {
		t.Fatalf("published completion re-entered Greenhouse prepublication: %+v %v", latestSignals, err)
	}
	var candidates int
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM validation_candidates WHERE task_id=?`, task.ID).Scan(&candidates); err != nil || candidates != 0 {
		t.Fatalf("private candidates = %d, %v; want none", candidates, err)
	}
	task, err = f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	cfgForGate, err := config.Load(f.home, f.project.Name)
	if err != nil || !greenhouseFullPipelineTaskWithConfig(task, cfgForGate, "") || !greenhouseFullPipelineTask(task) {
		t.Fatalf("Greenhouse full-pipeline Task was not recognized for merge: provider=%s review=%s err=%v", plan.ReviewProvider, plan.Review, err)
	}
	if targets, targetErr := changeCandidateTargets(context.Background(), f.db, f.project, task); targetErr != nil || len(targets) != 1 || targets[0].Commit != head {
		t.Fatalf("Greenhouse merge targets = %+v, %v", targets, targetErr)
	}
	if code, output, stderr := f.run("merge", "t1"); code != 0 {
		t.Fatalf("merge after Gate-passed publication: %d %s %s", code, output, stderr)
	}
	mergedTask, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || mergedTask.State != store.StateMerging || mergedTask.GatedSHA != head {
		t.Fatalf("merge was not gated at the reviewed head: %+v %v", mergedTask, err)
	}
	f.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", head)
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := f.run("merge", "t1", "--execute", "--user-approved", "User approved the Greenhouse-reviewed PR"); code != 0 {
		t.Fatalf("execute Gate-passed merge: %d %s %s", code, output, stderr)
	}
	gitTest(t, f.worktree, "push", "origin", "posse/t1:refs/heads/main")
	f.setGraphQLState(t, "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", head, head)
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	mergedTask, err = f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || mergedTask.GatedSHA != head || mergedTask.MergedRef != head {
		t.Fatalf("merged head differs from passing Gate head %s: %+v %v", head, mergedTask, err)
	}
}

func TestWorkerPublishesSignalsAndLeadGatesWatchesAndMerges(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("[defaults]\nmerge_mode = \"pr\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	url := "https://github.com/acme/shop/pull/17"
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 || !strings.Contains(output, url) {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	if got := strings.TrimSpace(gitTest(t, f.remote, "rev-parse", "refs/heads/posse/t1")); got != f.headSHA {
		t.Fatalf("published %s instead of %s", got, f.headSHA)
	}
	if code, output, _ := f.run("signal", "done", "Worker completion summary"); code != 1 || !strings.Contains(output, "requires --pr") {
		t.Fatalf("missing URL: %d %s", code, output)
	}
	if code, output, stderr := f.run("signal", "done", "Worker completion summary", "--pr", url); code != 0 {
		t.Fatalf("done: %d %s %s", code, output, stderr)
	}
	if code, output, stderr := f.run("merge", "t1"); code != 0 {
		t.Fatalf("merge: %d %s %s", code, output, stderr)
	}
	task, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || task.State != store.StateMerging || task.PRURL != url || task.GatedSHA != f.headSHA {
		t.Fatalf("not watching published PR: %+v %v", task, err)
	}
	log, _ := os.ReadFile(f.ghLog)
	if strings.Count(string(log), "pr create") != 1 {
		t.Fatalf("Lead recreated the Worker's PR: %s", log)
	}
	notices, _ := f.db.Notices(context.Background(), f.project.ID, false)
	if countNoticeKind(notices, "pr_opened") != 1 {
		t.Fatalf("missing PR notice: %+v", notices)
	}
	f.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", f.headSHA)
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	notices, _ = f.db.Notices(context.Background(), f.project.ID, false)
	if countNoticeKind(notices, "merge_ready") != 1 {
		t.Fatalf("PR watch missed checks and review: %+v", notices)
	}
	if code, output, _ := f.run("merge", "t1", "--execute"); code != 1 || !strings.Contains(output, "merge_approval_required") {
		t.Fatalf("merge without approval: %d %s", code, output)
	}
	if code, output, stderr := f.run("merge", "t1", "--execute", "--user-approved", "User approved the PR"); code != 0 {
		t.Fatalf("merge: %d %s %s", code, output, stderr)
	}
	log, _ = os.ReadFile(f.ghLog)
	if !strings.Contains(string(log), "--match-head-commit "+f.headSHA) {
		t.Fatalf("merge was not pinned: %s", log)
	}
}

func TestWorkerPublishAdoptsExistingPR(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	gitTest(t, f.worktree, "push", "origin", "refs/heads/posse/t1:refs/heads/posse/t1")
	if err := os.WriteFile(f.ghOpenPRs, []byte(`[{"url":"https://github.com/acme/shop/pull/17","headRefName":"posse/t1","headRefOid":"`+f.headSHA+`"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("adopt: %d %s %s", code, output, stderr)
	}
	log, _ := os.ReadFile(f.ghLog)
	if strings.Contains(string(log), "pr create") {
		t.Fatalf("duplicate PR created: %s", log)
	}
}

func TestWorkerPublishReportsUnexpectedPRHeadMismatch(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	gitTest(t, fixture.worktree, "push", "origin", "refs/heads/posse/t1:refs/heads/posse/t1")
	if err := os.WriteFile(filepath.Join(fixture.worktree, "follow-up.txt"), []byte("follow-up\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "add", "follow-up.txt")
	gitTest(t, fixture.worktree, "commit", "-m", "follow-up commit")
	newHead := strings.TrimSpace(gitTest(t, fixture.worktree, "rev-parse", "HEAD"))
	unexpectedHead := strings.Repeat("f", 40)
	openPRs := fmt.Sprintf(`[{"url":"https://github.com/acme/shop/pull/17","headRefName":"posse/t1","headRefOid":"%s"}]`, unexpectedHead)
	if err := os.WriteFile(fixture.ghOpenPRs, []byte(openPRs), 0o600); err != nil {
		t.Fatal(err)
	}

	code, output, stderr := fixture.run("publish", "Worker follow-up")
	if code != 1 || !strings.Contains(output, unexpectedHead) || !strings.Contains(output, newHead) || !strings.Contains(output, "branch_moved") {
		t.Fatalf("unexpected PR head did not report branch_moved with both heads: exit=%d output=%s stderr=%s", code, output, stderr)
	}
	if got := strings.TrimSpace(gitTest(t, fixture.remote, "rev-parse", "refs/heads/posse/t1")); got != newHead {
		t.Fatalf("publish did not push the expected Task head before checking the PR: got=%s want=%s", got, newHead)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(log), "pr list") != 1 {
		t.Fatalf("publish should reject an unexpected PR head without polling: %s", log)
	}
}

func TestWorkerDoneAcceptsMergedPRAfterSourceBranchDeletion(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	sandbox := attachPRFixtureSandbox(t, fixture)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte(`[defaults]
merge_mode = "pr"
merge_method = "squash"
auto_teardown = "finished"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := fixture.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	gitTest(t, fixture.worktree, "push", "origin", "--delete", "posse/t1")
	t.Setenv("POSSE_TEST_GH_VIEW_STATE", "MERGED")
	mergeCommit := fixture.headSHA
	fixture.setGraphQLState(t, "MERGED", "SUCCESS", "APPROVED", "MERGEABLE", mergeCommit, fixture.headSHA)

	if code, output, stderr := fixture.run("signal", "done", "Worker completion summary", "--pr", "https://github.com/acme/shop/pull/17"); code != 0 {
		t.Fatalf("done after merged PR source deletion: %d %s %s", code, output, stderr)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || task.State != store.StateDone || task.PRURL != "https://github.com/acme/shop/pull/17" {
		t.Fatalf("done Signal was not recorded: %#v, %v", task, err)
	}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.pollProjectPullRequests(context.Background(), fixture.db, fixture.project, cfg, true); err != nil {
		t.Fatalf("watch merged PR after done Signal: %v", err)
	}

	fake, ok := fixture.service.Herdr.(*herdr.Fake)
	if !ok {
		t.Fatal("fixture does not use the fake Herdr adapter")
	}
	fake.SnapshotValue.Agents = []herdr.Agent{{Name: "posse-shop-t1-1", PaneID: "w2:p1"}}
	fixture.service.Herdr = &changingSnapshotAdapter{Fake: fake, snapshot: fake.SnapshotValue}
	removeFixtureTaskPane(fixture)
	fixture.test.Chdir(fixture.repo)
	if _, err := fixture.service.prepareProject(context.Background(), fixture.db, fixture.project); err != nil {
		t.Fatalf("reconcile merged PR after done Signal: %v", err)
	}
	task, err = fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || task.State != store.StateTornDown || task.MergedRef != mergeCommit {
		t.Fatalf("merged PR did not merge and teardown: %#v, %v", task, err)
	}
	releasedSandbox, err := fixture.db.SandboxByTask(context.Background(), task.ID)
	if err == nil {
		t.Fatalf("auto-teardown left Sandbox held: %#v", releasedSandbox)
	}
	sandboxes, err := fixture.db.Sandboxes(context.Background(), fixture.project.ID)
	if err != nil || len(sandboxes) != 1 || sandboxes[0].ID != sandbox.ID || sandboxes[0].State != "idle" || sandboxes[0].TaskID != 0 {
		t.Fatalf("safe merged Task Sandbox was not released: %#v, %v", sandboxes, err)
	}
	observation, err := fixture.db.LatestPRObservation(context.Background(), task.ID)
	if err != nil || observation.State != "MERGED" || observation.MergeCommit != mergeCommit {
		t.Fatalf("merge observation did not record the merge commit: %#v, %v", observation, err)
	}
}

func TestWorkerDoneRejectsUnsafeMergedPRAfterSourceBranchDeletion(t *testing.T) {
	for _, tc := range []struct {
		name, state, source, branch, base, head, dirty, want string
	}{
		{name: "open PR", state: "OPEN", want: "pr_head_mismatch"},
		{name: "fork source", state: "MERGED", source: "other/shop", want: "pr_head_mismatch"},
		{name: "wrong task branch", state: "MERGED", branch: "posse/other", want: "pr_head_mismatch"},
		{name: "wrong target branch", state: "MERGED", base: "develop", want: "pr_head_mismatch"},
		{name: "mismatched PR head", state: "MERGED", head: strings.Repeat("f", 40), want: "pr_head_mismatch"},
		{name: "dirty worktree", state: "MERGED", dirty: "late change", want: "signal_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPRMergeFixture(t, "pr", store.StateWorking)
			if code, output, stderr := fixture.run("publish", "Worker completion summary"); code != 0 {
				t.Fatalf("publish: %d %s %s", code, output, stderr)
			}
			gitTest(t, fixture.worktree, "push", "origin", "--delete", "posse/t1")
			t.Setenv("POSSE_TEST_GH_VIEW_STATE", tc.state)
			if tc.source != "" {
				t.Setenv("POSSE_TEST_GH_SOURCE", tc.source)
			}
			if tc.branch != "" {
				t.Setenv("POSSE_TEST_GH_HEAD_BRANCH", tc.branch)
			}
			if tc.base != "" {
				t.Setenv("POSSE_TEST_GH_BASE_BRANCH", tc.base)
			}
			if tc.head != "" {
				fixture.setGHHead(t, tc.head)
			}
			if tc.dirty != "" {
				if err := os.WriteFile(filepath.Join(fixture.worktree, "late-change.txt"), []byte(tc.dirty), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			code, output, _ := fixture.run("signal", "done", "Worker completion summary", "--pr", "https://github.com/acme/shop/pull/17")
			task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
			if code != 1 || !strings.Contains(output, tc.want) || err != nil || task.State != store.StateWorking || task.PRURL != "" {
				t.Fatalf("unsafe PR accepted: %d %s %+v %v", code, output, task, err)
			}
		})
	}
}

func TestWorkerDoneRejectsForeignOrMovedPR(t *testing.T) {
	for _, tc := range []struct{ name, url, source, head, want string }{
		{"foreign URL", "https://github.com/other/shop/pull/17", "acme/shop", "", "pr_url_invalid"},
		{"fork source", "https://github.com/acme/shop/pull/17", "other/shop", "", "pr_head_mismatch"},
		{"moved head", "https://github.com/acme/shop/pull/17", "acme/shop", strings.Repeat("f", 40), "pr_head_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPRMergeFixture(t, "pr", store.StateWorking)
			if code, output, _ := f.run("publish", "Worker completion summary"); code != 0 {
				t.Fatalf("publish: %d %s", code, output)
			}
			if tc.source != "" {
				t.Setenv("POSSE_TEST_GH_SOURCE", tc.source)
			}
			if tc.head != "" {
				f.setGHHead(t, tc.head)
			}
			code, output, _ := f.run("signal", "done", "Worker completion summary", "--pr", tc.url)
			task, err := f.db.Task(context.Background(), f.project.ID, "t1")
			if code != 1 || !strings.Contains(output, tc.want) || err != nil || task.State != store.StateWorking || task.PRURL != "" {
				t.Fatalf("invalid PR accepted: %d %s %+v %v", code, output, task, err)
			}
		})
	}
}

func TestClosedWorkerPRMustBeReplacedBeforeRemerge(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	url := "https://github.com/acme/shop/pull/17"
	if code, out, _ := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s", code, out)
	}
	if code, out, _ := f.run("signal", "done", "Worker completion summary", "--pr", url); code != 0 {
		t.Fatalf("done: %d %s", code, out)
	}
	if code, out, _ := f.run("merge", "t1"); code != 0 {
		t.Fatalf("merge: %d %s", code, out)
	}
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	f.setGraphQLState(t, "CLOSED", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", f.headSHA)
	t.Setenv("POSSE_TEST_GH_VIEW_STATE", "CLOSED")
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := f.run("merge", "t1"); code != 1 || !strings.Contains(out, "pr_closed") {
		t.Fatalf("relied on closed Worker PR: %d %s", code, out)
	}
	task, _ := f.db.Task(context.Background(), f.project.ID, "t1")
	if task.PRURL != url || task.State != store.StateMerging {
		t.Fatalf("discarded closed PR URL: %+v", task)
	}
}

func TestWorkerPublishRestrictedToPRModeAndOwnBranch(t *testing.T) {
	for _, mode := range []string{"local", "no-mistakes"} {
		t.Run(mode, func(t *testing.T) {
			var f *prMergeFixture
			if mode == "no-mistakes" {
				f = newLegacyNoMistakesFixture(t, store.StateWorking)
			} else {
				f = newPRMergeFixture(t, mode, store.StateWorking)
			}
			if code, output, _ := f.run("publish", "Worker completion summary"); code != 1 || !strings.Contains(output, "publish_refused") {
				t.Fatalf("unexpected publish: %d %s", code, output)
			}
			if got := strings.TrimSpace(gitTest(t, f.remote, "for-each-ref", "--format=%(refname)", "refs/heads/posse/")); got != "" {
				t.Fatalf("published branch in %s mode: %s", mode, got)
			}
		})
	}
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	gitTest(t, f.worktree, "checkout", "--detach")
	if code, output, _ := f.run("publish", "Worker completion summary"); code != 1 || !strings.Contains(output, "publish_refused") {
		t.Fatalf("published detached HEAD: %d %s", code, output)
	}
}

func TestLeadDoesNotGateMovedWorkerPR(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	if code, output, _ := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s", code, output)
	}
	if code, output, _ := f.run("signal", "done", "Worker completion summary", "--pr", "https://github.com/acme/shop/pull/17"); code != 0 {
		t.Fatalf("done: %d %s", code, output)
	}
	f.setGHHead(t, strings.Repeat("f", 40))
	if code, output, _ := f.run("merge", "t1"); code != 1 || !strings.Contains(output, "pr_head_mismatch") {
		t.Fatalf("gated moved PR: %d %s", code, output)
	}
	task, _ := f.db.Task(context.Background(), f.project.ID, "t1")
	if task.State != store.StateDone || task.GatedSHA != "" {
		t.Fatalf("moved PR reached merging: %+v", task)
	}
}

func TestUpRefusesNoMistakesConfigWithItsReplacement(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	configPath := filepath.Join(fixture.home, "config.toml")
	if err := os.WriteFile(configPath, []byte("[defaults]\nmerge_mode = \"no-mistakes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.service.herdrContext = func() bool { return true }
	code, output, _ := fixture.run("up", "--claude")
	if code != 1 || !strings.Contains(output, "config_migration_required") || !strings.Contains(output, configPath+": defaults.merge_mode: no-mistakes was removed; use pr") || !strings.Contains(output, "posse config set defaults.merge_mode pr") {
		t.Fatalf("up did not name the no-mistakes replacement: exit=%d output=%s", code, output)
	}
}

func TestLeadInstructionsExplainPRAndCheckoutNoticeActions(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	code, output, errOutput := fixture.run("lead")
	if code != 0 {
		t.Fatalf("lead instructions exit=%d output=%s error=%s", code, output, errOutput)
	}
	for _, expected := range []string{"pr_opened", "pr_checks_failed", "pr_changes_requested", "pr_conflict", "merge_ready", "pr_merged", "pr_closed", "pr_watch_failing", "root_behind", "root_fetch_failing", "head_discontinuity", "Autonomy"} {
		if !strings.Contains(output, expected) {
			t.Errorf("Lead instructions omit PR handling for %q: %s", expected, output)
		}
	}
	for _, expected := range []string{"Done and merging Change Tasks accept follow-up instructions through `posse send <task> <message>`", "delivery returns them to working", "merging Task can receive it before those Notices", "After the Worker's next done Signal, run `posse merge` again", "merge `origin/<target>` into the Task branch", "posse publish --rewrite --user-approved", "relay the User's exact words to the Worker", "A `branch_rewritten` Notice is routine", "--verify", "--proof", "--risk", "screenshots/images", "test/log evidence", "rollback details", "--user-approved", "<User's words>", "posse retries automatically", "tell the User if it persists", "report the affected repositories when the failure persists"} {
		if !strings.Contains(output, expected) {
			t.Errorf("Lead instructions omit recovery guidance %q: %s", expected, output)
		}
	}
}

type prMergeFixture struct {
	test      *testing.T
	root      string
	repo      string
	remote    string
	headSHA   string
	worktree  string
	home      string
	ghLog     string
	ghState   string
	ghOpenPRs string
	ghHead    string
	bin       string
	service   *Service
	db        *store.DB
	project   store.Project
	task      store.Task
	output    bytes.Buffer
	errOut    bytes.Buffer
}

func (fixture *prMergeFixture) pushGreenhouseCandidate(t *testing.T) {
	t.Helper()
	t.Setenv("POSSE_TEST_GH_GREENHOUSE", "1")
	t.Setenv("POSSE_TEST_GH_HEAD_BRANCH", "greenhouse/run-1")
	gitTest(t, fixture.worktree, "push", "origin", "posse/t1:refs/heads/greenhouse/run-1")
}

func freezeCILoop(t *testing.T, fixture *prMergeFixture, maxFixRounds, rerunCancelled int) {
	freezeCILoopWithReview(t, fixture, maxFixRounds, rerunCancelled, "none")
}

func freezeCILoopWithReview(t *testing.T, fixture *prMergeFixture, maxFixRounds, rerunCancelled int, review string) {
	t.Helper()
	freezeCILoopConfig(t, fixture, config.CILoop{MaxFixRounds: maxFixRounds, RerunCancelled: rerunCancelled}, review)
}

func freezeCILoopConfig(t *testing.T, fixture *prMergeFixture, ci config.CILoop, review string) {
	t.Helper()
	brief := []byte("---\ntype: change\ntitle: CI loop test\ndone_when: checks are resolved\n---\n## Intent\nUser words (verbatim): \"Retain this exact request.\"\nGoal: keep the request.\nLead assumptions: none.\n")
	plan, err := taskplan.Resolve(taskplan.Request{
		Brief:     taskplan.Select("brief", "change.md", brief),
		Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "author", Profile: config.Profile{Kind: "claude"}},
		Delivery:  "pr", Autonomy: config.Autonomy{Review: "ask", Merge: "ask"},
		Paths: taskplan.Paths{Scratch: filepath.Join(fixture.home, "scratch", "shop", "t1"), Output: filepath.Join(fixture.home, "projects", "shop", "tasks", "t1")},
		ValidationLoops: &taskplan.ValidationLoops{
			Review: config.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1"},
			CI:     ci,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan.Review = review
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET plan_json=?,gated_sha=? WHERE id=?`, encoded, fixture.headSHA, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, fixture.task.ID, encoded); err != nil {
		t.Fatal(err)
	}
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
}

func TestDeleteMergedRemoteBranchRequiresCurrentMergedPRHead(t *testing.T) {
	for _, scenario := range []string{"merged", "legacy-gh", "advanced", "open", "closed"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newPRMergeFixture(t, "pr", store.StateDone)
			fixture.task.PRURL = "https://github.com/acme/shop/pull/17"
			gitTest(t, fixture.root, "--git-dir", fixture.remote, "symbolic-ref", "HEAD", "refs/heads/main")
			gitTest(t, fixture.worktree, "push", "origin", "refs/heads/posse/t1:refs/heads/posse/t1")
			t.Setenv("POSSE_TEST_GH_VIEW_STATE", map[string]string{"merged": "MERGED", "legacy-gh": "MERGED", "advanced": "MERGED", "open": "OPEN", "closed": "CLOSED"}[scenario])
			if scenario == "legacy-gh" {
				t.Setenv("POSSE_TEST_GH_LEGACY_REPOSITORY", "1")
			}
			if scenario == "advanced" {
				gitTest(t, fixture.worktree, "commit", "--allow-empty", "-m", "advance after merge")
				gitTest(t, fixture.worktree, "push", "origin", "refs/heads/posse/t1:refs/heads/posse/t1")
			}
			removed, err := deleteMergedRemoteBranch(context.Background(), fixture.project, fixture.task, config.Config{}, fixture.headSHA)
			if err != nil {
				t.Fatalf("deleteMergedRemoteBranch: %v", err)
			}
			wantRemoved := scenario == "merged" || scenario == "legacy-gh"
			if removed != wantRemoved {
				t.Fatalf("removed = %t, want %t", removed, wantRemoved)
			}
			ref := "refs/heads/posse/t1"
			remote := gitTest(t, fixture.repo, "ls-remote", "--heads", "origin", ref)
			if wantRemoved && strings.TrimSpace(remote) != "" {
				t.Fatalf("merged remote branch remains: %s", remote)
			}
			if scenario == "advanced" && !strings.Contains(remote, strings.TrimSpace(gitTest(t, fixture.worktree, "rev-parse", "HEAD"))) {
				t.Fatalf("advanced branch was not preserved: %s", remote)
			}
			if (scenario == "open" || scenario == "closed") && strings.TrimSpace(remote) == "" {
				t.Fatalf("unmerged remote branch was deleted")
			}
		})
	}
}

// newLegacyNoMistakesFixture models a Task admitted with the no-mistakes Merge
// Mode before its removal; current config can no longer select it.
func newLegacyNoMistakesFixture(t *testing.T, state store.State) *prMergeFixture {
	t.Helper()
	fixture := newPRMergeFixture(t, "pr", state)
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET landing_mode='no-mistakes' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	fixture.task = task
	return fixture
}

func newPRMergeFixture(t *testing.T, mode string, state store.State) *prMergeFixture {
	t.Helper()
	root := t.TempDir()
	guardGitProcesses(t, root)
	repo := filepath.Join(root, "repo")
	remote := filepath.Join(root, "origin.git")
	worktree := filepath.Join(root, "sandbox")
	home := filepath.Join(root, "posse")
	initRepo(t, repo)
	gitTest(t, root, "init", "--bare", remote)
	gitTest(t, repo, "remote", "add", "origin", remote)
	gitTest(t, repo, "push", "-u", "origin", "main")
	gitTest(t, repo, "remote", "set-head", "origin", "main")
	gitTest(t, repo, "config", "remote.origin.url", "https://github.com/acme/shop.git")
	gitTest(t, repo, "config", "url.file://"+remote+".insteadOf", "https://github.com/acme/shop.git")
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", worktree, "refs/heads/main")
	if err := os.WriteFile(filepath.Join(worktree, "change.txt"), []byte("worker change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktree, "add", "change.txt")
	gitTest(t, worktree, "commit", "-m", "worker change")
	if err := os.MkdirAll(filepath.Join(home, "projects", "shop", "tasks", "t1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "projects", "shop", "tasks", "t1", "brief.md"), []byte("---\ntype: change\ntitle: E2E Brief title\ndone_when: commit exists\n---\nE2E intent\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[defaults]\nmerge_mode = \""+mode+"\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Errorf("close PR fixture database: %v", err)
		}
	})
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "change", Title: "E2E PR title", State: store.StateSpawning, MergeMode: mode, Branch: "posse/t1", BaseRef: "main", WorktreePath: worktree, HerdrWorkspaceID: "w2", PaneID: "w2:p1", PaneLabel: "posse:shop:t1", AutonomyMerge: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), taskID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if state == store.StateDone {
		if _, err := db.AddSignal(context.Background(), taskID, "done", "Worker completion summary", nil); err != nil {
			t.Fatal(err)
		}
		if err := db.Transition(context.Background(), taskID, store.StateWorking, store.StateDone, "worker", "Worker completion summary"); err != nil {
			t.Fatal(err)
		}
	}
	fakeHerdr := herdr.NewFake()
	fakeHerdr.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{
		{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "idle"},
		{PaneID: "w2:p1", WorkspaceID: "w2", Label: "posse:shop:t1", CWD: worktree, Agent: "claude", AgentStatus: "idle"},
	}}
	service := testService(home, fakeHerdr)
	fixture := &prMergeFixture{
		test: t, root: root, repo: repo, remote: remote, worktree: worktree, home: home,
		ghLog: filepath.Join(root, "gh.log"), ghState: filepath.Join(root, "gh-state.json"), ghHead: filepath.Join(root, "gh-head"),
		ghOpenPRs: filepath.Join(root, "gh-open-prs.json"),
		bin:       filepath.Join(root, "bin"),
		service:   service, db: db, project: project,
	}
	fixture.headSHA = strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))
	fixture.task, err = db.Task(context.Background(), project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	fixture.installFakeGH(t)
	return fixture
}

func removeFixtureTaskPane(fixture *prMergeFixture) {
	remove := func(snapshot herdr.Snapshot) herdr.Snapshot {
		panes := snapshot.Panes[:0]
		for _, pane := range snapshot.Panes {
			if pane.PaneID != fixture.task.PaneID && pane.Label != fixture.task.PaneLabel {
				panes = append(panes, pane)
			}
		}
		snapshot.Panes = panes
		agents := snapshot.Agents[:0]
		for _, agent := range snapshot.Agents {
			if agent.PaneID != fixture.task.PaneID {
				agents = append(agents, agent)
			}
		}
		snapshot.Agents = agents
		return snapshot
	}
	switch adapter := fixture.service.Herdr.(type) {
	case *herdr.Fake:
		adapter.SnapshotValue = remove(adapter.SnapshotValue)
	case *changingSnapshotAdapter:
		adapter.mu.Lock()
		adapter.snapshot = remove(adapter.snapshot)
		adapter.mu.Unlock()
	}
}

// requireCurrentTarget enables ADR 0019's current-target rule, which is off
// by default, in the fixture's User config.
func (fixture *prMergeFixture) requireCurrentTarget(t *testing.T) {
	t.Helper()
	path := filepath.Join(fixture.home, "config.toml")
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(content), "[defaults]\n", "[defaults]\nrequire_current_target = true\n", 1)
	if updated == string(content) {
		t.Fatalf("fixture config has no [defaults] table: %s", content)
	}
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fixture *prMergeFixture) installFakeGH(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(fixture.bin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$POSSE_TEST_GH_LOG"
if [ "${POSSE_TEST_GH_FAIL:-}" != "" ]; then printf 'fake gh unavailable\n' >&2; exit 1; fi
case "$1 $2" in
  "run rerun") printf 'rerun requested\n' ;;
  "run list") printf '%s\n' "${POSSE_TEST_GH_TARGET_RUNS:-[]}" ;;
  "run view")
    if [ "${7:-}" = "jobs" ]; then if [ -n "${POSSE_TEST_GH_TARGET_JOBS:-}" ]; then printf '%s\n' "$POSSE_TEST_GH_TARGET_JOBS"; else printf '{"jobs":[]}\n'; fi
    elif [ "${4:-}" = "--repo" ] && [ "${6:-}" = "--json" ]; then printf '{"attempt":1,"status":"completed","headSha":"%s"}\n' "$(cat "$POSSE_TEST_GH_HEAD")"
    elif [ "${POSSE_TEST_GH_RUN_LOG_JOB:-}" = "$4" ]; then printf '%s\n' "$POSSE_TEST_GH_RUN_LOG_FOR_JOB"; elif [ -n "${POSSE_TEST_GH_RUN_LOG:-}" ]; then printf '%s\n' "$POSSE_TEST_GH_RUN_LOG"; else printf 'unit failed log\n'; fi ;;
  "api graphql")
    if [ -n "${POSSE_TEST_GH_POLL_GATE:-}" ] && [ ! -e "$POSSE_TEST_GH_POLL_GATE.started" ]; then
      printf '%s\n' "$*" > "$POSSE_TEST_GH_POLL_GATE.query"
      mv "$POSSE_TEST_GH_POLL_GATE.query" "$POSSE_TEST_GH_POLL_GATE.started"
      while [ ! -e "$POSSE_TEST_GH_POLL_GATE" ]; do sleep 0.01; done
    fi
    if [ -n "${POSSE_TEST_GH_DELAY:-}" ]; then sleep "$POSSE_TEST_GH_DELAY"; fi
    if [ -n "${POSSE_TEST_GH_ADVANCE_SHA:-}" ]; then
      git -C "$POSSE_TEST_GH_ADVANCE_REPO" push origin "$POSSE_TEST_GH_ADVANCE_SHA:refs/heads/${POSSE_TEST_GH_ADVANCE_BRANCH:-main}" >/dev/null
    fi
    cat "$POSSE_TEST_GH_STATE"
    # A .next state answers every later query, as after a merge.
    if [ -e "$POSSE_TEST_GH_STATE.next" ]; then mv "$POSSE_TEST_GH_STATE.next" "$POSSE_TEST_GH_STATE"; fi
    if [ -e "$POSSE_TEST_GH_STATE.exit" ]; then printf 'GraphQL request returned errors\n' >&2; exit 1; fi ;;
  "pr list")
    if [ "${POSSE_TEST_GH_FILTER_BASE:-}" = "1" ]; then
      case "$*" in
        *" --base "*) printf '[]\n' ;;
        *) cat "$POSSE_TEST_GH_OPEN_PRS" ;;
      esac
    else cat "$POSSE_TEST_GH_OPEN_PRS"; fi ;;
  "issue view")
    case "$3" in
      12) printf '{"state":"CLOSED"}\n' ;;
      13) printf 'issue not found\n' >&2; exit 1 ;;
      *) printf '{"state":"OPEN"}\n' ;;
    esac ;;
  "api --hostname")
    for last; do :; done
    case "$last" in
      repos/acme/shop/issues/12/parent) printf '{"number":10,"state":"open"}\n' ;;
      repos/acme/shop/issues/10/sub_issues*) cat "${POSSE_TEST_GH_SUB_ISSUES:-/dev/null}" ;;
      *) printf 'Not Found (HTTP 404)\n' >&2; exit 1 ;;
    esac ;;
  "pr create") printf '%s\n' "$POSSE_TEST_GH_URL" ;;
  "pr edit")
    if [ -n "${POSSE_TEST_GH_EDIT_STDERR:-}" ]; then printf '%s\n' "$POSSE_TEST_GH_EDIT_STDERR" >&2; exit 1; fi
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --title)
          if [ -n "${POSSE_TEST_GH_EDIT_TITLE:-}" ]; then printf '%s' "$2" > "$POSSE_TEST_GH_EDIT_TITLE"; fi
          shift 2 ;;
        --body) printf '%s' "$2" > "$POSSE_TEST_GH_EDIT_BODY"; shift 2 ;;
        --base)
          if [ -n "${POSSE_TEST_GH_BASE_BRANCH_FILE:-}" ]; then printf '%s' "$2" > "$POSSE_TEST_GH_BASE_BRANCH_FILE"; fi
          shift 2 ;;
        *) shift ;;
      esac
    done
    printf 'Edited\n' ;;
  "pr view")
    base="${POSSE_TEST_GH_BASE_BRANCH:-main}"
    if [ -n "${POSSE_TEST_GH_BASE_BRANCH_FILE:-}" ] && [ -f "$POSSE_TEST_GH_BASE_BRANCH_FILE" ]; then base=$(cat "$POSSE_TEST_GH_BASE_BRANCH_FILE"); fi
    case "$*" in
      *"--json title,body"*) python3 -c 'import json,sys; print(json.dumps({"title":sys.argv[1],"body":sys.argv[2]}))' "E2E Brief title" "${POSSE_TEST_GH_BODY-}" ;;
      *"--json body"*) python3 -c 'import json,sys; print(json.dumps({"body":sys.argv[1]}))' "${POSSE_TEST_GH_BODY-}" ;;
      *) if [ -n "${POSSE_TEST_GH_VIEW_FAIL:-}" ]; then printf '%s\n' "$POSSE_TEST_GH_VIEW_FAIL" >&2; exit 1; fi
         state=${POSSE_TEST_GH_VIEW_STATE:-}
         if [ -z "$state" ]; then
           state=OPEN
           if grep -q '\"state\":\"MERGED\"' "$POSSE_TEST_GH_STATE"; then state=MERGED
           elif grep -q '\"state\":\"CLOSED\"' "$POSSE_TEST_GH_STATE"; then state=CLOSED
           fi
         fi
         source=${POSSE_TEST_GH_SOURCE:-acme/shop}
         repository="{\"nameWithOwner\":\"$source\"}"
         # gh 2.46 omits nameWithOwner and names the owner separately.
         if [ -n "${POSSE_TEST_GH_LEGACY_REPOSITORY:-}" ]; then repository="{\"name\":\"${source#*/}\"},\"headRepositoryOwner\":{\"login\":\"${source%%/*}\"}"; fi
         if [ "${POSSE_TEST_GH_GREENHOUSE:-}" = "1" ]; then
           printf '{"url":"%s","state":"%s","headRefOid":"%s","title":"fix: E2E PR title","headRefName":"%s","baseRefName":"%s","headRepository":{"nameWithOwner":"%s"},"number":17,"statusCheckRollup":[{"status":"COMPLETED","conclusion":"SUCCESS"}]}\n' "${POSSE_TEST_GH_VIEW_URL:-$POSSE_TEST_GH_URL}" "$state" "$(cat "$POSSE_TEST_GH_HEAD")" "${POSSE_TEST_GH_HEAD_BRANCH:-posse/t1}" "$base" "$source"
         else
           printf '{"url":"%s","state":"%s","headRefOid":"%s","title":"fix: E2E PR title","headRefName":"%s","baseRefName":"%s","headRepository":%s,"mergeCommit":{"oid":"%s"}}\n' "${POSSE_TEST_GH_VIEW_URL:-$POSSE_TEST_GH_URL}" "$state" "$(cat "$POSSE_TEST_GH_HEAD")" "${POSSE_TEST_GH_HEAD_BRANCH:-posse/t1}" "$base" "$repository" "${POSSE_TEST_GH_MERGE_COMMIT:-}"
         fi ;;
    esac ;;
  "pr merge")
    if [ -n "${POSSE_TEST_GH_MERGE_ADVANCE_SHA:-}" ]; then git -C "$POSSE_TEST_GH_ADVANCE_REPO" push origin "$POSSE_TEST_GH_MERGE_ADVANCE_SHA:refs/heads/main" >/dev/null; fi
    if [ -n "${POSSE_TEST_GH_MERGE_ERROR:-}" ]; then printf '%s\n' "$POSSE_TEST_GH_MERGE_ERROR" >&2; exit 1; fi
    printf 'Merged\n' ;;
  *) printf 'unexpected fake gh command: %s\n' "$*" >&2; exit 90 ;;
esac
`
	if err := os.WriteFile(filepath.Join(fixture.bin, "gh"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fixture.bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("POSSE_TEST_GH_LOG", fixture.ghLog)
	t.Setenv("POSSE_TEST_GH_STATE", fixture.ghState)
	t.Setenv("POSSE_TEST_GH_OPEN_PRS", fixture.ghOpenPRs)
	t.Setenv("POSSE_TEST_GH_HEAD", fixture.ghHead)
	t.Setenv("POSSE_TEST_GH_URL", "https://github.com/acme/shop/pull/17")
	t.Setenv("POSSE_TEST_GH_BODY", "")
	t.Setenv("POSSE_TEST_GH_EDIT_BODY", filepath.Join(fixture.root, "gh-edited-body.md"))
	t.Setenv("POSSE_TEST_GH_FAIL", "")
	t.Setenv("POSSE_TEST_GH_VIEW_FAIL", "")
	t.Setenv("POSSE_TEST_GH_MERGE_COMMIT", "")
	t.Setenv("POSSE_TEST_GH_LEGACY_REPOSITORY", "")
	t.Setenv("POSSE_TEST_GH_CANCELLED", "")
	t.Setenv("POSSE_TEST_GH_RUN_LOG", "")
	t.Setenv("POSSE_TEST_GH_TARGET_RUNS", "")
	t.Setenv("POSSE_TEST_GH_TARGET_JOBS", "")
	t.Setenv("POSSE_TEST_GH_FAILURE_JOB", "")
	t.Setenv("POSSE_TEST_GH_FAILURE_NAME", "")
	t.Setenv("POSSE_TEST_GH_FAILURE_URL", "")
	t.Setenv("POSSE_TEST_GH_ADVANCE_SHA", "")
	t.Setenv("POSSE_TEST_GH_ADVANCE_REPO", fixture.repo)
	t.Setenv("POSSE_TEST_GH_ADVANCE_BRANCH", "main")
	fixture.setGHHead(t, fixture.headSHA)
	if err := os.WriteFile(fixture.ghOpenPRs, []byte("[]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.setGraphQLState(t, "OPEN", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", fixture.headSHA)
}

func (fixture *prMergeFixture) setGHHead(t *testing.T, head string) {
	t.Helper()
	if err := os.WriteFile(fixture.ghHead, []byte(head), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fixture *prMergeFixture) setGraphQLState(t *testing.T, state, checks, review, mergeable, mergeCommit, head string) {
	t.Helper()
	contexts := []any{}
	if checks == "FAILURE" {
		conclusion, detailsURL := "FAILURE", defaultValue(os.Getenv("POSSE_TEST_GH_FAILURE_URL"), "https://checks.example/unit")
		checkName := defaultValue(os.Getenv("POSSE_TEST_GH_FAILURE_NAME"), "unit")
		checkRun := map[string]any{"__typename": "CheckRun", "name": checkName, "status": "COMPLETED", "conclusion": conclusion, "detailsUrl": detailsURL}
		if job := os.Getenv("POSSE_TEST_GH_FAILURE_JOB"); job != "" {
			checkRun["detailsUrl"] = "https://github.com/acme/shop/actions/runs/123/job/" + job
			checkRun["databaseId"] = job
			checkRun["checkSuite"] = map[string]any{"workflowRun": map[string]any{"databaseId": 123}}
		}
		if os.Getenv("POSSE_TEST_GH_CANCELLED") == "1" {
			checkRun["conclusion"] = "CANCELLED"
			checkRun["detailsUrl"] = "https://github.com/acme/shop/actions/runs/123/job/456"
			checkRun["databaseId"] = 456
			checkRun["checkSuite"] = map[string]any{"workflowRun": map[string]any{"databaseId": 123}}
		}
		contexts = append(contexts, checkRun)
	}
	response := map[string]any{"data": map[string]any{"repo1": map[string]any{"pr1": map[string]any{
		"url": "https://github.com/acme/shop/pull/17", "state": state, "headRefOid": head, "baseRefName": defaultValue(os.Getenv("POSSE_TEST_GH_BASE_BRANCH"), "main"), "mergeable": mergeable, "reviewDecision": review,
		"mergeCommit": map[string]any{"oid": mergeCommit}, "statusCheckRollup": map[string]any{"state": checks, "contexts": map[string]any{"nodes": contexts}},
	}}}}
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.ghState, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fixture *prMergeFixture) run(args ...string) (int, string, string) {
	fixture.output.Reset()
	fixture.errOut.Reset()
	cli := fixture.service.CLI()
	cli.Out = &fixture.output
	cli.ErrOut = &fixture.errOut
	cwd := fixture.repo
	if len(args) > 0 && (args[0] == "signal" || args[0] == "publish") {
		cwd = fixture.worktree
	}
	previousCWD, err := os.Getwd()
	if err != nil {
		fixture.test.Fatalf("get test working directory: %v", err)
	}
	previousPWD, hadPWD := os.LookupEnv("PWD")
	if err := os.Chdir(cwd); err != nil {
		fixture.test.Fatalf("change CLI working directory: %v", err)
	}
	_ = os.Setenv("PWD", cwd)
	defer func() {
		if err := os.Chdir(previousCWD); err != nil {
			fixture.test.Errorf("restore test working directory: %v", err)
		}
		if hadPWD {
			_ = os.Setenv("PWD", previousPWD)
		} else {
			_ = os.Unsetenv("PWD")
		}
	}()
	// The fixture has a Task worktree but no Pool Sandbox row. Mark publish
	// as a Worker invocation; restore before the next Lead command.
	if len(args) > 0 && args[0] == "publish" {
		previous, present := os.LookupEnv("POSSE_WORKER_HOME")
		_ = os.Setenv("POSSE_WORKER_HOME", fixture.home)
		defer func() {
			if present {
				_ = os.Setenv("POSSE_WORKER_HOME", previous)
			} else {
				_ = os.Unsetenv("POSSE_WORKER_HOME")
			}
		}()
	}
	actualArgs, agentOnly, changed := normalizeAgentCLIArgs(cli.Root, args)
	code := cli.Run(actualArgs)
	if agentOnly && changed {
		text := decodeCLIJSON(fixture.test, fixture.output.String())
		fixture.output.Reset()
		fixture.output.Write(text)
	}
	return code, fixture.output.String(), fixture.errOut.String()
}

// withValidationBlock appends the Validation block a Change Task without a plan
// renders at head.
func withValidationBlock(body, head string) string {
	block := validationSummary{Head: head, Review: "unknown", Findings: map[string]int{}, CI: "unknown"}.markdown()
	return strings.TrimRight(body, "\n") + "\n\n" + block + "\n"
}

func TestGreenhouseMergeReadinessRequiresExactGatedHeadAndGreenCI(t *testing.T) {
	project := store.Project{ID: 4, Name: "shop"}
	task := store.Task{ID: 9, Seq: 1, Title: "Delivery", State: store.StateDone, MergeMode: "greenhouse", GatedSHA: "gated"}
	for name, current := range map[string]store.PRObservation{
		"green gated head": {PRURL: "https://github.com/acme/shop/pull/1", HeadSHA: "gated", State: "OPEN", Checks: `{"state":"SUCCESS"}`, Review: "APPROVED", Mergeable: "MERGEABLE"},
		"red gated head":   {PRURL: "https://github.com/acme/shop/pull/1", HeadSHA: "gated", State: "OPEN", Checks: `{"state":"FAILURE"}`, Review: "APPROVED", Mergeable: "MERGEABLE"},
		"green moved head": {PRURL: "https://github.com/acme/shop/pull/1", HeadSHA: "next", State: "OPEN", Checks: `{"state":"SUCCESS"}`, Review: "APPROVED", Mergeable: "MERGEABLE"},
	} {
		t.Run(name, func(t *testing.T) {
			effect := prObservationEffect(project, task, current, nil, store.PRObservation{}, false)
			ready := false
			for _, notice := range effect.Notices {
				ready = ready || notice.Kind == "merge_ready"
			}
			if ready != (name == "green gated head") {
				t.Fatalf("merge_ready = %v for observation %+v", ready, current)
			}
		})
	}
}

func TestMergeReadinessWithdrawnWhenGatedPRTurnsRedOrMoves(t *testing.T) {
	project := store.Project{ID: 4, Name: "shop"}
	task := store.Task{ID: 9, Seq: 1, Title: "Delivery", State: store.StateDone, MergeMode: "greenhouse", GatedSHA: "gated"}
	previous := store.PRObservation{HeadSHA: "gated", Checks: `{"state":"SUCCESS"}`, Review: "APPROVED", Mergeable: "MERGEABLE"}
	for name, current := range map[string]store.PRObservation{
		"red":   {PRURL: "https://github.com/acme/shop/pull/1", HeadSHA: "gated", State: "OPEN", Checks: `{"state":"FAILURE"}`, Review: "APPROVED", Mergeable: "MERGEABLE"},
		"moved": {PRURL: "https://github.com/acme/shop/pull/1", HeadSHA: "next", State: "OPEN", Checks: `{"state":"SUCCESS"}`, Review: "APPROVED", Mergeable: "MERGEABLE"},
	} {
		t.Run(name, func(t *testing.T) {
			effect := prObservationEffect(project, task, current, nil, previous, true)
			count := 0
			for _, notice := range effect.Notices {
				if notice.Kind == "merge_readiness_withdrawn" {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("merge readiness withdrawal notices = %d, notices=%+v", count, effect.Notices)
			}
		})
	}
}

func TestPullRequestHeadMismatchHintMatchesCaller(t *testing.T) {
	publish := strings.Join(pullRequestHeadMismatch(store.Intent{Command: "publish"}, "aaa", "bbb").(*axi.Error).Help, " ")
	if !strings.Contains(publish, "re-run `posse publish`") || strings.Contains(publish, "posse merge") {
		t.Fatalf("publish hint does not match a Worker: %s", publish)
	}
	merge := strings.Join(pullRequestHeadMismatch(store.Intent{Command: "merge"}, "aaa", "bbb").(*axi.Error).Help, " ")
	if !strings.Contains(merge, "Re-run `posse merge`") {
		t.Fatalf("merge hint changed: %s", merge)
	}
}
