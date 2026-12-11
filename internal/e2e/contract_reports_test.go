//go:build e2e

package e2e

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestContractResearchReport(t *testing.T) {
	f := newContractFixture(t, "pr")
	before := gitTest(t, f.env, f.repo, "for-each-ref", "--format=%(refname)")
	task := f.start(t, "t1", "research", "")
	report := filepath.Join(task.Worktree, "findings.md")
	const findings = "# Research result\n\nThe CLI preserves the core loop.\n"
	contractWrite(t, report, findings, 0600)
	f.done(t, task, "--report", report)
	f.state(t, "t1", "reported")
	f.ok(t, f.repo, f.leadEnv, "teardown", "t1")
	task = f.state(t, "t1", "torn-down")
	if task.PR != "" || task.Branch != "" {
		t.Fatalf("Research acquired delivery identity: %+v", task)
	}
	if got := readTestFile(t, filepath.Join(f.home, "projects", "shop", "tasks", "t1", "report.md")); !strings.Contains(got, findings) {
		t.Fatalf("Lead cannot read Research result: %q", got)
	}
	if after := gitTest(t, f.env, f.repo, "for-each-ref", "--format=%(refname)"); after != before {
		t.Fatalf("Research changed refs:\nbefore %s\nafter %s", before, after)
	}
	if calls := readTestFile(t, f.ghOpenPRs); strings.TrimSpace(calls) != "[]" {
		t.Fatalf("Research created a PR: %s", calls)
	}
}

func TestContractReviewVerdictBlocksMerge(t *testing.T) {
	f := newContractFixture(t, "local")
	f.ok(t, f.repo, f.env, "config", "set", "defaults.review", "quick")
	author := f.start(t, "t1", "change", "")
	base := f.head(t, f.repo, "main")
	head := f.commit(t, author, "reviewed.txt")
	f.done(t, author)
	f.state(t, "t1", "done")
	review := f.start(t, "t2", "review", "review_of: t1\n")
	report := filepath.Join(review.Worktree, "review.md")
	contractWrite(t, report, "Changes requested: validate the operation.\n", 0600)
	f.done(t, review, "--report", report, "--verdict", "changes_requested")
	f.state(t, "t2", "reported")
	var view struct {
		Verdict struct {
			Verdict string `json:"verdict"`
		} `json:"review_verdict"`
	}
	contractDecode(t, f.ok(t, f.repo, f.leadEnv, "show", "t2", "--full"), &view)
	if view.Verdict.Verdict != "changes_requested" {
		t.Fatalf("verdict not recorded: %+v", view)
	}
	f.refused(t, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge only reviewed work")
	if got := f.head(t, f.repo, "main"); got != base {
		t.Fatalf("changes_requested landed %s", got)
	}
	f.ok(t, f.repo, f.leadEnv, "teardown", "t2")
	pass := f.start(t, "t3", "review", "review_of: t1\n")
	report = filepath.Join(pass.Worktree, "review.md")
	contractWrite(t, report, "The previous finding was a false positive. Pass.\n", 0600)
	f.done(t, pass, "--report", report, "--verdict", "pass")
	f.state(t, "t3", "reported")
	contractDecode(t, f.ok(t, f.repo, f.leadEnv, "show", "t3", "--full"), &view)
	if view.Verdict.Verdict != "pass" {
		t.Fatalf("later pass not recorded: %+v", view)
	}
	f.ok(t, f.repo, f.leadEnv, "merge", "t1")
	f.ok(t, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge the passing review revision")
	f.state(t, "t1", "torn-down")
	if got := f.head(t, f.repo, "main"); got != head {
		t.Fatalf("pass landed %s, want %s", got, head)
	}
}
