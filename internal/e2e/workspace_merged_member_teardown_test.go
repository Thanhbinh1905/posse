//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWorkspaceTeardownSettlesMergedMemberPRAfterTargetAdvances(t *testing.T) {
	f := newWorkspacePRReadinessFixture(t)
	f.writeView(t, f.head, "APPROVED")
	writeMergedMemberView := func() {
		t.Helper()
		view := map[string]any{
			"url": f.prURL, "state": "MERGED", "headRefOid": f.head, "headRefName": f.branch,
			"baseRefName": "main", "mergeable": "MERGEABLE", "reviewDecision": "APPROVED",
			"headRepository": map[string]any{"nameWithOwner": "acme/member"},
			"mergeCommit":    map[string]any{"oid": f.head}, "statusCheckRollup": []any{},
		}
		encoded, err := json.Marshal(view)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.viewPath, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	gitTest(t, f.base.env, f.memberRoot, "merge", "--ff-only", f.head)
	if err := os.WriteFile(filepath.Join(f.memberRoot, "later-change.txt"), []byte("advance target beyond published head\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.base.env, f.memberRoot, "add", "later-change.txt")
	gitTest(t, f.base.env, f.memberRoot, "commit", "-m", "advance target beyond published head")
	targetTip := strings.TrimSpace(gitTest(t, f.base.env, f.memberRoot, "rev-parse", "HEAD"))
	if _, err := gitCommand(f.base.env, f.memberRoot, "merge-base", "--is-ancestor", f.head, targetTip); err != nil {
		t.Fatalf("published head is not an ancestor of advanced target: %v", err)
	}
	gitTest(t, f.base.env, f.memberRoot, "push", "origin", "HEAD:refs/heads/main")
	gitTest(t, f.base.env, f.worktree, "fetch", "origin", "main:refs/remotes/origin/main")
	if _, err := f.base.db.ExecContext(context.Background(), `UPDATE task_members SET state='unchanged',gated_sha='' WHERE task_id=? AND repo='member'`, f.taskID); err != nil {
		t.Fatal(err)
	}
	f.writeView(t, f.head, "APPROVED")
	mergeBeforePoll := exec.Command(f.base.binary, "merge", "t1")
	mergeBeforePoll.Dir, mergeBeforePoll.Env = f.workspace, f.leadEnv
	mergeOutput, mergeErr := mergeBeforePoll.CombinedOutput()
	if mergeErr == nil || !strings.Contains(string(mergeOutput), "no change to deliver") {
		t.Fatalf("merge did not reproduce the no-member-change refusal: err=%v\n%s", mergeErr, mergeOutput)
	}
	writeMergedMemberView()

	discard := exec.Command(f.base.binary, "close", "t1", "--discard", "--quote", "User approved discarding this Task")
	discard.Dir, discard.Env = f.workspace, f.leadEnv
	if output, err := discard.CombinedOutput(); err != nil {
		t.Fatalf("approved discard refused the externally merged Member PR: %v\n%s", err, output)
	}
	task, err := f.base.db.TaskByID(context.Background(), f.project.ID, f.taskID)
	if err != nil || task.State != store.StateClosed || task.CloseReason != store.ClosedMerged {
		t.Fatalf("workspace Task after discard = %#v, %v; want closed as merged", task, err)
	}
	member, err := f.base.db.TaskRepos(context.Background(), f.taskID)
	if err != nil || len(member) != 1 || member[0].State != store.TaskRepoMerged {
		t.Fatalf("workspace Members after teardown = %#v, %v", member, err)
	}
	merge := exec.Command(f.base.binary, "merge", "t1")
	merge.Dir, merge.Env = f.workspace, f.leadEnv
	if output, err := merge.CombinedOutput(); err != nil || !strings.Contains(string(output), "already merged") {
		t.Fatalf("merge disagreed with the settled workspace Task: err=%v\n%s", err, output)
	}
	discard = exec.Command(f.base.binary, "close", "t1", "--discard", "--quote", "User approved discarding this Task")
	discard.Dir, discard.Env = f.workspace, f.leadEnv
	if output, err := discard.CombinedOutput(); err != nil {
		t.Fatalf("discard disagreed with the settled workspace Task: %v\n%s", err, output)
	}
}

func TestWorkspaceCloseKeepsMergedMemberBranch(t *testing.T) {
	f := newWorkspacePRReadinessFixture(t)
	view := fmt.Sprintf(`{"url":%q,"state":"MERGED","headRefOid":%q,"headRefName":%q,"baseRefName":"main","headRepository":{"nameWithOwner":"acme/member"},"mergeCommit":{"oid":%q},"statusCheckRollup":[]}`, f.prURL, f.head, f.branch, f.head)
	if err := os.WriteFile(f.viewPath, []byte(view), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.base.env, f.memberRoot, "merge", "--ff-only", f.head)
	gitTest(t, f.base.env, f.memberRoot, "push", "origin", "HEAD:refs/heads/main")
	for _, closed := range []string{"closed_panes", "already_torn_down: true"} {
		output := runPosse(t, f.base.binary, f.workspace, f.leadEnv, "close", "t1", "--keep-branch")
		if !strings.Contains(output, closed) || !strings.Contains(output, "branch_removed: false") || !strings.Contains(output, "member,false") {
			t.Fatalf("close --keep-branch output = %s", output)
		}
		gitTest(t, f.base.env, f.memberRoot, "rev-parse", "--verify", "refs/heads/"+f.branch)
	}
}
