package app

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestPRMergePreservesGatedHeadWhenForgeRefusesBaseChange(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
	ctx := context.Background()
	prURL := "https://github.com/acme/shop/pull/17"
	if err := fixture.db.UpdateTaskMerge(ctx, fixture.task.ID, prURL, ""); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.SetTaskGatedSHA(ctx, fixture.task.ID, fixture.headSHA); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, fixture.db, fixture.task.ID, "merging"); err != nil {
		t.Fatal(err)
	}
	fixture.setGHHead(t, fixture.headSHA)
	fixture.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", fixture.headSHA)
	observation := store.PRObservation{ProjectID: fixture.project.ID, TaskID: fixture.task.ID, PRURL: prURL, HeadSHA: fixture.headSHA, State: "OPEN", Checks: marshalJSON(checkSnapshot{State: "SUCCESS"}), Review: "APPROVED", Mergeable: "MERGEABLE"}
	current, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.RecordPRObservation(ctx, observation, store.PRObservationEffect{}, current); err != nil {
		t.Fatal(err)
	}
	targetTip := fixture.advanceTarget(t, false, false)
	t.Setenv("POSSE_TEST_GH_MERGE_ADVANCE_SHA", targetTip)
	t.Setenv("POSSE_TEST_GH_MERGE_ERROR", "Pull request is not mergeable: the base branch was modified. Review and resolve the conflicts, then try again.")
	code, output, stderr := fixture.run("merge", "t1", "--execute", "--user-approved", "merge it")
	if code == 0 || !strings.Contains(output, "pr_merge_failed") {
		t.Fatalf("expected forge refusal for modified base branch: exit=%d output=%s error=%s", code, output, stderr)
	}
	task, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil || legacyState(task) != stateMerging || task.GatedSHA != fixture.headSHA {
		t.Fatalf("Task after unrelated merge refusal = %+v, %v; want gated merging state", task, err)
	}
}

func TestPRWatchChecksFailedWaitsForRunAndNamesEveryFailedShard(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
	ctx := context.Background()
	if err := fixture.db.UpdateTaskMerge(ctx, fixture.task.ID, "https://github.com/acme/shop/pull/17", ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	shard := func(n int, status, conclusion string) map[string]any {
		return map[string]any{"__typename": "CheckRun", "name": fmt.Sprintf("e2e shard %d", n), "status": status, "conclusion": conclusion, "detailsUrl": fmt.Sprintf("https://checks.example/shard-%d", n)}
	}
	writeRollup := func(nodes ...map[string]any) {
		t.Helper()
		response := map[string]any{"data": map[string]any{"repo1": map[string]any{"pr1": map[string]any{
			"url": "https://github.com/acme/shop/pull/17", "state": "OPEN", "headRefOid": fixture.headSHA, "baseRefName": "main", "mergeable": "MERGEABLE", "reviewDecision": "REVIEW_REQUIRED",
			"mergeCommit": map[string]any{"oid": ""}, "statusCheckRollup": map[string]any{"state": "FAILURE", "contexts": map[string]any{"nodes": nodes}},
		}}}}
		if err := os.WriteFile(fixture.ghState, []byte(marshalJSON(response)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	poll := func() {
		t.Helper()
		if err := fixture.service.pollProjectPullRequests(ctx, fixture.db, fixture.project, cfg, true); err != nil {
			t.Fatal(err)
		}
	}
	counts := func() (notices, messages int) {
		t.Helper()
		if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='pr_checks_failed'`, fixture.task.ID).Scan(&notices); err != nil {
			t.Fatal(err)
		}
		if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE task_id=?`, fixture.task.ID).Scan(&messages); err != nil {
			t.Fatal(err)
		}
		return notices, messages
	}

	// GitHub already rolls up to FAILURE while the other shards still run.
	writeRollup(shard(1, "COMPLETED", "FAILURE"), shard(2, "IN_PROGRESS", ""), shard(3, "QUEUED", ""), shard(4, "IN_PROGRESS", ""))
	poll()
	if notices, messages := counts(); notices != 0 || messages != 0 {
		t.Fatalf("failed checks reported before the run settled: notices=%d messages=%d", notices, messages)
	}

	writeRollup(shard(1, "COMPLETED", "FAILURE"), shard(2, "COMPLETED", "FAILURE"), shard(3, "COMPLETED", "FAILURE"), shard(4, "COMPLETED", "FAILURE"))
	poll()
	poll()
	if notices, messages := counts(); notices != 1 || messages != 1 {
		t.Fatalf("settled run: notices=%d messages=%d, want one of each", notices, messages)
	}
	var body string
	if err := fixture.db.QueryRowContext(ctx, `SELECT body FROM messages WHERE task_id=?`, fixture.task.ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 4; n++ {
		if !strings.Contains(body, fmt.Sprintf("`e2e shard %d`", n)) {
			t.Errorf("fix message omitted e2e shard %d: %s", n, body)
		}
	}
}
