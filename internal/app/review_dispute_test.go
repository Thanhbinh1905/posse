package app

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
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
	if code := f.run("review", "t1", "--full"); code != 0 || !strings.Contains(f.out.String(), "F-1") || !strings.Contains(f.out.String(), "F-2") || !strings.Contains(f.out.String(), "P-1") || !strings.Contains(f.out.String(), backendHead) {
		t.Fatalf("workspace review status omitted current member finding IDs or heads: code=%d output=%s", code, f.out.String())
	}
	evidence := filepath.Join(t.TempDir(), "evidence.md")
	if err := os.WriteFile(evidence, []byte("Test: backend validation rejects this finding.\nHead: "+backendHead+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.run("review", "dispute", "t1", "F-2", "--evidence", evidence); code == 0 || !strings.Contains(f.out.String(), "Head: ") || strings.Contains(f.out.String(), "Head: "+backendHead) || !strings.Contains(f.out.String(), "Test: <test command and result>") {
		t.Fatalf("backend evidence rejection omitted required member head or accepted format: code=%d output=%s", code, f.out.String())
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

func TestWorkspaceGreenhouseDispositionPatternRejectsStaleMember(t *testing.T) {
	f := newWorkspaceMergeFixture(t, `review_provider = "greenhouse"
[defaults]
review = "full-pipeline"
merge_mode = "local"
auto_teardown = "never"
`, []string{"backend", "worker"}, []string{"backend", "worker"})
	ctx := context.Background()
	repos, err := f.db.TaskRepos(ctx, f.task.ID)
	if err != nil || len(repos) != 2 {
		t.Fatalf("workspace Task repos = %+v, %v", repos, err)
	}
	members := make([]taskplan.Member, 0, len(repos))
	for _, repo := range repos {
		members = append(members, taskplan.Member{Name: repo.Repo, Path: repo.Repo, Base: "main", Target: "main", Delivery: "local", Review: "full-pipeline", ReviewProvider: store.GreenhouseReviewProvider})
	}
	plan, err := taskplan.Resolve(taskplan.Request{
		Brief:           taskplan.Select("brief", "workspace.md", []byte("---\ntype: change\ntitle: Greenhouse workspace\ndone_when: reviewed\nrepos: [backend, worker]\n---\n")),
		Execution:       taskplan.Execution{Mode: "sandbox", Scope: "workspace", Members: members},
		Launch:          taskplan.Launch{ProfileName: "test", Profile: config.Profile{Kind: "pi"}},
		Delivery:        "local",
		Autonomy:        config.Autonomy{Review: "ask", Merge: "ask"},
		Paths:           taskplan.Paths{Scratch: filepath.Join(f.home, "scratch", "stack", "t1"), Output: filepath.Join(f.home, "projects", "stack", "tasks", "t1")},
		ValidationLoops: &taskplan.ValidationLoops{Review: config.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1"}, ReviewProvider: store.GreenhouseReviewProvider},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan.Review, plan.ReviewProvider = "full-pipeline", store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT OR REPLACE INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,?,?)`, f.task.ID, plan.Revision, encoded); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(ctx, f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	targets, err := changeCandidateTargets(ctx, f.db, f.project, f.task)
	if err != nil || len(targets) != 2 {
		t.Fatalf("candidate targets = %+v, %v; want both workspace members", targets, err)
	}
	worktrees := make(map[string]string, len(repos))
	for _, repo := range repos {
		worktrees[repo.Repo] = repo.WorktreePath
	}
	var staleMember string
	for _, target := range targets {
		verdict := store.Verdict{
			TaskID: f.task.ID, Repository: target.Repository, Provider: store.GreenhouseReviewProvider, Protocol: "2",
			Grant: "stack/t1/" + target.Repository + "/r1", Head: target.Commit, Target: target.Commit, ReviewBase: target.Commit,
			Outcome: "findings", Blocking: 1, Mode: "gate",
			Findings: []store.ProviderFinding{{Key: "G-" + target.Repository, Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Rule: "Shared rule", Excerpt: "finding", Head: target.Commit}},
		}
		if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return target.Commit, nil }); err != nil || !recorded {
			t.Fatalf("record %s findings Verdict: recorded=%v err=%v", target.Repository, recorded, err)
		}
		if target.Repository == "backend" {
			staleMember = target.Repository
		}
	}
	if err := os.WriteFile(filepath.Join(worktrees[staleMember], "moved.txt"), []byte("move member head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, worktrees[staleMember], "add", "moved.txt")
	gitTest(t, worktrees[staleMember], "commit", "-m", "move backend member head")
	if code := f.run("review", "dispose", "t1", "P-1", "fix"); code == 0 || !strings.Contains(f.out.String(), "not bound to the current Member head") {
		t.Fatalf("dispose workspace pattern spanning stale and current Members: code=%d output=%s", code, f.out.String())
	}
	var rounds int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM validation_fix_rounds WHERE ship_task_id=? AND kind='review'`, f.task.ID).Scan(&rounds); err != nil || rounds != 0 {
		t.Fatalf("stale workspace pattern created %d fix rounds: %v", rounds, err)
	}
}

func TestGreenhouseFindingIDCanQueueDispositionFix(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateDone)
	defer f.db.Close()
	installValidationPlanForReview(t, f, "full-pipeline")
	task, err := f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.task = task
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
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	verdict := store.Verdict{TaskID: f.task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Head: f.headSHA, Target: f.headSHA, ReviewBase: f.headSHA, Outcome: "findings", Blocking: 1, Mode: "gate", Findings: []store.ProviderFinding{{Key: "G-1", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "unsafe write", Head: f.headSHA}}}
	if recorded, err := f.db.RecordGreenhouseVerdict(context.Background(), verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
		t.Fatalf("record Greenhouse finding = %v, %v", recorded, err)
	}
	if code, output, _ := f.run("review", "t1", "--full"); code != 0 || !strings.Contains(output, "F-1") || !strings.Contains(output, "P-1") || !strings.Contains(output, f.headSHA) || !strings.Contains(output, "correctness") || strings.Contains(output, "in_scope") || strings.Contains(output, "symbol") {
		t.Fatalf("review status omitted the actionable Greenhouse finding identity or head: code=%d output=%s", code, output)
	}
	if code, output, _ := f.run("review", "dispose", "t1", "F-1", "fix"); code != 0 || !strings.Contains(output, "queued") {
		t.Fatalf("dispose current Greenhouse finding as fix: code=%d output=%s", code, output)
	}
	var instruction string
	if err := f.db.QueryRowContext(context.Background(), `SELECT body FROM messages WHERE task_id=? ORDER BY id DESC LIMIT 1`, f.task.ID).Scan(&instruction); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(instruction, "commit the changes and signal done again") {
		t.Fatalf("Greenhouse fix instruction lacks commit guidance: %s", instruction)
	}
}

func TestGreenhouseFindingDispositionRejectsStaleHead(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateDone)
	defer f.db.Close()
	installValidationPlanForReview(t, f, "full-pipeline")
	task, err := f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	plan.ReviewProvider = store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, task.ID); err != nil {
		t.Fatal(err)
	}
	f.task, err = f.db.TaskByID(context.Background(), f.project.ID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	verdict := store.Verdict{TaskID: f.task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Head: f.headSHA, Target: f.headSHA, ReviewBase: f.headSHA, Outcome: "findings", Blocking: 1, Mode: "gate", Findings: []store.ProviderFinding{{Key: "G-1", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "unsafe write", Head: f.headSHA}}}
	if recorded, err := f.db.RecordGreenhouseVerdict(context.Background(), verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
		t.Fatalf("record Greenhouse finding = %v, %v", recorded, err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "moved.txt"), []byte("move head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.worktree, "add", "moved.txt")
	gitTest(t, f.worktree, "commit", "-m", "move Task head")
	if code, output, _ := f.run("review", "dispose", "t1", "F-1", "fix"); code == 0 || !strings.Contains(output, "not bound to the current Member head") {
		t.Fatalf("dispose stale Greenhouse finding: code=%d output=%s", code, output)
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

func TestReviewDisputeEvidenceRejectionIsActionable(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateDone)
	defer f.db.Close()
	ctx := context.Background()
	verdict := store.Verdict{TaskID: f.task.ID, Repository: f.project.Name, Provider: store.GreenhouseReviewProvider, Protocol: "2", Grant: "shop/t1/shop/r1", Head: f.headSHA, Target: f.headSHA, ReviewBase: f.headSHA, Outcome: "findings", Blocking: 1, Mode: "gate", Findings: []store.ProviderFinding{{Key: "G-1", Severity: "P1", Origin: "correctness", Path: "main.go", Line: 1, Excerpt: "false claim", Head: f.headSHA}}}
	if recorded, err := f.db.RecordGreenhouseVerdict(ctx, verdict, func(context.Context) (string, error) { return f.headSHA, nil }); err != nil || !recorded {
		t.Fatalf("record P1 Verdict = %v, %v", recorded, err)
	}
	for _, evidence := range []string{
		"Test: go test ./internal/app -run TestFalseFinding -> passed. The finding is out of scope; remove it.\nHead: " + f.headSHA + "\n",
		"This does not explain why the finding is false.\nHead: " + f.headSHA + "\n",
	} {
		path := filepath.Join(t.TempDir(), "evidence.md")
		if err := os.WriteFile(path, []byte(evidence), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, output, _ := f.run("review", "dispute", "t1", "F-1", "--evidence", path); code == 0 || !strings.Contains(output, "Test: <test command and result>") || !strings.Contains(output, "Code: <path:line excerpt>") || !strings.Contains(output, f.headSHA) {
			t.Fatalf("invalid dispute evidence = %d %s; want accepted format and required head", code, output)
		}
	}

	path := filepath.Join(t.TempDir(), "evidence.md")
	valid := "Test: go test ./internal/app -run TestFalseFinding -> passed; confirms the reported behavior cannot occur and the finding is not out of scope.\nHead: " + f.headSHA + "\n"
	if err := os.WriteFile(path, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output, _ := f.run("review", "dispute", "t1", "F-1", "--evidence", path); code != 0 {
		t.Fatalf("valid evidence that refutes a scope claim = %d %s", code, output)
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
				if code, output, _ := f.run("review", "dispute", "t1", "F-1", "--evidence", evidence); code == 0 || !strings.Contains(output, "not bound to the current Task head") {
					t.Fatalf("dispute at stale finding head = %d %s; want refusal", code, output)
				}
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
			var instruction string
			if err := f.db.QueryRowContext(ctx, `SELECT body FROM messages WHERE task_id=? AND body LIKE '%Publish this exact head%'`, f.task.ID).Scan(&instruction); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(instruction, "Fixes #1169") || strings.Contains(instruction, "Fixes #1135") || !strings.Contains(instruction, "[Posse-generated instruction]") || !strings.Contains(instruction, "only from this Task's ticket") {
				t.Fatalf("generated publication instruction = %q", instruction)
			}
			var obsolete int
			if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE id=? AND obsolete_at>0 AND obsolete_reason LIKE '%' || ? || '%'`, cap.ID, strconv.FormatInt(decisionID, 10)).Scan(&obsolete); err != nil || obsolete != 1 {
				t.Fatalf("pending cap supersession count = %d, %v", obsolete, err)
			}
		})
	}
}
