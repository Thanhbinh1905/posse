package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestValidationSummaryCountsCurrentGreenhouseFindings(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	defer f.db.Close()
	ctx := context.Background()
	installFullPipelinePlan(t, f)
	verdict := store.Verdict{TaskID: f.task.ID, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Repository: f.project.Name, Head: f.headSHA, Target: f.headSHA, ReviewBase: f.headSHA, Mode: "gate", Outcome: "findings", Blocking: 1, Findings: []store.ProviderFinding{{Key: "unchecked-write", Path: "internal/input.go", Line: 12, Severity: "P1", Origin: "correctness", Rule: "Check the write result", Guidance: "Handle the write error"}}}
	if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
		t.Fatalf("record Greenhouse Verdict = %v, %v", recorded, err)
	}
	if code, output, stderr := f.run("review", "t1", "--full"); code != 0 || !strings.Contains(output, "F-1") || !strings.Contains(output, "P-1") || !strings.Contains(output, "open") {
		t.Fatalf("review --full omitted the Greenhouse finding: code=%d output=%s stderr=%s", code, output, stderr)
	}
	summary, err := validationSummaryFor(ctx, f.db, f.task, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Findings["open"] != 1 {
		t.Fatalf("Greenhouse findings summary = %+v, want one open finding", summary.Findings)
	}
}

func TestValidationSummaryListsAcceptedFindingsForItsExactHead(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	defer f.db.Close()
	ctx := context.Background()
	oldHead, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, disposition := range []struct{ head, quote string }{{oldHead, "accepted old"}, {head, "accepted current"}} {
		if _, err := f.db.ExecContext(ctx, `INSERT INTO review_dispositions(ship_task_id,head_sha,user_quote,at) VALUES(?,?,?,?)`, f.task.ID, disposition.head, disposition.quote, 1); err != nil {
			t.Fatal(err)
		}
	}
	for index, finding := range []struct{ head, title, repository string }{
		{oldHead, "Old accepted finding", f.project.Name},
		{head, "Current accepted finding", f.project.Name},
		{head, "Other repository finding", "other-repository"},
	} {
		result, err := f.db.ExecContext(ctx, `INSERT INTO review_patterns(ship_task_id,seq,key,title,rule,root_cause,fix_guidance,created_round) VALUES(?,?,? ,?,'rule','cause','guidance',1)`, f.task.ID, index+1, fmt.Sprintf("P-%d", index+1), finding.title)
		if err != nil {
			t.Fatal(err)
		}
		patternID, err := result.LastInsertId()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, `INSERT INTO review_findings(ship_task_id,seq,pattern_id,fingerprint,round,repository,path,symbol,excerpt,line_at_report,head_sha,severity,origin,in_scope,state) VALUES(?,?,?,?,1,?,'internal/input.go','parseInput','excerpt',1,?,'P1','introduced',1,'accepted')`, f.task.ID, index+1, patternID, strings.Repeat(fmt.Sprintf("%x", index+1), 64), finding.repository, finding.head); err != nil {
			t.Fatal(err)
		}
	}
	summary, err := validationSummaryFor(ctx, f.db, f.task, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(summary.Accepted, "\n"), "Current accepted finding") || strings.Contains(strings.Join(summary.Accepted, "\n"), "Old accepted finding") || strings.Contains(strings.Join(summary.Accepted, "\n"), "Other repository finding") {
		t.Fatalf("accepted findings do not match summary head %s: %+v", summary.Head, summary.Accepted)
	}
}

func TestValidationSummaryUsesAcceptedHeadAfterSeveralReviewRounds(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	defer f.db.Close()
	ctx := context.Background()
	oldHead, latestHead := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for i, head := range []string{oldHead, latestHead} {
		reviewID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{Seq: 10 + i, Type: "review", Title: fmt.Sprintf("review %d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.db.ExecContext(ctx, `INSERT INTO review_rounds(ship_task_id,round,review_task_id,repository,scope_kind,scope_base_sha,head_sha,target_commit_sha,baseline_tree,delta_sha256,conflicted_paths_json,status,verdict,created_at) VALUES(?,?,?,?,'full',?,?,?,?,?,'[]','verdict','changes_requested',?)`, f.task.ID, i+1, reviewID, f.project.Name, head, head, head, head, strings.Repeat("c", 64), i+1); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO review_dispositions(ship_task_id,head_sha,user_quote,at) VALUES(?,?,?,?)`, f.task.ID, latestHead, "Accept this exact head", 10); err != nil {
		t.Fatal(err)
	}
	pattern, err := f.db.ExecContext(ctx, `INSERT INTO review_patterns(ship_task_id,seq,key,title,rule,root_cause,fix_guidance,created_round) VALUES(?,1,'P-1','Latest accepted finding','rule','cause','guidance',2)`, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	patternID, err := pattern.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO review_findings(ship_task_id,seq,pattern_id,fingerprint,round,repository,path,symbol,excerpt,line_at_report,head_sha,severity,origin,in_scope,state) VALUES(?,1,?, ?,2,?,'internal/input.go','parseInput','excerpt',1,?,'P1','introduced',1,'accepted')`, f.task.ID, patternID, strings.Repeat("d", 64), f.project.Name, latestHead); err != nil {
		t.Fatal(err)
	}
	summary, err := validationSummaryFor(ctx, f.db, f.task, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	_, body, err := prDetails(ctx, f.db, f.project, f.task, f.service.homePath, f.project.Name, "Summary", "go test ./internal/app -> passed", "Proof", "Risk: low\nRollback: revert")
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{shortSHA(latestHead), "Latest accepted finding", "Accept this exact head"} {
		if summary.Head != latestHead || !strings.Contains(body, expected) {
			t.Fatalf("PR validation block omitted %q for accepted head: %s", expected, body)
		}
	}
}

func TestValidationSummaryReportsFrozenReviewAndGreenhouseVerdict(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	defer f.db.Close()
	installFullPipelinePlan(t, f)
	verdict := store.Verdict{
		TaskID: f.task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider,
		Protocol: "2", Grant: "shop/t1/shop/r1", Head: f.headSHA, Target: f.headSHA,
		ReviewBase: f.headSHA, Outcome: "clean", Mode: "gate",
	}
	if recorded, err := f.db.RecordGreenhouseVerdict(context.Background(), verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
		t.Fatalf("record Greenhouse Verdict: recorded=%v err=%v", recorded, err)
	}
	summary, err := validationSummaryFor(context.Background(), f.db, f.task, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Review != "full-pipeline" || summary.LatestVerdict != "clean" || summary.LatestGreenhouseVerdict == nil {
		t.Fatalf("summary review or Verdict = %+v", summary)
	}
	view := summary.view()
	var greenhouse any
	for _, field := range view {
		switch field.Key {
		case "latest_verdict":
			if field.Value != "clean" {
				t.Fatalf("latest_verdict = %#v", field.Value)
			}
		case "greenhouse_verdict":
			greenhouse = field.Value
		}
	}
	got, ok := greenhouse.(map[string]any)
	if !ok || got["grant"] != verdict.Grant || got["head"] != verdict.Head || got["outcome"] != verdict.Outcome {
		t.Fatalf("greenhouse_verdict = %#v", greenhouse)
	}
	code, output, stderr := f.run("show", "t1", "--format", "json")
	if code != 0 {
		t.Fatalf("show: %d %s %s", code, output, stderr)
	}
	var show struct {
		Validation map[string]any `json:"validation"`
	}
	if err := json.Unmarshal([]byte(output), &show); err != nil {
		t.Fatal(err)
	}
	showGreenhouse, ok := show.Validation["greenhouse_verdict"].(map[string]any)
	if show.Validation["review"] != "full-pipeline" || show.Validation["latest_verdict"] != "clean" || !ok || showGreenhouse["grant"] != verdict.Grant || showGreenhouse["head"] != verdict.Head || showGreenhouse["outcome"] != verdict.Outcome {
		t.Fatalf("show validation = %#v", show.Validation)
	}
}

func TestReplaceValidationBlockTouchesOnlyOwnedBlock(t *testing.T) {
	forged := managedPublishBody("Human note\n"+validationBlockStart+"\nkeep\n"+validationBlockEnd, "forged-token")
	oldBlock := validationSummary{Head: "aaaaaaaaaaaa", Review: "full-pipeline", MaxRounds: 3, RoundsUsed: 1, Remaining: 2, Findings: map[string]int{"open": 2}, CI: "pending"}.markdown()
	newBlock := validationSummary{Head: "bbbbbbbbbbbb", Review: "full-pipeline", MaxRounds: 3, RoundsUsed: 2, Remaining: 1, LatestVerdict: "pass", Findings: map[string]int{"fixed": 2}, Carries: 1, CI: "success"}.markdown()
	original := "Maintainer intro\n\n" + forged + "\n\n" + managedPublishBody("## Summary\n\nWorker text\n\n"+oldBlock, testPublishToken) + "\n\nMaintainer footer\n"

	updated, ok := replaceValidationBlock(original, testPublishToken, newBlock)
	if !ok {
		t.Fatalf("owned block was not replaced: %s", updated)
	}
	want := strings.Replace(original, oldBlock, newBlock, 1)
	if updated != want {
		t.Fatalf("refresh changed text outside the Validation block:\n got: %q\nwant: %q", updated, want)
	}
	if again, ok := replaceValidationBlock(updated, testPublishToken, newBlock); !ok || again != updated {
		t.Fatalf("refresh is not idempotent: %q", again)
	}
}

func TestReplaceValidationBlockInsertsIntoSpanWithoutBlock(t *testing.T) {
	block := validationSummary{Head: "cccccccccccc", Review: "quick", Findings: map[string]int{}, CI: "unknown"}.markdown()
	original := "Intro\n\n" + managedPublishBody("## Summary\n\nWorker text", testPublishToken) + "\n\nFooter\n"
	updated, ok := replaceValidationBlock(original, testPublishToken, block)
	if !ok || !strings.HasPrefix(updated, "Intro\n\n") || !strings.HasSuffix(updated, "\n\nFooter\n") || !strings.Contains(updated, "Worker text\n\n"+block+"\n"+publishBodyMarker("end", testPublishToken)) {
		t.Fatalf("block was not inserted before the end marker: %q", updated)
	}
}

func TestReplaceValidationBlockRefusesUnownedBodies(t *testing.T) {
	block := validationSummary{Findings: map[string]int{}}.markdown()
	for name, body := range map[string]string{
		"no markers":      "Human text only",
		"foreign token":   managedPublishBody("x", "other-token"),
		"duplicate start": managedPublishBody("x", testPublishToken) + "\n" + publishBodyMarker("start", testPublishToken),
		"half block":      managedPublishBody(validationBlockStart+"\nx", testPublishToken),
	} {
		if updated, ok := replaceValidationBlock(body, testPublishToken, block); ok {
			t.Errorf("%s: body was rewritten: %q", name, updated)
		}
	}
}

func TestWatchRefreshesValidationBlockWithoutTouchingHumanText(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	defer f.db.Close()
	ctx := context.Background()
	f.setGHHead(t, f.headSHA)
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	if err := f.db.UpdateTaskMerge(ctx, f.task.ID, "https://github.com/acme/shop/pull/17", ""); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	marker, err := f.db.GetPRBodyMarker(ctx, task.ID, "")
	if err != nil || marker.PRURL == "" {
		t.Fatalf("publish did not bind a marker: %+v %v", marker, err)
	}
	_, body, err := prDetails(ctx, f.db, f.project, task, f.service.homePath, "", "Worker completion summary", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	human := "Maintainer intro\n\n" + managedPublishBody(body, marker.Token) + "\n\nMaintainer footer"
	t.Setenv("POSSE_TEST_GH_BODY", human)
	edited := os.Getenv("POSSE_TEST_GH_EDIT_BODY")
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}

	f.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", f.headSHA)
	if err := f.service.pollProjectPullRequests(ctx, f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(edited)
	if err != nil {
		t.Fatalf("new CI evidence did not refresh the PR body: %v", err)
	}
	want := strings.Replace(human, "- CI: pending", "- CI: success", 1)
	if want == human || string(got) != want {
		t.Fatalf("refreshed body changed more than the Validation block:\n got: %q\nwant: %q", got, want)
	}

	if err := os.Remove(edited); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GH_BODY", string(got))
	if err := f.service.pollProjectPullRequests(ctx, f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(edited); !os.IsNotExist(err) {
		t.Fatalf("unchanged evidence rewrote the PR body: %v", err)
	}
}

// gh 2.46 cannot edit a PR body: its pr edit reads the retired Projects
// (classic) field and exits 1 (#641). The watch failure and the steward's
// forge_unavailable name that stderr, not only the exit status.
func TestWatchBodyRefreshFailureCarriesForgeStderrIntoForgeUnavailable(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	defer f.db.Close()
	ctx := context.Background()
	f.setGHHead(t, f.headSHA)
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("publish: %d %s %s", code, output, stderr)
	}
	prURL := "https://github.com/acme/shop/pull/17"
	if err := f.db.UpdateTaskMerge(ctx, f.task.ID, prURL, ""); err != nil {
		t.Fatal(err)
	}
	marker, err := f.db.GetPRBodyMarker(ctx, f.task.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GH_BODY", managedPublishBody(validationBlockStart+"\n- CI: pending\n"+validationBlockEnd, marker.Token))
	stderr := "GraphQL: Projects (classic) is being deprecated in favor of the new Projects experience (repository.pullRequest.projectCards)"
	t.Setenv("POSSE_TEST_GH_EDIT_STDERR", stderr)
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}

	f.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", f.headSHA)
	if err := f.service.pollProjectPullRequests(ctx, f.db, f.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	failures, err := f.db.PRTaskWatchFailuresForTask(ctx, f.task.ID)
	if err != nil || len(failures) != 1 || !strings.Contains(failures[0].LastError, stderr) {
		t.Fatalf("watch failure = %+v, %v; want gh stderr %q", failures, err, stderr)
	}
	target, err := f.service.resolveStewardTarget(ctx, f.db, f.project, "t1", "")
	if err != nil {
		t.Fatal(err)
	}
	if unavailable := f.service.forgeUnavailable(ctx, f.db, target, store.PRObservation{}, ""); !strings.Contains(unavailable.Error(), stderr) {
		t.Fatalf("forge_unavailable = %v; want gh stderr %q", unavailable, stderr)
	}
}

func TestReviewAndShowExposeValidationRoundsAndCounts(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	defer f.db.Close()
	for _, args := range [][]string{{"review", "t1"}, {"show", "t1"}} {
		for _, format := range []string{"toon", "json"} {
			code, output, stderr := f.run(append(args, "--format", format)...)
			if code != 0 {
				t.Fatalf("%v %s: %d %s %s", args, format, code, output, stderr)
			}
			for _, field := range []string{"validation", "rounds_used", "remaining", "findings_total", "carries", "latest_verdict"} {
				if !strings.Contains(output, field) {
					t.Errorf("%v %s omitted %q: %s", args, format, field, output)
				}
			}
			if format == "json" {
				var decoded map[string]any
				if err := json.Unmarshal([]byte(output), &decoded); err != nil {
					t.Fatalf("%v json: %v: %s", args, err, output)
				}
				validation, ok := decoded["validation"].(map[string]any)
				if !ok || validation["rounds_used"] != float64(0) {
					t.Errorf("%v json validation = %#v", args, decoded["validation"])
				}
			}
		}
	}
}
