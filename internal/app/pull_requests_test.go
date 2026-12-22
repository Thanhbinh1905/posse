package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestMergeRefusesLiveNoMistakesTask(t *testing.T) {
	fixture := newLegacyNoMistakesFixture(t, stateDone)
	if err := fixture.db.UpdateTaskMerge(context.Background(), fixture.task.ID, "https://github.com/acme/shop/pull/17", ""); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := fixture.run("merge", "t1")
	if code == 0 || !strings.Contains(output, "migration_failed") || !strings.Contains(output, "posse close t1 --discard") {
		t.Fatalf("Merge accepted a live no-mistakes Task: exit=%d output=%s error=%s", code, output, stderr)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || task.State != store.StateActive || task.GatedSHA != "" {
		t.Fatalf("refused no-mistakes Task acquired merging evidence: task=%#v err=%v", task, err)
	}
}

func TestPRDescriptionChangesUseRemoteDefaultBranchWhenLocalDefaultIsBehind(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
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
	_, body, err := prDetails(context.Background(), fixture.db, fixture.project, fixture.task, fixture.service.homePath, "", publishDescription{summary: "Worker completion summary"})
	if err != nil {
		t.Fatal(err)
	}
	changes := strings.SplitN(strings.SplitN(body, "## Changes\n\n", 2)[1], "\n\n## Verification", 2)[0]
	if strings.Contains(changes, "upstream change") || !strings.Contains(changes, "worker change") {
		t.Fatalf("PR Changes should list only commits beyond origin/main, got %q", changes)
	}
}

func TestVerificationChecklistPreservesAuthoredFormatting(t *testing.T) {
	input := "## Not verified\n\n- Not run because the service is offline\n- [ ] go test ./internal/app: not run\n- [x] go vet ./...: passed"
	if got := verificationChecklist(input); got != input {
		t.Fatalf("verification text changed: got %q, want %q", got, input)
	}
	if got := verificationChecklist(" \n\t"); got != "- [ ] Not run; reason: not supplied" {
		t.Fatalf("empty verification = %q", got)
	}
}

func TestReplaceManagedPublishBodyKeepsOutsideTextAndRejectsMalformedMarkers(t *testing.T) {
	old := "Human note\n" + publishBodyStart + "\nold Posse text\n" + publishBodyEnd + "\nFollow-up"
	got, ok := replaceManagedPublishBody(old, publishBodyStart+"\n\nnew Posse text\n\n"+publishBodyEnd+"\n")
	if !ok || got != "Human note\n"+publishBodyStart+"\n\nnew Posse text\n\n"+publishBodyEnd+"\nFollow-up" {
		t.Fatalf("replacement = %q, marked=%t", got, ok)
	}
	for _, body := range []string{"unmarked", publishBodyStart + " only", publishBodyEnd + " before " + publishBodyStart, publishBodyStart + publishBodyStart + publishBodyEnd} {
		if result, marked := replaceManagedPublishBody(body, "new"); marked || result != body {
			t.Fatalf("malformed body changed: got %q marked=%t", result, marked)
		}
	}
}

func TestPublishWritesSevenSectionPullRequestBody(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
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
	expectedBody := publishBodyStart + "\n\n" +
		"## Summary\n\nWorker completion summary\n\n" +
		"## Issue Link\n\nCloses #12\nRefs #14\n\n" +
		"## Changes\n\n- worker change\n- document proof template\n\n" +
		"## Verification\n\ngo test ./internal/app -> pass\ngo vet ./... -> pass\n\n" +
		"## Proof\n\n" + proof + "\n\n" +
		"## Risk And Rollback\n\n" + risk + "\n\n" +
		"## Documentation\n\n- [x] Documentation updated for this change\n- [ ] CLAUDE.md/AGENTS.md updated if needed\n\n" + publishBodyEnd + "\n"
	if !strings.Contains(string(log), "--body "+expectedBody) {
		t.Fatalf("PR body did not match the seven-section template: %q", log)
	}
}

func TestPublishAcceptsProseFieldsFromFilesAndStdin(t *testing.T) {
	t.Run("files", func(t *testing.T) {
		fixture := newPRMergeFixture(t, "pr", stateWorking)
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
		fixture := newPRMergeFixture(t, "pr", stateWorking)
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

func TestPublishWithoutOptionalBodyFieldsWritesDefaults(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
	if code, output, stderr := fixture.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	expectedBody := publishBodyStart + "\n\n" +
		"## Summary\n\nWorker completion summary\n\n" +
		"## Issue Link\n\n" +
		"## Changes\n\n- worker change\n\n" +
		"## Verification\n\n- [ ] Not run; reason: not supplied\n\n" +
		"## Proof\n\n_No proof supplied._\n\n" +
		"## Risk And Rollback\n\nRisk: not stated\nRollback: revert this PR\n\n" +
		"## Documentation\n\n- [ ] Documentation updated for this change\n- [ ] CLAUDE.md/AGENTS.md updated if needed\n\n" + publishBodyEnd + "\n"
	if !strings.Contains(string(log), "--body "+expectedBody) {
		t.Fatalf("PR body did not include the optional-field defaults: %q", log)
	}
}

func TestPublishWritesClosingAndReferenceKeywordsToPullRequestBody(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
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

func TestSendToMergeWithoutFailureNoticeReturnsToWorking(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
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
	if err != nil || legacyState(before) != stateMerging || before.GatedSHA == "" {
		t.Fatalf("PR Task was not gated before follow-up send: %#v, %v", before, err)
	}

	code, output, errOutput := fixture.run("send", "t1", "Add the expanded follow-up work.")
	if code != 0 || !strings.Contains(output, "delivered") {
		t.Fatalf("merging follow-up send exit=%d output=%s error=%s", code, output, errOutput)
	}
	after, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil || legacyState(after) != stateWorking || after.GatedSHA != "" || after.PRURL != before.PRURL {
		t.Fatalf("merging follow-up did not return the same PR Task to working and clear its gated SHA: before=%#v after=%#v err=%v", before, after, err)
	}
}

func TestSendResearchFollowUpNamesResearchAndPriorReport(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateReported)
	defer fixture.db.Close()
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET type='research' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), fixture.db, fixture.task.ID, "reported"); err != nil {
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
	if code != 1 || !strings.Contains(output, "message_not_ready") || !strings.Contains(output, "Research Task") || !strings.Contains(output, "posse close t1") || !strings.Contains(output, "posse status t1") || strings.Contains(output, "Change Task") {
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
		{name: "merged", state: stateMerged, taskType: "change", next: "Create a new Change Task"},
		{name: "torn-down", state: stateTornDown, taskType: "change", next: "Create a new Change Task"},
		{name: "failed", state: stateFailed, taskType: "change", next: "posse relaunch t1"},
		{name: "failed research", state: stateFailed, taskType: "research", next: "posse relaunch t1"},
		{name: "done non-change", state: stateDone, taskType: "research", next: "Research Task"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newPRMergeFixture(t, "pr", stateDone)
			mustExec(t, fixture.db, `UPDATE tasks SET type=? WHERE id=?`, tc.taskType, fixture.task.ID)
			mustExec(t, fixture.db, `UPDATE task_members SET pr_url='' WHERE task_id=?`, fixture.task.ID)
			if err := declareForTest(context.Background(), fixture.db, fixture.task.ID, string(tc.state)); err != nil {
				t.Fatal(err)
			}
			code, output, errOutput := fixture.run("send", "t1", "Follow up")
			if code != 1 || !strings.Contains(output, "message_not_ready") || !strings.Contains(output, tc.next) {
				t.Fatalf("send refusal for %s exit=%d output=%s error=%s", tc.state, code, output, errOutput)
			}
		})
	}
}

func TestSendToMergeRefusesWhileMergeIntentRuns(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("PR merge exit=%d output=%s error=%s", code, output, errOutput)
	}
	if err := fixture.db.StartAction(context.Background(), fixture.project.ID, fixture.task.ID, "merge --execute", "merge", `{}`, os.Getpid()); err != nil {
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
	if err != nil || legacyState(task) != stateMerging || task.GatedSHA == "" || queued != 0 {
		t.Fatalf("send interrupted or queued work during merge: task=%#v queued=%d err=%v", task, queued, err)
	}
}

func TestGreenhouseMergeUsesPullRequestLifecycle(t *testing.T) {
	fixture := newPRMergeFixture(t, "greenhouse", stateDone)
	ctx := context.Background()
	url := "https://github.com/acme/shop/pull/17"
	if err := fixture.db.UpdateTaskMerge(ctx, fixture.task.ID, url, ""); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.SetTaskGatedSHA(ctx, fixture.task.ID, fixture.headSHA); err != nil {
		t.Fatal(err)
	}
	seedDeclaration(t, fixture.db, fixture.task.ID, "done", "Greenhouse pipeline passed", map[string]any{
		"greenhouse_run_id": "run-1", "greenhouse_pending_head": fixture.headSHA, "pr_url": url,
	})
	if err := declareForTest(ctx, fixture.db, fixture.task.ID, "merging"); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "push", "origin", "posse/t1:refs/heads/posse/t1")
	fixture.pushGreenhouseCandidate(t)
	inspect := `{"run":{"status":"ci-ready","candidate":"` + fixture.headSHA + `"},"delivery":{"current":true,"pr_url":"https://github.com/acme/shop/pull/17","pushed_head":"` + fixture.headSHA + `"}}`
	if err := os.WriteFile(filepath.Join(fixture.bin, "greenhouse"), []byte("#!/bin/sh\nprintf '%s\\n' '"+inspect+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	fixture.setGHHead(t, fixture.headSHA)
	fixture.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", fixture.headSHA)
	observation := store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: fixture.task.ID, PRURL: url,
		HeadSHA: fixture.headSHA, State: "OPEN", Checks: marshalJSON(checkSnapshot{State: "SUCCESS"}),
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}
	current, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.RecordPRObservation(ctx, observation, store.PRObservationEffect{}, current); err != nil {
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
	if intent, err := fixture.db.ActionByTask(ctx, fixture.task.ID); err == nil {
		t.Fatalf("Greenhouse PR merge left its merge intent active: %+v", intent)
	} else if !store.IsNotFound(err) {
		t.Fatal(err)
	}
}

func TestPRMergeUsesPRTitleInsteadOfItsSingleCommitMessage(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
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

	code, output, _ := fixture.run("merge", "t1", "--execute")
	requireFailureCode(t, code == 1, output, "merge_needs_approval")
	if code, output, errOutput := fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR"); code != 0 {
		t.Fatalf("approved PR merge exit=%d output=%s error=%s", code, output, errOutput)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil || !strings.Contains(string(log), "--squash") || !strings.Contains(string(log), "--match-head-commit "+task.GatedSHA) || !strings.Contains(string(log), "--subject fix: E2E PR title (#17)") {
		t.Fatalf("gh pr merge did not use the PR title, pin the gated SHA and configured method: %q, %v", log, err)
	}
}

func TestPRMergeRequiresGreenObservationForGatedHead(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
	if code, output, errOutput := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("open PR exit=%d output=%s error=%s", code, output, errOutput)
	}
	task, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "projects", "shop", "config.toml"), []byte("[autonomy]\nmerge = \"auto\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.setGHHead(t, task.GatedSHA)
	pending := store.PRObservation{ProjectID: fixture.project.ID, TaskID: task.ID, PRURL: task.PRURL, HeadSHA: task.GatedSHA, State: "OPEN", Checks: marshalJSON(checkSnapshot{State: "PENDING"}), Review: "APPROVED", Mergeable: "MERGEABLE"}
	for _, checks := range []checkSnapshot{{State: "PENDING"}, {State: "FAILURE", Failures: []failedCheck{{Name: "unit"}}}} {
		pending.Checks = marshalJSON(checks)
		if _, err := fixture.db.RecordPRObservation(context.Background(), pending, store.PRObservationEffect{}, task); err != nil {
			t.Fatal(err)
		}
		code, output, _ := fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR")
		requireFailureCode(t, code == 1, output, "merge_checks_not_green")
	}
	fixture.setGraphQLState(t, "OPEN", "PENDING", "APPROVED", "MERGEABLE", "", task.GatedSHA)
	pending.Checks = marshalJSON(checkSnapshot{State: "NO_CHECKS"})
	pending.ObservedAt = time.Now().Add(-11 * time.Second).UnixMilli()
	if _, err := fixture.db.RecordPRObservation(context.Background(), pending, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
	code, output, _ := fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR")
	requireFailureCode(t, code == 1, output, "merge_checks_not_green")
	cfg, err := config.LoadReadOnly(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.pollProjectPullRequests(context.Background(), fixture.db, fixture.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	observation, err := fixture.db.LatestPRObservation(context.Background(), task.ID)
	if err != nil || !decodeChecks(observation.Checks).NoCI {
		t.Fatalf("zero checks were not classified as no CI: observation=%#v err=%v", observation, err)
	}
	notices, err := fixture.db.Notices(context.Background(), fixture.project.ID, true)
	noCINotice := false
	for _, notice := range notices {
		noCINotice = noCINotice || strings.Contains(notice.Summary, "no CI configured; needs the User's approval")
	}
	if err != nil || !noCINotice {
		t.Fatalf("no-CI Notice was not shown: notices=%#v err=%v", notices, err)
	}
	if code, output, _ := fixture.run("merge", "t1", "--execute", "--user-approved", "User approved this PR"); code != 1 || !strings.Contains(output, "merge_needs_approval") {
		t.Fatalf("inline quote bypassed no-CI Decision: exit=%d output=%s", code, output)
	}
	decisions, err := fixture.db.Decisions(context.Background(), fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "merge" {
		t.Fatalf("no-CI merge Decision missing: decisions=%#v err=%v", decisions, err)
	}
	if code, output, errOutput := fixture.run("decide", fmt.Sprint(decisions[0].ID), "approve", "--quote", "Merge this Task despite no CI"); code != 0 {
		t.Fatalf("approve no-CI merge Decision exit=%d output=%s error=%s", code, output, errOutput)
	}
	if code, output, errOutput := fixture.run("merge", "t1", "--execute"); code != 0 {
		t.Fatalf("recorded no-CI approval did not merge: exit=%d output=%s error=%s", code, output, errOutput)
	}
}

func TestPRMergeReturnsTaskToDoneWhenRemoteHeadMoved(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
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
	if code != 1 || !strings.Contains(output, "merge_head_mismatch") || err != nil || legacyState(task) != stateDone || task.GatedSHA != "" {
		t.Fatalf("moved PR head did not return Task to done: exit=%d output=%s task=%#v err=%v", code, output, task, err)
	}
	log, err := os.ReadFile(fixture.ghLog)
	if err != nil || strings.Contains(string(log), "pr merge") {
		t.Fatalf("moved PR head was merged: log=%q err=%v", log, err)
	}
}

func TestTeardownRemovesExactMergedNoMistakesBranch(t *testing.T) {
	fixture := newLegacyNoMistakesFixture(t, stateWorking)
	ctx := context.Background()

	if _, err := gitOutput(ctx, fixture.repo, "merge", "--squash", fixture.task.Branch); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.repo, "commit", "-m", "squash merge no-mistakes PR")
	if err := declareForTest(ctx, fixture.db, fixture.task.ID, "merged"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO deliveries(project_id,task_id,pr_url,head_sha,state,observed_at) VALUES(?,?,?,?,?,?)`, fixture.project.ID, fixture.task.ID, "", fixture.headSHA, "MERGED", 1); err != nil {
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
	fixture := newLegacyNoMistakesFixture(t, stateWorking)
	ctx := context.Background()

	if err := os.WriteFile(filepath.Join(fixture.worktree, "follow-up.txt"), []byte("follow-up after merged head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.worktree, "add", "follow-up.txt")
	gitTest(t, fixture.worktree, "commit", "-m", "follow-up after merged no-mistakes PR")
	advancedSHA := strings.TrimSpace(gitTest(t, fixture.worktree, "rev-parse", "HEAD"))
	gitTest(t, fixture.repo, "cherry-pick", fixture.headSHA)
	if err := declareForTest(ctx, fixture.db, fixture.task.ID, "merged"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO deliveries(project_id,task_id,pr_url,head_sha,state,observed_at) VALUES(?,?,?,?,?,?)`, fixture.project.ID, fixture.task.ID, "", fixture.headSHA, "MERGED", 1); err != nil {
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
	fixture := newPRMergeFixture(t, "pr", stateDone)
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

func TestWorkerPublishesPRToFrozenNonDefaultTarget(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateWorking)
	gitTest(t, f.repo, "branch", "staging", "main")
	gitTest(t, f.repo, "push", "origin", "staging")
	setTaskMemberTarget(t, f, "staging")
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

	if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "config.toml"), []byte("delivery = \"pr\"\ntarget_branch = \"main\"\n[defaults]\nauto_teardown = \"finished\"\n"), 0o600); err != nil {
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
	if err != nil || task.TargetBranch != "staging" || legacyState(task) != stateMerging {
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
	if err != nil || task.State != store.StateClosed || task.TargetBranch != "staging" {
		notices, _ := f.db.Notices(context.Background(), f.project.ID, false)
		t.Fatalf("non-default target Task teardown = %+v, notices=%+v, panes=%+v calls=%+v, err=%v", task, notices, adapter.currentSnapshot().Panes, fake.Calls, err)
	}
	if _, err := os.Stat(f.worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree not removed: %v", err)
	}
}

func TestWorkerPublishesSignalsAndLeadGatesWatchesAndMerges(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateWorking)
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("delivery = \"pr\"\nmerge_method = \"squash\"\n[defaults]\nauto_teardown = \"never\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	url := "https://github.com/acme/shop/pull/17"
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 || !strings.Contains(output, url) {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	if got := strings.TrimSpace(gitTest(t, f.remote, "rev-parse", "refs/heads/posse/t1")); got != f.headSHA {
		t.Fatalf("published %s instead of %s", got, f.headSHA)
	}
	if code, output, stderr := f.run("signal", "done", "Worker completion summary", "--pr", url); code != 0 {
		t.Fatalf("done: %d %s %s", code, output, stderr)
	}
	if code, output, stderr := f.run("merge", "t1"); code != 0 {
		t.Fatalf("merge: %d %s %s", code, output, stderr)
	}
	task, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || legacyState(task) != stateMerging || task.PRURL != url || task.GatedSHA != f.headSHA {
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
	code, output, _ := f.run("merge", "t1", "--execute")
	requireFailureCode(t, code == 1, output, "merge_needs_approval")
	if code, output, stderr := f.run("merge", "t1", "--execute", "--user-approved", "User approved the PR"); code != 0 {
		t.Fatalf("merge: %d %s %s", code, output, stderr)
	}
	log, _ = os.ReadFile(f.ghLog)
	if !strings.Contains(string(log), "--match-head-commit "+f.headSHA) {
		t.Fatalf("merge was not pinned: %s", log)
	}
}

func TestWorkerPublishLeavesUnmarkedPRBodyAlone(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateWorking)
	gitTest(t, f.worktree, "push", "origin", "refs/heads/posse/t1:refs/heads/posse/t1")
	body := "Human-written PR body"
	openPR := fmt.Sprintf(`[{"url":"https://github.com/acme/shop/pull/17","headRefName":"posse/t1","headRefOid":%q,"title":"old title","body":%q}]`, f.headSHA, body)
	if err := os.WriteFile(f.ghOpenPRs, []byte(openPR), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 || !strings.Contains(output, "no valid Posse markers") {
		t.Fatalf("publish did not explain the preserved body: %d %s %s", code, output, stderr)
	}
	log, err := os.ReadFile(f.ghLog)
	if err != nil || !strings.Contains(string(log), "pr edit") || strings.Contains(string(log), "--body") {
		t.Fatalf("unmarked body was changed or title was not updated: %s (%v)", log, err)
	}
}

func TestWorkerPublishAdoptsExistingPR(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateWorking)
	t.Setenv("POSSE_TEST_GH_EDIT_TITLE", filepath.Join(f.root, "gh-edited-title.md"))
	gitTest(t, f.worktree, "push", "origin", "refs/heads/posse/t1:refs/heads/posse/t1")
	body := "Human note before\n" + publishBodyStart + "\nold Posse text\n" + publishBodyEnd + "\nHuman note after"
	if err := os.WriteFile(f.ghOpenPRs, []byte(fmt.Sprintf(`[{"url":"https://github.com/acme/shop/pull/17","headRefName":"posse/t1","headRefOid":%q,"title":"old title","body":%q}]`, f.headSHA, body)), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("adopt: %d %s %s", code, output, stderr)
	}
	log, _ := os.ReadFile(f.ghLog)
	if strings.Contains(string(log), "pr create") {
		t.Fatalf("duplicate PR created: %s", log)
	}
	updatedBody, err := os.ReadFile(os.Getenv("POSSE_TEST_GH_EDIT_BODY"))
	if err != nil || !strings.HasPrefix(string(updatedBody), "Human note before\n"+publishBodyStart) || !strings.HasSuffix(string(updatedBody), publishBodyEnd+"\nHuman note after") || !strings.Contains(string(updatedBody), "Worker completion summary") || strings.Contains(string(updatedBody), "old Posse text") {
		t.Fatalf("existing PR body was not safely refreshed: %q, err=%v", updatedBody, err)
	}
	updatedTitle, err := os.ReadFile(os.Getenv("POSSE_TEST_GH_EDIT_TITLE"))
	if err != nil || strings.TrimSpace(string(updatedTitle)) == "old title" || strings.TrimSpace(string(updatedTitle)) == "" {
		t.Fatalf("existing PR title was not refreshed: %q, err=%v", updatedTitle, err)
	}
}

func TestWorkerDoneAcceptsMergedPRAfterSourceBranchDeletion(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte(`delivery = "pr"
merge_method = "squash"
[defaults]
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
	if err != nil || legacyState(task) != stateDone || task.PRURL != "https://github.com/acme/shop/pull/17" {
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
	if err != nil || task.State != store.StateClosed || task.MergedRef != mergeCommit {
		t.Fatalf("merged PR did not merge and teardown: %#v, %v", task, err)
	}
	if _, err := os.Stat(fixture.worktree); !os.IsNotExist(err) {
		t.Fatalf("worktree not removed: %v", err)
	}
	observation, err := fixture.db.LatestPRObservation(context.Background(), task.ID)
	if err != nil || observation.State != "MERGED" || observation.MergeCommit != mergeCommit {
		t.Fatalf("merge observation did not record the merge commit: %#v, %v", observation, err)
	}
}

func TestClosedWorkerPRMustBeReplacedBeforeRemerge(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateWorking)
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
	code, out, _ := f.run("merge", "t1", "--execute", "--user-approved", "merge it")
	requireFailureCode(t, code == 1, out, "pr_state_changed")
	task, _ := f.db.Task(context.Background(), f.project.ID, "t1")
	if task.PRURL != url || legacyState(task) != stateMerging {
		t.Fatalf("discarded closed PR URL: %+v", task)
	}
}

func TestLeadDoesNotGateMovedWorkerPR(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateWorking)
	if code, output, _ := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s", code, output)
	}
	if code, output, _ := f.run("signal", "done", "Worker completion summary", "--pr", "https://github.com/acme/shop/pull/17"); code != 0 {
		t.Fatalf("done: %d %s", code, output)
	}
	f.setGHHead(t, strings.Repeat("f", 40))
	code, output, _ := f.run("merge", "t1", "--execute", "--user-approved", "merge it")
	requireFailureCode(t, code == 1, output, "merge_head_mismatch")
	task, _ := f.db.Task(context.Background(), f.project.ID, "t1")
	if legacyState(task) != stateDone || task.GatedSHA != "" {
		t.Fatalf("moved PR reached merging: %+v", task)
	}
}

func TestUpRefusesNoMistakesConfigWithItsReplacement(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
	configPath := filepath.Join(fixture.home, "config.toml")
	if err := os.WriteFile(configPath, []byte("delivery = \"no-mistakes\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.service.herdrContext = func() bool { return true }
	code, output, _ := fixture.run("up", "--claude")
	if code != 1 || !strings.Contains(output, "config_invalid") || !strings.Contains(output, configPath+": delivery: no-mistakes was removed; use pr") || !strings.Contains(output, "posse config set delivery pr") {
		t.Fatalf("up did not name the no-mistakes replacement: exit=%d output=%s", code, output)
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

func TestDeleteMergedRemoteBranchRequiresCurrentMergedPRHead(t *testing.T) {
	for _, scenario := range []string{"merged", "legacy-gh", "advanced", "open", "closed"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newPRMergeFixture(t, "pr", stateDone)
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
	mustExec(t, fixture.db, `UPDATE task_members SET landing_mode='no-mistakes' WHERE task_id=?`, fixture.task.ID)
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
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("delivery = \""+mode+"\"\nmerge_method = \"squash\"\n[defaults]\nauto_teardown = \"never\"\n"), 0o600); err != nil {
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
	taskID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "change", Title: "E2E PR title", State: store.StateActive, MergeMode: mode, Branch: "posse/t1", BaseRef: "main", WorktreePath: worktree, HerdrWorkspaceID: "w2", PaneID: "w2:p1", PaneLabel: "posse:shop:t1", AutonomyMerge: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), db, taskID, "working"); err != nil {
		t.Fatal(err)
	}
	if state == stateDone {
		data := map[string]any{"heads": map[string]string{"": strings.TrimSpace(gitTest(t, worktree, "rev-parse", "HEAD"))}}
		if mode != "local" {
			// The Worker published its PR before declaring done.
			gitTest(t, worktree, "push", "origin", "posse/t1")
			data["pr_url"] = "https://github.com/acme/shop/pull/17"
			if err := db.UpdateTaskMerge(context.Background(), taskID, data["pr_url"].(string), ""); err != nil {
				t.Fatal(err)
			}
		}
		seedDeclaration(t, db, taskID, "done", "Worker completion summary", data)
		if err := declareForTest(context.Background(), db, taskID, "done"); err != nil {
			t.Fatal(err)
		}
	}
	fakeHerdr := herdr.NewFake()
	fakeHerdr.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{
		{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "idle"},
		{PaneID: "w2:p1", WorkspaceID: "w2", Label: "posse:shop:t1", CWD: worktree, Agent: "claude", AgentStatus: "idle"},
	}}
	service := testService(home, fakeHerdr)
	t.Cleanup(func() { service.waitForWatchMaintenance(10 * time.Second) })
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
	if checks == "FAILURE" || checks == "SUCCESS" {
		conclusion, detailsURL := checks, defaultValue(os.Getenv("POSSE_TEST_GH_FAILURE_URL"), "https://checks.example/unit")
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
	response := map[string]any{"data": map[string]any{
		"repo1": map[string]any{"pr1": map[string]any{
			"url": "https://github.com/acme/shop/pull/17", "state": state, "headRefOid": head, "baseRefName": defaultValue(os.Getenv("POSSE_TEST_GH_BASE_BRANCH"), "main"), "baseRef": map[string]any{"refUpdateRule": map[string]any{"requiredStatusCheckContexts": []string{}}}, "mergeable": mergeable, "reviewDecision": review,
			"mergeCommit": map[string]any{"oid": mergeCommit}, "statusCheckRollup": map[string]any{"state": checks, "contexts": map[string]any{"nodes": contexts}},
		}},
	}}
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
