//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContractResearchReport(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "pr")
	before := gitTest(t, f.env, f.repo, "for-each-ref", "--format=%(refname)")
	brief := "---\ntype: research\ntitle: Contract t1\ndone_when: observable result exists\nreport_kind: spec\n---\nExercise the CLI contract.\n"
	command := exec.Command(f.binary, "start", "-", "--name", "contract-t1", "--profile", "author")
	command.Dir, command.Env, command.Stdin = f.repo, f.leadEnv, strings.NewReader(brief)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("posse start from stdin: %v\n%s", err, output)
	}
	task := f.show(t, "t1")
	if task.Pane == "" || task.Worktree == "" {
		t.Fatalf("missing Worker location: %+v", task)
	}
	f.workerEnv(t, task)
	taskDir := filepath.Join(f.home, "projects", "shop", "tasks", "t1")
	listing, err := exec.Command("ls", "-la", taskDir).CombinedOutput()
	if err != nil {
		t.Fatalf("ls running Task directory: %v\n%s", err, listing)
	}
	t.Logf("ls running Task directory:\n%s", listing)
	orphans := []string{
		filepath.Join(f.home, "projects", "shop", "tasks", "t999"),
		filepath.Join(f.home, "projects", "ghost", "tasks", "t100"),
	}
	old := time.Now().Add(-11 * time.Minute)
	for _, orphan := range orphans {
		if err := os.MkdirAll(orphan, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(orphan, old, old); err != nil {
			t.Fatal(err)
		}
	}
	freshOrphan := filepath.Join(f.home, "projects", "shop", "tasks", "t998")
	if err := os.MkdirAll(freshOrphan, 0o700); err != nil {
		t.Fatal(err)
	}
	poolFile := filepath.Join(f.home, "pool", "obs-backend", "readonly")
	if err := os.MkdirAll(filepath.Dir(poolFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(poolFile, []byte("owned by fixture\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	f.ok(t, f.repo, f.leadEnv, "status", "t1")
	for _, orphan := range orphans {
		if !waitForCondition(5*time.Second, func() bool {
			_, err := os.Stat(orphan)
			return os.IsNotExist(err)
		}) {
			t.Fatalf("old orphan Task directory remains: %s", orphan)
		}
	}
	if _, err := os.Stat(freshOrphan); err != nil {
		t.Fatalf("recent Task directory was not protected from the admission race: %v", err)
	}
	if _, err := os.Stat(poolFile); !os.IsNotExist(err) {
		t.Fatalf("read-only fake pool file remains: %v", err)
	}

	report := filepath.Join(task.Worktree, "findings.md")
	const findings = "# Research result\n\nThe CLI preserves the core loop.\n"
	contractWrite(t, report, findings, 0600)
	evidence := filepath.Join(task.Worktree, "evidence.txt")
	contractWrite(t, evidence, "saved evidence\n", 0600)
	f.done(t, task, "--report", report, "--file", evidence)
	f.state(t, "t1", "done")
	statusBeforeClose := f.ok(t, f.repo, f.leadEnv, "status")
	if !strings.Contains(statusBeforeClose, "t1") {
		t.Fatalf("status hid reported Research Task before close: %s", statusBeforeClose)
	}
	statusDetails := f.ok(t, f.repo, f.leadEnv, "status", "t1")
	if !strings.Contains(statusDetails, "posse close t1") {
		t.Fatalf("Task status omitted the close step: %s", statusDetails)
	}
	planBeforeClose := f.ok(t, f.repo, f.leadEnv, "down", "--plan")
	if !strings.Contains(planBeforeClose, "t1") {
		t.Fatalf("down --plan hid reported Research Task before close: %s", planBeforeClose)
	}
	workspaceID := task.Workspace
	if workspaceID == "" {
		t.Fatal("Research Task has no Worker workspace")
	}
	f.ok(t, f.repo, f.leadEnv, "close", "t1")
	task = f.state(t, "t1", "reported")
	workspaces := f.clientSnapshot(t).Workspaces
	for _, workspace := range workspaces {
		if workspace.WorkspaceID == workspaceID {
			t.Fatalf("closed Research Worker workspace remains open: %#v", workspace)
		}
	}
	t.Logf("Herdr workspaces after close: %#v", workspaces)
	statusAfterClose := f.ok(t, f.repo, f.leadEnv, "status")
	t.Logf("posse status after close:\n%s", statusAfterClose)
	if strings.Contains(statusAfterClose, "t1") {
		t.Fatalf("status lists closed Research Task: %s", statusAfterClose)
	}
	planAfterClose := f.ok(t, f.repo, f.leadEnv, "down", "--plan")
	t.Logf("posse down --plan after close:\n%s", planAfterClose)
	if strings.Contains(planAfterClose, "t1") || !strings.Contains(planAfterClose, "tasks: []") {
		t.Fatalf("down --plan does not match status after close: %s", planAfterClose)
	}
	if task.PR != "" || task.Branch != "" {
		t.Fatalf("Research acquired delivery identity: %+v", task)
	}
	listing, err = exec.Command("ls", "-la", taskDir).CombinedOutput()
	if err == nil {
		t.Fatalf("ls closed Task directory succeeded:\n%s", listing)
	}
	t.Logf("ls closed Task directory: %s", strings.TrimSpace(string(listing)))
	if _, err := os.Stat(filepath.Join(f.home, "pool")); !os.IsNotExist(err) {
		t.Fatalf("unused legacy pool remains: %v", err)
	}
	var status struct {
		Report      string   `json:"report"`
		Attachments []string `json:"attachments"`
	}
	statusOutput := f.ok(t, f.repo, f.leadEnv, "status", "t1", "--full")
	contractDecode(t, statusOutput, &status)
	t.Logf("posse status t1:\n%s", statusOutput)
	if !strings.Contains(statusOutput, "Exercise the CLI contract.") || !strings.Contains(status.Report, findings) || len(status.Attachments) != 1 || status.Attachments[0] != "evidence.txt" {
		t.Fatalf("Lead cannot read the Brief, Report and attachment from status: %+v", status)
	}
	if after := gitTest(t, f.env, f.repo, "for-each-ref", "--format=%(refname)"); after != before {
		t.Fatalf("Research changed refs:\nbefore %s\nafter %s", before, after)
	}
	if calls := readTestFile(t, f.ghOpenPRs); strings.TrimSpace(calls) != "[]" {
		t.Fatalf("Research created a PR: %s", calls)
	}
	review := f.start(t, "t2", "review", "review_of: t1\n")
	if reviewStatus := f.ok(t, f.repo, f.leadEnv, "status", "t2", "--full"); !strings.Contains(reviewStatus, "The CLI preserves the core loop.") {
		t.Fatalf("Review Worker did not receive the archived Report: %s", reviewStatus)
	}
	reviewReport := filepath.Join(review.Worktree, "review.md")
	contractWrite(t, reviewReport, "The archived Report is complete.\n", 0600)
	f.done(t, review, "--report", reviewReport, "--verdict", "pass")
	f.ok(t, f.repo, f.leadEnv, "close", "t2")
	reviewDir := filepath.Join(f.home, "projects", "shop", "tasks", "t2")
	if _, err := os.Stat(reviewDir); !os.IsNotExist(err) {
		t.Fatalf("closed Review Task directory remains: %v", err)
	}
	var reviewStatus struct {
		Report string `json:"report"`
	}
	contractDecode(t, f.ok(t, f.repo, f.leadEnv, "status", "t2", "--full"), &reviewStatus)
	if !strings.Contains(reviewStatus.Report, "The archived Report is complete.") {
		t.Fatalf("Lead cannot read the Review Report from status: %q", reviewStatus.Report)
	}
	if _, err := os.Stat(filepath.Join(f.home, "pool")); !os.IsNotExist(err) {
		t.Fatalf("unused legacy pool remains after Review close: %v", err)
	}

	missingSandbox := f.start(t, "t3", "research", "")
	missingSandboxReport := filepath.Join(missingSandbox.Worktree, "report.md")
	contractWrite(t, missingSandboxReport, "No attachments were saved.\n", 0600)
	f.done(t, missingSandbox, "--report", missingSandboxReport)
	if err := os.RemoveAll(filepath.Join(f.home, "projects", "shop", "tasks", "t3")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(missingSandbox.Worktree); err != nil {
		t.Fatal(err)
	}
	if output := f.ok(t, f.repo, f.leadEnv, "close", "t3"); !strings.Contains(output, "torn-down") {
		t.Fatalf("Research close with a missing Sandbox and no attachments: %s", output)
	}
	if task := f.state(t, "t3", "reported"); task.State != "closed" {
		t.Fatalf("Research with a missing Sandbox was not closed: %+v", task)
	}
}

func TestFailedReviewClosesWithoutDiscard(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	author := f.start(t, "t1", "change", "")
	f.commit(t, author, "change.txt")
	f.done(t, author)
	review := f.start(t, "t2", "review", "review_of: t1\n")
	f.ok(t, review.Worktree, f.workerEnv(t, review), "signal", "fail", "Review could not be completed")
	f.ok(t, f.repo, f.leadEnv, "close", "t2")
}

func TestContractReviewVerdictBlocksMerge(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	author := f.start(t, "t1", "change", "")
	base := f.head(t, f.repo, "main")
	head := f.commit(t, author, "reviewed.txt")
	f.done(t, author)
	f.state(t, "t1", "done")
	review := f.start(t, "t2", "review", "review_of: t1\n")
	report := filepath.Join(review.Worktree, "review.md")
	contractWrite(t, report, "Changes requested: validate the operation.\n", 0600)
	// A done without a verdict records nothing, so the same files are accepted on the repeat.
	evidence := filepath.Join(review.Worktree, "evidence.txt")
	contractWrite(t, evidence, "trace\n", 0600)
	f.refused(t, review.Worktree, f.workerEnv(t, review), "signal", "done", "Contract result", "--report", report, "--file", evidence)
	f.done(t, review, "--report", report, "--file", evidence, "--verdict", "changes_requested")
	f.state(t, "t2", "done")
	var view struct {
		Verdict struct {
			Verdict string `json:"verdict"`
		} `json:"review_verdict"`
	}
	contractDecode(t, f.ok(t, f.repo, f.leadEnv, "status", "t2", "--full"), &view)
	if view.Verdict.Verdict != "changes_requested" {
		t.Fatalf("verdict not recorded: %+v", view)
	}
	f.refused(t, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge only reviewed work")
	if got := f.head(t, f.repo, "main"); got != base {
		t.Fatalf("changes_requested landed %s", got)
	}
	f.ok(t, f.repo, f.leadEnv, "close", "t2")
	pass := f.start(t, "t3", "review", "review_of: t1\n")
	report = filepath.Join(pass.Worktree, "review.md")
	contractWrite(t, report, "The previous finding was a false positive. Pass.\n", 0600)
	f.done(t, pass, "--report", report, "--verdict", "pass")
	f.state(t, "t3", "done")
	contractDecode(t, f.ok(t, f.repo, f.leadEnv, "status", "t3", "--full"), &view)
	if view.Verdict.Verdict != "pass" {
		t.Fatalf("later pass not recorded: %+v", view)
	}
	f.ok(t, f.repo, f.leadEnv, "merge", "t1")
	f.ok(t, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge the passing review revision")
	f.state(t, "t1", "merged")
	if got := f.head(t, f.repo, "main"); got != head {
		t.Fatalf("pass landed %s, want %s", got, head)
	}
}
