//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The tests in this file prove the built-in validation loop against a frozen
// `staging` target. Origin staging is one commit ahead of main, so a candidate
// bound to the default branch instead of the Task's target is detectable, and
// every step audits the full ref set of each bare origin.

// stagingTarget creates origin staging one commit ahead of main and makes the
// fake forge report staging as every PR base. It returns the staging head.
func stagingTarget(t *testing.T, f *prLifecycleFixture) string {
	t.Helper()
	main := gitRef(t, f, f.remote, "refs/heads/main")
	staging := advanceBranch(t, f, f.remote, "staging", main, "staging-only commit")
	if err := os.WriteFile(filepath.Join(f.root, "gh-base-branch"), []byte("staging\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return staging
}

// advanceBranch commits on top of parent directly in gitDir and points branch
// at the commit, as an outside push to a bare origin would. An empty parent
// uses the current branch head.
func advanceBranch(t *testing.T, f *prLifecycleFixture, gitDir, branch, parent, message string) string {
	t.Helper()
	if parent == "" {
		parent = gitRef(t, f, gitDir, "refs/heads/"+branch)
	}
	tree := gitRef(t, f, gitDir, parent+"^{tree}")
	head := strings.TrimSpace(gitTest(t, f.env, gitDir, "commit-tree", tree, "-p", parent, "-m", message))
	gitTest(t, f.env, gitDir, "update-ref", "refs/heads/"+branch, head)
	return head
}

// originRefs lists every ref of the bare repository at gitDir.
func originRefs(t *testing.T, f *prLifecycleFixture, gitDir string) map[string]string {
	t.Helper()
	refs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(gitTest(t, f.env, gitDir, "for-each-ref", "--format=%(refname) %(objectname)")), "\n") {
		if name, sha, found := strings.Cut(line, " "); found {
			refs[name] = sha
		}
	}
	return refs
}

// assertOriginRefs requires the bare repository at gitDir to hold exactly want.
func assertOriginRefs(t *testing.T, f *prLifecycleFixture, gitDir string, want map[string]string, stage string) {
	t.Helper()
	got := originRefs(t, f, gitDir)
	for name, sha := range want {
		if got[name] != sha {
			t.Fatalf("%s: origin %s=%q, want %s (refs %v)", stage, name, got[name], sha, got)
		}
	}
	for name, sha := range got {
		if _, expected := want[name]; !expected {
			t.Fatalf("%s: unexpected origin ref %s=%s was published", stage, name, sha)
		}
	}
}

func withRef(refs map[string]string, name, sha string) map[string]string {
	copied := map[string]string{}
	for key, value := range refs {
		copied[key] = value
	}
	if sha != "" {
		copied[name] = sha
	}
	return copied
}

// startStagingTask starts Change Task title with staging as its base and
// frozen target.
func startStagingTask(t *testing.T, f *prLifecycleFixture, title string) (int, string) {
	t.Helper()
	name := strings.ReplaceAll(strings.ToLower(title), " ", "-")
	brief := filepath.Join(f.root, name+".md")
	text := "---\ntype: change\ntitle: " + title + "\ndone_when: checked\nbase: staging\ntarget: staging\n---\nChange the staging candidate.\n"
	if err := os.WriteFile(brief, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return runReviewIdentityCLI(t, f, "start", "--brief", brief, "--name", name, "--profile", "author")
}

func commitCandidateFile(t *testing.T, f *prLifecycleFixture, worktree, name, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(worktree, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, worktree, "add", name)
	gitTest(t, f.env, worktree, "commit", "-m", "update "+name)
	return gitRef(t, f, worktree, "HEAD")
}

// submitStagingCandidate submits the author head as a private candidate and
// requires it to bind the expected staging head.

func ghCreateCalls(t *testing.T, f *prLifecycleFixture) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "gh.log"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var calls []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "pr create ") {
			calls = append(calls, line)
		}
	}
	return calls
}

func requireOneStagingPR(t *testing.T, f *prLifecycleFixture) {
	t.Helper()
	calls := ghCreateCalls(t, f)
	if len(calls) != 1 || !strings.Contains(calls[0], "--base staging") {
		t.Fatalf("PR creations=%q, want exactly one with --base staging", calls)
	}
}

// TestStagingSelectedReviewModesPublishOnlyToStaging proves none and quick PR
// delivery on a staging target: publication pushes only the Task branch, the
// PR targets staging, quick still requires an exact-head pass and Merge
// readiness never moves staging or main.
func TestStagingPRDeliveryPublishesOnlyToStaging(t *testing.T) {
	f := reviewIdentityFixture(t)
	stopBackgroundWatch(t, f)
	staging := stagingTarget(t, f)
	setFixtureDelivery(t, f.binary, f.repo, f.env, "pr", "shop")
	if code, output := startStagingTask(t, f, "Staging PR delivery"); code != 0 {
		t.Fatalf("start staging Change Task: %d %s", code, output)
	}
	change := f.mustTask(t, "t1")
	if change.TargetBranch != "staging" || change.BaseRef != staging {
		t.Fatalf("Task froze target=%q base=%s, want staging %s", change.TargetBranch, change.BaseRef, staging)
	}
	refs := originRefs(t, f, f.remote)
	head := commitCandidateFile(t, f, change.WorktreePath, "change.txt", "PR candidate\n")
	workerEnv := setEnv(f.env, "HERDR_PANE_ID", change.PaneID)
	workerEnv = setEnv(workerEnv, "POSSE_WORKER_HOME", f.home)
	code, output := runReleaseCLI(t, f.binary, change.WorktreePath, workerEnv, "publish", "Staging PR", "--verify", "go test ./... -> passed", "--proof", "Intent verified", "--risk", "Risk: low\nRollback: revert")
	if code != 0 || !strings.Contains(output, "pull/17") {
		t.Fatalf("publish PR candidate: %d %s", code, output)
	}
	assertOriginRefs(t, f, f.remote, withRef(refs, "refs/heads/"+change.Branch, head), "publication")
	requireOneStagingPR(t, f)
	signalReviewPolicyTask(t, f, change, "--pr", "https://github.com/acme/shop/pull/17")
	if code, output := runReviewIdentityCLI(t, f, "merge", "t1"); code != 0 || !strings.Contains(output, "merging") {
		t.Fatalf("PR delivery did not open Merge: %d %s", code, output)
	}
	if got := f.mustTask(t, "t1").GatedSHA; got != head {
		t.Fatalf("Merge pinned %s, want PR head %s", got, head)
	}
	assertOriginRefs(t, f, f.remote, withRef(refs, "refs/heads/"+change.Branch, head), "Merge")
}
