//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

func recordBlockingReviewFinding(t *testing.T, f *prLifecycleFixture, changeSeq string) {
	t.Helper()
	if code, output := runReviewIdentityCLI(t, f, "review", "start", changeSeq, "--profile", "reviewer"); code != 0 {
		t.Fatalf("start Review Round: %d %s", code, output)
	}
	review := f.mustTask(t, "t2")
	waitForReviewIdentityAgent(t, f, review.PaneID)
	report := filepath.Join(f.home, "scratch", "shop", "t2", "report.md")
	findings := filepath.Join(f.home, "scratch", "shop", "t2", "findings.json")
	if err := os.WriteFile(report, []byte("The candidate contains one blocking pattern.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	content := `{"schema":"posse.review-findings.v1","patterns":[{"key":"unsafe-operation","title":"Unsafe operation","rule":"Operations must be validated","root_cause":"The value is used without validation","fix_guidance":"Fix every occurrence of the unsafe operation","severity":"P1","origin":"introduced","instances":[{"repository":"shop","path":"review-issue.txt","line":1,"symbol":"operation","excerpt":"unsafe operation","description":"Unvalidated operation"}]}],"resolutions":[]}`
	if err := os.WriteFile(findings, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	signalReviewPolicyTask(t, f, review, "--report", report, "--findings", findings, "--verdict", "changes_requested")
}
