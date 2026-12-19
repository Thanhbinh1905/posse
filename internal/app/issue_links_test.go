package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/dispatch"
)

func TestDispatchWarnsForMissingAndClosedLinkedIssues(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\ndelivery = \"pr\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\n\n[profiles.deep]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"deep\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	briefPath := filepath.Join(fixture.root, "linked-issues.md")
	brief := "---\ntype: change\ntitle: Fix linked issues\ndone_when: dispatch warns about issue state\nticket: 12\nrefs: [13]\n---\nWork on the linked issues.\n"
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output, stderr := fixture.run("dispatch", "--brief", briefPath)
	if code != 0 {
		t.Fatalf("dispatch: %d %s %s", code, output, stderr)
	}
	for _, warning := range []string{"issue #12 is already closed", "issue #13 does not exist"} {
		if !strings.Contains(output, warning) {
			t.Fatalf("dispatch omitted warning %q: %s", warning, output)
		}
	}
}

func TestDispatchRejectsMultipleClosingIssues(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\ndelivery = \"pr\"\nmerge_method = \"squash\"\nauto_teardown = \"never\"\n\n[profiles.deep]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"deep\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	briefPath := filepath.Join(fixture.root, "multiple-issues.md")
	brief := "---\ntype: change\ntitle: Reject multiple issues\ndone_when: dispatch enforces one ticket\nissues: [12, 16]\n---\nDo the work.\n"
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output, _ := fixture.run("dispatch", "--brief", briefPath)
	if code == 0 || !strings.Contains(output, "only one closing issue") {
		t.Fatalf("dispatch accepted multiple closing issues: code=%d output=%s", code, output)
	}
}

func TestShowAndFullListDisplayIssueLinks(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	brief := "---\ntype: change\ntitle: E2E Brief title\ndone_when: commit exists\nissues: [12, 16]\nrefs: [18]\n---\nE2E intent\n"
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"show", "t1"}, {"list", "--full"}} {
		code, output, stderr := fixture.run(args...)
		if code != 0 {
			t.Fatalf("%v: %d %s %s", args, code, output, stderr)
		}
		for _, issue := range []string{"#12", "#16", "#18"} {
			if !strings.Contains(output, issue) {
				t.Fatalf("%v omitted linked issue %s: %s", args, issue, output)
			}
		}
	}
}

func TestWorkspacePRIssueLinksUseMemberIssueNumbers(t *testing.T) {
	brief, err := dispatch.ParseBriefText("---\ntype: change\ntitle: Update workspace issues\ndone_when: member links are scoped\nticket: worker#12\nrepos: [worker, api]\nrefs: [worker#16]\n---\nUpdate the workspace.\n")
	if err != nil {
		t.Fatal(err)
	}
	workerBody := strings.Join(issueLinkLines(brief, "worker"), "\n")
	if workerBody != "Closes #12\nRefs #16" {
		t.Fatalf("worker PR links = %q", workerBody)
	}
	apiBody := strings.Join(issueLinkLines(brief, "api"), "\n")
	if apiBody != "" {
		t.Fatalf("ticket was rendered outside its owning member: %q", apiBody)
	}
}
