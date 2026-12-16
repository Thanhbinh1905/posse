package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestPRMergePreservesGatedHeadWhenForgeRefusesBaseChange(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	ctx := context.Background()
	prURL := "https://github.com/acme/shop/pull/17"
	if err := fixture.db.UpdateTaskMerge(ctx, fixture.task.ID, prURL, ""); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.SetTaskGatedSHA(ctx, fixture.task.ID, fixture.headSHA); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transition(ctx, fixture.task.ID, store.StateDone, store.StateMerging, "cli", "PR ready"); err != nil {
		t.Fatal(err)
	}
	fixture.setGHHead(t, fixture.headSHA)
	fixture.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", fixture.headSHA)
	observation := store.PRObservation{ProjectID: fixture.project.ID, TaskID: fixture.task.ID, PRURL: prURL, HeadSHA: fixture.headSHA, State: "OPEN", Checks: marshalJSON(checkSnapshot{State: "SUCCESS"}), Review: "APPROVED", Mergeable: "MERGEABLE"}
	if _, err := fixture.db.RecordPRObservation(ctx, observation, store.PRObservationEffect{}, fixture.task); err != nil {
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
	if err != nil || task.State != store.StateMerging || task.GatedSHA != fixture.headSHA {
		t.Fatalf("Task after unrelated merge refusal = %+v, %v; want gated merging state", task, err)
	}
}

func TestPRMergeExecuteRaceWithTaskReopenIsRetryable(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	fixture.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", fixture.headSHA)
	if code, output, stderr := fixture.run("merge", "t1"); code != 0 {
		t.Fatalf("prepare Merge: exit=%d output=%s error=%s", code, output, stderr)
	}
	stale, err := fixture.db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Transition(context.Background(), stale.ID, store.StateMerging, store.StateWorking, "lead", "Lead submitted an instruction"); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.ClearTaskGatedSHA(context.Background(), stale.ID); err != nil {
		t.Fatal(err)
	}
	stale.GatedSHA = ""
	err = fixture.service.mergePullRequest(&axi.Context{Context: context.Background()}, fixture.db, fixture.project, config.Config{}, stale, "merge it", store.Action{})
	var failure *axi.Error
	if !errors.As(err, &failure) || failure.Code != "task_state_changed" || !failure.Retryable || !strings.Contains(failure.Message, "t1") {
		t.Fatalf("reopened Task Merge error = %#v (%v)", failure, err)
	}
}

func TestStructureTaskStateRaceNamesPublicTaskID(t *testing.T) {
	task := store.Task{ID: 379, Seq: 346}
	raced := fmt.Errorf("%w: Task 379 is not in %q", store.ErrStateRace, store.StateDone)
	var failure *axi.Error
	if err := structureTaskStateRace(raced, task); !errors.As(err, &failure) || failure.Code != "task_state_changed" || !failure.Retryable || !strings.Contains(failure.Message, "t346") || strings.Contains(failure.Message, "379") {
		t.Fatalf("state race = %#v (%v)", failure, err)
	}
	refused := axi.Failure("merge_refused", "kept", false)
	if err := structureTaskStateRace(refused, task); err != refused {
		t.Fatalf("structured failure was replaced: %v", err)
	}
	other := errors.New("disk full")
	if err := structureTaskStateRace(other, task); err != other {
		t.Fatalf("unrelated error was replaced: %v", err)
	}
	if err := structureTaskStateRace(nil, task); err != nil {
		t.Fatalf("nil error became %v", err)
	}
}

func TestPRWatchChecksFailedWaitsForRunAndNamesEveryFailedShard(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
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
