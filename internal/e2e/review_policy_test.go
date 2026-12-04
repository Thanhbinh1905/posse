//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func signalReviewPolicyTask(t *testing.T, f *prLifecycleFixture, task store.Task, args ...string) string {
	t.Helper()
	code, output := signalReviewPolicyTaskAllowFailure(t, f, task, args...)
	if code != 0 {
		t.Fatalf("posse signal done: exit %d\n%s", code, output)
	}
	return output
}

func signalReviewPolicyTaskAllowFailure(t *testing.T, f *prLifecycleFixture, task store.Task, args ...string) (int, string) {
	t.Helper()
	env := setEnv(f.env, "HERDR_PANE_ID", task.PaneID)
	env = setEnv(env, "POSSE_WORKER_HOME", f.home)
	env = taskAuthorGenerationEnv(env)
	// Do not complete a turn before the fake has consumed its launch prompt.
	// A late prompt must not turn the completed pane back into a working pane.
	ready := filepath.Join(f.root, "review-working-"+task.PaneID)
	if !waitForCondition(10*time.Second, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}) {
		t.Fatalf("Review-policy fake did not consume the launch prompt for %s", task.PaneID)
	}
	command := exec.Command(f.binary, append([]string{"signal", "done", "Checked"}, args...)...)
	command.Dir, command.Env = task.WorktreePath, env
	output, err := command.CombinedOutput()
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	// The identity fixture reports working after its launch prompt and then waits
	// for input. Complete that fake turn too, so reconciliation does not correctly
	// interpret its permanently-working pane as resumed work.
	if _, err := herdr.NewWithEnv("herdr", f.env).Run(context.Background(), "pane", "report-agent", task.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
		t.Fatal(err)
	}
	return code, string(output)
}

func TestFrozen015LocalReviewPlanKeepsItsEvidenceRequirement(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	setFixtureDelivery(t, f.binary, f.repo, f.env, "local", "shop")
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.auto_start", "false")
	if code, out := startReviewIdentityTask(t, f, "Legacy local review", "author", ""); code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	change := f.mustTask(t, "t1")
	plan, err := change.AdmittedPlan()
	if err != nil || plan == nil {
		t.Fatalf("read admitted plan: %#v %v", plan, err)
	}
	plan.Version, plan.Review = 3, "local"
	for i := range plan.Preferences {
		if plan.Preferences[i].Name == "review" {
			plan.Preferences[i].Value = "local"
		}
	}
	legacyJSON, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, legacyJSON, change.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE task_plan_revisions SET plan_json=? WHERE task_id=? AND revision=1`, legacyJSON, change.ID); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, change.WorktreePath, "commit", "--allow-empty", "-m", "candidate")
	signalReviewPolicyTask(t, f, change)
	if code, out := runReviewIdentityCLI(t, f, "merge", "t1"); code != 1 || !strings.Contains(out, "review_required") {
		t.Fatalf("frozen local plan skipped its review: %d %s", code, out)
	}
	if code, out := startReviewIdentityTask(t, f, "Review legacy local plan", "reviewer", "t1"); code != 0 {
		t.Fatalf("review: %d %s", code, out)
	}
	review := f.mustTask(t, "t2")
	report := filepath.Join(f.home, "scratch", "shop", "t2", "report.md")
	if err := os.WriteFile(report, []byte("Candidate passes.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	signalReviewPolicyTask(t, f, review, "--report", report, "--verdict", "pass")
	if code, out := runReviewIdentityCLI(t, f, "merge", "t1"); code != 0 {
		t.Fatalf("frozen local plan rejected its qualifying pass: %d %s", code, out)
	}
}

func TestGreenhouseDeliveryIsFrozenInAdmittedPlan(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	setFixtureDelivery(t, f.binary, f.repo, f.env, "greenhouse", "shop")
	if code, output := startReviewIdentityTask(t, f, "Greenhouse delivery", "author", ""); code != 0 {
		t.Fatalf("start: %d %s", code, output)
	}
	change := f.mustTask(t, "t1")
	plan, err := change.AdmittedPlan()
	if err != nil || plan == nil || plan.Delivery != "pr" || plan.Review != "full-pipeline" || plan.ReviewProvider != "greenhouse" {
		t.Fatalf("Greenhouse review policy was not frozen: %#v %v", plan, err)
	}
}

func assertTaskBranchAbsentOnBareOrigin(t *testing.T, f *prLifecycleFixture, branch string) {
	t.Helper()
	command := exec.Command("git", "--git-dir", f.remote, "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	command.Env = f.env
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatalf("Task branch was published before local validation: %s", output)
	}
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
		t.Fatalf("could not audit bare origin branch refs: %v %s", err, output)
	}
}

func TestSelectedReviewPolicyNoneKeepsMergeAuthorityWithoutCommandGates(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	// No explicit review setting: the built-in policy is none.
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.enabled", "true")
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.max_rounds", "1")
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "review_loop.auto_start", "true")
	if code, out := startReviewIdentityTask(t, f, "No independent review", "author", ""); code != 0 {
		t.Fatalf("start: %d %s", code, out)
	}
	change := f.mustTask(t, "t1")
	gitTest(t, f.env, change.WorktreePath, "commit", "--allow-empty", "-m", "candidate")
	signalReviewPolicyTask(t, f, change)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE tasks SET pr_url=? WHERE id=?`, "https://github.com/acme/shop/pull/17", change.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if code, out := runReviewIdentityCLI(t, f, "show", "t1", "--json"); code != 0 || !strings.Contains(out, `"review":"none"`) {
		t.Fatalf("show did not reflect the admitted review:none policy: %d %s", code, out)
	}
	before := gitTest(t, f.env, f.repo, "rev-parse", "main")
	code, out := runReviewIdentityCLI(t, f, "merge", "t1", "--execute")
	if code != 1 || !strings.Contains(out, "merge_approval_required") {
		t.Fatalf("authority bypassed: %d %s", code, out)
	}
	code, out = runReviewIdentityCLI(t, f, "merge", "t1")
	if code != 0 {
		t.Fatalf("local merge readiness: %d %s", code, out)
	}
	if got := gitTest(t, f.env, f.repo, "rev-parse", "main"); got != before {
		t.Fatal("refusal changed target")
	}
	if code, out = runReviewIdentityCLIWithResourceConflictRetry(t, f, "merge", "t1", "--execute", "--user-approved", "Merge this checked Task"); code != 0 {
		t.Fatalf("none refused: %d %s", code, out)
	}
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rounds, err := db.ReviewRoundsFor(context.Background(), change.ID)
	if err != nil || len(rounds) != 0 {
		t.Fatalf("review policy none unexpectedly admitted auto-start Review Rounds: %#v, %v", rounds, err)
	}
}

func runReviewIdentityCLIWithResourceConflictRetry(t *testing.T, f *prLifecycleFixture, args ...string) (int, string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, output := runReviewIdentityCLI(t, f, args...)
		if code == 0 || !strings.Contains(output, `"resource_conflict"`) || !time.Now().Before(deadline) {
			return code, output
		}
		// Project sync owns the same root-path lease; retry its safe transient conflict.
		time.Sleep(100 * time.Millisecond)
	}
}

func TestDeliveryConfigSet(t *testing.T) {
	f := reviewIdentityFixture(t)
	for _, key := range []string{"defaults.delivery", "repositories.api.delivery"} {
		code, out := runReviewIdentityCLI(t, f, "config", "set", key, "greenhouse", "--project", "shop")
		if code != 0 || !strings.Contains(out, "value: greenhouse") {
			t.Fatalf("delivery config set: %d %s", code, out)
		}
	}
}

func TestGreenhouseProjectDeliveryCannotBeDowngradedByBrief(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	setFixtureDelivery(t, f.binary, f.repo, f.env, "greenhouse", "shop")
	brief := filepath.Join(f.root, "lower-delivery.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Lower delivery\ndone_when: checked\ndelivery: pr\n---\nKeep Greenhouse delivery.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := runReleaseCLI(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "lower-delivery", "--profile", "author"); code != 1 || !strings.Contains(output, "cannot loosen the Project delivery") {
		t.Fatalf("Brief downgrade was not refused: %d %s", code, output)
	}
}

func TestGreenhouseWorkspaceDeliveryCannotBeDowngradedByBrief(t *testing.T) {
	f := reviewIdentityFixture(t)
	root := filepath.Join(f.root, "policy-stack")
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, root, "clone", filepath.Join(f.root, "origin.git"), filepath.Join(root, "api"))
	project, err := f.db.CreateWorkspaceProject(context.Background(), "policy-stack", root, []store.ProjectRepo{{Name: "api", Path: "api", DefaultBranch: "main"}})
	if err != nil {
		t.Fatal(err)
	}
	workspace, err := createWorkspace(herdr.NewWithEnv("herdr", f.env), root)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.SetProjectLead(context.Background(), project.ID, workspace.Workspace.WorkspaceID, workspace.RootPane.PaneID, "posse:policy-stack:lead"); err != nil {
		t.Fatal(err)
	}
	leadEnv := setEnv(f.env, "HERDR_PANE_ID", workspace.RootPane.PaneID)
	setFixtureDelivery(t, f.binary, root, f.env, "greenhouse", "policy-stack")
	brief := filepath.Join(f.root, "member-policy.md")
	writeBrief := func(fields string) {
		t.Helper()
		title := "Member policy"
		if fields != "" {
			title = "Lighter member"
		}
		if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: "+title+"\ndone_when: checked\nrepos: [api]\n"+fields+"---\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeBrief("")
	runPosse(t, f.binary, root, leadEnv, "start", "--brief", brief, "--name", "member-policy", "--profile", "author")
	tasks, err := f.db.Tasks(context.Background(), project.ID, true)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("workspace Task: %#v %v", tasks, err)
	}
	plan, err := tasks[0].AdmittedPlan()
	if err != nil || plan == nil || len(plan.Execution.Members) != 1 || plan.ReviewProvider != "greenhouse" || plan.Execution.Members[0].Review != "full-pipeline" {
		t.Fatalf("Project Greenhouse validation was downgraded: %#v %v", plan, err)
	}
	writeBrief("delivery: pr\n")
	cmd := exec.Command(f.binary, "start", "--brief", brief, "--name", "lighter-member", "--profile", "author")
	cmd.Dir, cmd.Env = root, leadEnv
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "would lower member api from greenhouse") {
		t.Fatalf("Brief downgrade was not refused: %v %s", err, out)
	}
	tasks, err = f.db.Tasks(context.Background(), project.ID, true)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("refused Brief created a workspace Task: %#v %v", tasks, err)
	}
}

func TestReviewPolicyLegacyConfigMigration(t *testing.T) {
	f := reviewIdentityFixture(t)
	for _, tc := range []struct{ legacy, delivery string }{
		{"always", "greenhouse"},
		{"on_risk", "greenhouse"},
		{"never", "pr"},
	} {
		code, out := runReviewIdentityCLI(t, f, "config", "set", "defaults.review", tc.legacy, "--user-approved", "Select review")
		if code != 0 || !strings.Contains(out, "value: "+tc.delivery) {
			t.Errorf("migration %s to %s: %d %s", tc.legacy, tc.delivery, code, out)
		}
	}
}
