package app

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWorkspaceDisputeDoesNotPublishWhileAnotherMemberIsBlocked(t *testing.T) {
	f := newWorkspaceMergeFixture(t, `review_provider = "greenhouse"
[defaults]
review = "full-pipeline"
merge_mode = "local"
auto_teardown = "never"
`, []string{"backend", "worker"}, []string{"backend", "worker"})
	ctx := context.Background()
	targets, err := changeCandidateTargets(ctx, f.db, f.project, f.task)
	if err != nil || len(targets) != 2 {
		t.Fatalf("candidate targets = %+v, %v; want both workspace members", targets, err)
	}
	var backendHead string
	for _, target := range targets {
		if target.Repository == "backend" {
			backendHead = target.Commit
		}
		verdict := store.Verdict{
			TaskID: f.task.ID, Repository: target.Repository, Provider: store.GreenhouseReviewProvider, Protocol: "2",
			Grant: "stack/t1/" + target.Repository + "/r1", Head: target.Commit, Target: target.Commit, ReviewBase: target.Commit,
			Outcome: "findings", Blocking: 1, Mode: "gate",
			Findings: []store.ProviderFinding{{Key: "G-" + target.Repository, Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "false claim", Head: target.Commit}},
		}
		if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return target.Commit, nil }); err != nil || !recorded {
			t.Fatalf("record %s findings Verdict: recorded=%v err=%v", target.Repository, recorded, err)
		}
	}
	cap, err := f.db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: f.project.ID, TaskID: f.task.ID, Kind: "review_cap", Origin: "review_cap:t1:" + backendHead, Question: "Review cap reached?", Options: []string{"accept-head", "rethink"}})
	if err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(t.TempDir(), "evidence.md")
	if err := os.WriteFile(evidence, []byte("Test: backend validation rejects this finding.\nHead: "+backendHead+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.run("review", "dispute", "t1", "F-1", "--evidence", evidence); code != 0 {
		t.Fatalf("create workspace dispute Decision: %d %s", code, f.out.String())
	}
	var disputeID int64
	if err := f.db.QueryRowContext(ctx, `SELECT id FROM decisions WHERE task_id=? AND kind='review_dispute'`, f.task.ID).Scan(&disputeID); err != nil {
		t.Fatal(err)
	}
	if code := f.run("decide", strconv.FormatInt(disputeID, 10), "withdraw", "--user-approved", "I reviewed the exact-head evidence and withdraw this finding."); code != 0 {
		t.Fatalf("answer workspace dispute Decision: %d %s", code, f.out.String())
	}
	if code := f.run("apply", strconv.FormatInt(disputeID, 10)); code != 0 {
		t.Fatalf("apply workspace dispute Decision: %d %s", code, f.out.String())
	}
	cap, err = f.db.Decision(ctx, f.project.ID, cap.ID)
	if err != nil || cap.ObsoleteAt != 0 {
		t.Fatalf("pending cap Decision = %+v, %v; want it preserved while worker remains blocked", cap, err)
	}
	var queued int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE task_id=? AND body LIKE '%Publish this exact head%'`, f.task.ID).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("queued publication count = %d, %v; want none while another member is blocked", queued, err)
	}
}

func TestReviewDisputeAcceptsPrintedGreenhouseFindingID(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateDone)
	ctx := context.Background()
	verdict := store.Verdict{TaskID: f.task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Head: f.headSHA, Target: f.headSHA, ReviewBase: f.headSHA, Outcome: "findings", Blocking: 1, Mode: "gate", Findings: []store.ProviderFinding{{Key: "G-42", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "false claim", Head: f.headSHA}, {Key: "G-1", Severity: "P1", Origin: "correctness", Path: "other.go", Line: 2, Excerpt: "another false claim", Head: f.headSHA}}}
	if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
		t.Fatalf("record P1 Verdict: recorded=%v err=%v", recorded, err)
	}
	evidence := filepath.Join(t.TempDir(), "evidence.md")
	if err := os.WriteFile(evidence, []byte("Test: validation rejects this finding.\nHead: "+f.headSHA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, _ := f.run("review", "dispute", "t1", "G-1", "--evidence", evidence); code != 0 {
		t.Fatalf("dispute printed Greenhouse database ID: %d %s", code, output)
	}
	var origin string
	if err := f.db.QueryRowContext(ctx, `SELECT origin FROM decisions WHERE task_id=? AND kind='review_dispute'`, f.task.ID).Scan(&origin); err != nil || !strings.Contains(origin, ":1:") {
		t.Fatalf("dispute Decision origin = %q, %v; want resolved database finding ID 1", origin, err)
	}
	if code, output, _ := f.run("review", "dispute", "t1", "key:G-42", "--evidence", evidence); code != 0 {
		t.Fatalf("dispute provider-key Greenhouse ID: %d %s", code, output)
	}
	if code, output, _ := f.run("review", "dispute", "t1", "key:G-1", "--evidence", evidence); code != 0 {
		t.Fatalf("dispute provider key colliding with printed ID: %d %s", code, output)
	}
	var count int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE task_id=? AND kind='review_dispute' AND origin LIKE 'review_dispute:%:2:%'`, f.task.ID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("provider-key collision Decision count = %d, %v; want only database finding ID 2", count, err)
	}
}

func TestReviewDisputeRejectsAmbiguousProviderKeyAcrossWorkspaceMembers(t *testing.T) {
	f := newWorkspaceMergeFixture(t, `review_provider = "greenhouse"
[defaults]
review = "full-pipeline"
merge_mode = "local"
auto_teardown = "never"
`, []string{"backend", "worker"}, []string{"backend", "worker"})
	ctx := context.Background()
	targets, err := changeCandidateTargets(ctx, f.db, f.project, f.task)
	if err != nil {
		t.Fatal(err)
	}
	var firstHead string
	for index, target := range targets {
		if index == 0 {
			firstHead = target.Commit
		}
		verdict := store.Verdict{TaskID: f.task.ID, Repository: target.Repository, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "stack/t1/" + target.Repository + "/r1", Head: target.Commit, Target: target.Commit, ReviewBase: target.Commit, Outcome: "findings", Blocking: 1, Mode: "gate", Findings: []store.ProviderFinding{{Key: "G-42", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "false claim", Head: target.Commit}}}
		if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return target.Commit, nil }); err != nil || !recorded {
			t.Fatalf("record %s finding: recorded=%v err=%v", target.Repository, recorded, err)
		}
	}
	evidence := filepath.Join(t.TempDir(), "evidence.md")
	if err := os.WriteFile(evidence, []byte("Test: validation rejects this finding.\nHead: "+firstHead+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.run("review", "dispute", "t1", "key:G-42", "--evidence", evidence); code == 0 || !strings.Contains(f.out.String(), "ambiguous") {
		t.Fatalf("ambiguous provider key = %d %s; want refusal", code, f.out.String())
	}
}

func TestReviewDisputeRefusesResolvedFindingStates(t *testing.T) {
	for _, state := range []string{"fix_claimed", "fixed"} {
		t.Run(state, func(t *testing.T) {
			f := newPRMergeFixture(t, "local", store.StateDone)
			defer f.db.Close()
			ctx := context.Background()
			verdict := store.Verdict{TaskID: f.task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Head: f.headSHA, Target: f.headSHA, ReviewBase: f.headSHA, Outcome: "findings", Blocking: 1, Mode: "gate", Findings: []store.ProviderFinding{{Key: "G-1", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "false claim", Head: f.headSHA}}}
			if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
				t.Fatalf("record P1 Verdict = %v, %v", recorded, err)
			}
			if _, err := f.db.ExecContext(ctx, `UPDATE provider_findings SET state=? WHERE task_id=?`, state, f.task.ID); err != nil {
				t.Fatal(err)
			}
			evidence := filepath.Join(t.TempDir(), "evidence.md")
			if err := os.WriteFile(evidence, []byte("Test: validation rejects this finding.\nHead: "+f.headSHA+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if code, output, _ := f.run("review", "dispute", "t1", "F-1", "--evidence", evidence); code == 0 || !strings.Contains(output, "only open or disputed") {
				t.Fatalf("dispute %s finding = %d %s; want refusal", state, code, output)
			}
			var count int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE task_id=? AND kind='review_dispute'`, f.task.ID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("created dispute Decisions = %d, %v; want none", count, err)
			}
		})
	}
}

func TestReviewDisputeDecisionWithdrawsOnlyAtBoundHead(t *testing.T) {
	for _, moveHead := range []bool{false, true} {
		t.Run(map[bool]string{false: "withdraw and queue publish", true: "refuse changed head"}[moveHead], func(t *testing.T) {
			f := newPRMergeFixture(t, "local", store.StateDone)
			defer f.db.Close()
			ctx := context.Background()
			verdict := store.Verdict{TaskID: f.task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Head: f.headSHA, Target: f.headSHA, ReviewBase: f.headSHA, Outcome: "findings", Blocking: 1, Mode: "gate", Findings: []store.ProviderFinding{{Key: "G-1", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "false claim", Head: f.headSHA}}}
			if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
				t.Fatalf("record blocking Verdict: %v, %v", recorded, err)
			}
			cap, err := f.db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: f.project.ID, TaskID: f.task.ID, Kind: "review_cap", Origin: reviewCapOrigin(f.task, f.headSHA), Question: "Review cap reached?", Options: []string{"accept-head", "rethink"}})
			if err != nil {
				t.Fatal(err)
			}
			evidence := filepath.Join(t.TempDir(), "evidence.md")
			if err := os.WriteFile(evidence, []byte("Test: validation at main.go:1 proves the reported behavior cannot occur.\nHead: "+f.headSHA+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if code, output, _ := f.run("review", "dispute", "t1", "F-1", "--evidence", evidence); code != 0 {
				t.Fatalf("create dispute Decision: %d %s", code, output)
			}
			var decisionID int64
			if err := f.db.QueryRowContext(ctx, `SELECT id FROM decisions WHERE task_id=? AND kind='review_dispute'`, f.task.ID).Scan(&decisionID); err != nil {
				t.Fatal(err)
			}
			decision, err := f.db.Decision(ctx, f.project.ID, decisionID)
			if err != nil || !strings.Contains(string(decision.Evidence), "Test: validation at main.go:1") || decision.EvidenceDigest == "" {
				t.Fatalf("stored evidence = %+v, %v", decision, err)
			}
			if code, output, _ := f.run("decide", strconv.FormatInt(decisionID, 10), "withdraw", "--user-approved", "I reviewed the evidence and withdraw this finding."); code != 0 {
				t.Fatalf("answer dispute Decision: %d %s", code, output)
			}
			if moveHead {
				if err := os.WriteFile(filepath.Join(f.worktree, "moved.txt"), []byte("head moved\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitTest(t, f.worktree, "add", "moved.txt")
				gitTest(t, f.worktree, "commit", "-m", "move Task head")
				if code, output, _ := f.run("apply", strconv.FormatInt(decisionID, 10)); code == 0 || !strings.Contains(output, "head changed") {
					t.Fatalf("apply at changed head = %d %s", code, output)
				}
				return
			}
			if code, output, _ := f.run("apply", strconv.FormatInt(decisionID, 10)); code != 0 {
				t.Fatalf("apply withdraw: %d %s", code, output)
			}
			passed, err := f.db.GreenhouseGatePass(ctx, f.task.ID, f.project.Name, f.headSHA)
			if err != nil || !passed {
				t.Fatalf("withdrawn finding did not permit exact-head publication: pass=%v err=%v", passed, err)
			}
			var queued int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE task_id=? AND body LIKE '%Publish this exact head%' AND body LIKE '%Fixes #1169%' AND body LIKE '%Fixes #1135%'`, f.task.ID).Scan(&queued); err != nil || queued != 1 {
				t.Fatalf("publish instruction count = %d, %v", queued, err)
			}
			var obsolete int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE id=? AND obsolete_at>0 AND obsolete_reason LIKE '%' || ? || '%'`, cap.ID, strconv.FormatInt(decisionID, 10)).Scan(&obsolete); err != nil || obsolete != 1 {
				t.Fatalf("pending cap supersession count = %d, %v", obsolete, err)
			}
		})
	}
}
