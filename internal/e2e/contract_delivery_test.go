//go:build e2e

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestContractCoreLoopLocal(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	f.commit(t, task, "local.txt")
	gitTest(t, f.env, task.Worktree, "commit", "--amend", "--allow-empty", "-m", "Add local.txt\n\nCo-Authored-By: Claude <noreply@anthropic.com>")
	attributedHead := f.head(t, task.Worktree, "HEAD")
	if out, err := f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Contract result"); err == nil || !strings.Contains(out, "refusing to deliver") || !strings.Contains(out, attributedHead[:7]) || !strings.Contains(out, "Co-Authored-By: Claude") || !strings.Contains(out, "deliver it again as before, then retry the command") {
		t.Fatalf("done with agent attribution was not refused with repair steps: err=%v\n%s", err, out)
	}
	if task := f.show(t, "t1"); task.Declared == "done" {
		t.Fatalf("attributed commit was recorded as done: %+v", task)
	}
	gitTest(t, f.env, task.Worktree, "commit", "--amend", "-m", "Add local.txt without agent credit")
	head := f.head(t, task.Worktree, "HEAD")
	f.done(t, task)
	f.state(t, "t1", "done")
	f.ok(t, f.repo, f.leadEnv, "merge", "t1")
	f.refused(t, f.repo, f.leadEnv, "merge", "t1", "--execute")
	f.ok(t, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge this local change")
	f.state(t, "t1", "merged")
	if got := f.head(t, f.repo, "main"); got != head {
		t.Fatalf("landed %s, want done head %s", got, head)
	}
	if got := f.show(t, "t1").PR; got != "" {
		t.Fatalf("local delivery created PR %s", got)
	}
}

func TestContractI1RejectMovedPRHead(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "pr")
	task := f.start(t, "t1", "change", "")
	base := f.head(t, f.remote, "main")
	doneHead := f.commit(t, task, "declared.txt")
	f.publish(t, task)
	f.done(t, task, "--pr", "https://github.com/acme/shop/pull/17")
	f.state(t, "t1", "done")
	f.gatePR(t, "t1", doneHead)
	otherCheckout := filepath.Join(f.root, "later-push")
	gitTest(t, f.env, f.repo, "clone", "--branch", "posse/t1", f.remote, otherCheckout)
	laterHead := f.commit(t, contractTask{Worktree: otherCheckout}, "later.txt")
	gitTest(t, f.env, otherCheckout, "push", "origin", "HEAD:posse/t1")
	f.forge(t, "OPEN", laterHead, "")
	f.refused(t, f.repo, f.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge the declared change")
	if got := f.head(t, f.remote, "main"); got != base {
		t.Fatalf("refused merge changed target to %s", got)
	}
	if _, err := os.Stat(f.ghMerge); !os.IsNotExist(err) {
		t.Fatalf("refused merge reached forge: %v", err)
	}
}

func TestContractGreenhouseFailWaitsForAutomaticResume(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "greenhouse")
	brief := filepath.Join(f.root, "t1.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: fix(test): wait for Greenhouse resume\ndone_when: paused run cannot be failed\n---\nExercise the CLI contract.\n", 0600)
	f.ok(t, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "contract-t1", "--profile", "author")
	task := f.show(t, "t1")
	f.workerEnv(t, task)
	f.commit(t, task, "work.txt")
	resumeAt := time.Now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	inspect := fmt.Sprintf(`{"run_id":"run-17","run":{"status":"paused","stage":"review","pause":{"auto_resume_at":%q},"pipeline":{"reason":"backend unavailable (503)"}}}`, resumeAt)
	contractWrite(t, filepath.Join(f.root, "bin", "greenhouse"), "#!/bin/sh\nprintf '%s\\n' '"+inspect+"'\n", 0700)

	out, err := f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "fail", "provider unavailable")
	if err == nil || !strings.Contains(out, resumeAt) || !strings.Contains(out, "backend unavailable (503)") || !strings.Contains(out, "greenhouse axi watch --run run-17 --wait 1m") || !strings.Contains(out, "posse signal ask") {
		t.Fatalf("fail during planned Greenhouse resume was not refused with wait instructions: err=%v\n%s", err, out)
	}
	if got := f.show(t, "t1"); got.Declared != "" {
		t.Fatalf("refused fail was recorded: %+v", got)
	}
	f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "ask", "The problem is unrelated to Greenhouse")
	pastResume := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	inspect = fmt.Sprintf(`{"run_id":"run-17","run":{"status":"paused","stage":"review","pause":{"auto_resume_at":%q},"pipeline":{"reason":"backend unavailable (503)"}}}`, pastResume)
	contractWrite(t, filepath.Join(f.root, "bin", "greenhouse"), "#!/bin/sh\nprintf '%s\\n' '"+inspect+"'\n", 0700)
	out, err = f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Greenhouse resume expired")
	if err == nil || !strings.Contains(out, "greenhouse axi resume --run 'run-17'") {
		t.Fatalf("done did not give the Worker a usable expired-pause resume command: err=%v\\n%s", err, out)
	}
	f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "fail", "provider still unavailable")
	f.state(t, "t1", "fail")
}

func TestContractGreenhouseDoneRejectsAttribution(t *testing.T) {
	f := newContractFixture(t, "greenhouse")
	brief := filepath.Join(f.root, "t1.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: fix(contract): check greenhouse attribution\ndone_when: refusal names the attributed commit\n---\nExercise the CLI contract.\n", 0600)
	f.ok(t, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "contract-t1", "--profile", "author")
	task := f.show(t, "t1")
	f.workerEnv(t, task)
	f.commit(t, task, "greenhouse.txt")
	gitTest(t, f.env, task.Worktree, "commit", "--amend", "--allow-empty", "-m", "Add greenhouse.txt\n\nCo-Authored-By: Claude <noreply@anthropic.com>")
	attributedHead := f.head(t, task.Worktree, "HEAD")
	gitTest(t, f.env, task.Worktree, "push", "origin", "HEAD:posse/t1")
	if pushed := f.head(t, f.remote, "refs/heads/posse/t1"); pushed != attributedHead {
		t.Fatalf("Greenhouse-style push did not publish the attributed head: got %s, want %s", pushed, attributedHead)
	}
	out, err := f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Contract result")
	if err == nil || !strings.Contains(out, "refusing to deliver") || !strings.Contains(out, attributedHead[:7]) || !strings.Contains(out, "Co-Authored-By: Claude") || !strings.Contains(out, "deliver it again as before, then retry the command") {
		t.Fatalf("Greenhouse done with agent attribution was not refused with repair steps: err=%v\n%s", err, out)
	}
	t.Logf("Greenhouse done refused before Merge:\n%s", out)
}

func TestContractCoreLoopPR(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "pr")
	task := f.start(t, "t1", "change", "")
	f.commit(t, task, "pr.txt")
	gitTest(t, f.env, task.Worktree, "commit", "--amend", "--allow-empty", "-m", "Add pr.txt\n\nCo-Authored-By: Claude <noreply@anthropic.com>")
	attributedHead := f.head(t, task.Worktree, "HEAD")
	doneOutput, doneErr := f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Contract result", "--pr", "https://github.com/acme/shop/pull/17")
	if doneErr == nil || !strings.Contains(doneOutput, "refusing to deliver") || !strings.Contains(doneOutput, attributedHead[:7]) || !strings.Contains(doneOutput, "Co-Authored-By: Claude") || !strings.Contains(doneOutput, "deliver it again as before, then retry the command") {
		t.Fatalf("PR done with agent attribution was not refused: err=%v\n%s", doneErr, doneOutput)
	}
	t.Logf("PR done refused before delivery:\n%s", doneOutput)
	publishOutput, publishErr := f.command(t, task.Worktree, f.workerEnv(t, task), "publish", "Contract change")
	if publishErr == nil || !strings.Contains(publishOutput, "refusing to deliver") || !strings.Contains(publishOutput, attributedHead[:7]) || !strings.Contains(publishOutput, "Co-Authored-By: Claude") {
		t.Fatalf("publish with agent attribution was not refused before push: err=%v\n%s", publishErr, publishOutput)
	}
	t.Logf("publish refused before push:\n%s", publishOutput)
	if out, err := gitCommand(f.env, f.remote, "show-ref", "--verify", "refs/heads/posse/t1"); err == nil {
		t.Fatalf("attributed commit was pushed to origin: %s", out)
	}
	gitTest(t, f.env, task.Worktree, "commit", "--amend", "-m", "Add pr.txt without agent credit")
	head := f.head(t, task.Worktree, "HEAD")
	if out := f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Before publish"); !strings.Contains(out, "no_pr") {
		t.Fatalf("done without a PR lacks the no_pr fact:\n%s", out)
	}
	f.publish(t, task)
	f.done(t, task, "--pr", "https://github.com/acme/shop/pull/17")
	task = f.state(t, "t1", "done")
	if task.PR == "" || f.head(t, f.remote, "posse/t1") != head {
		t.Fatalf("unpublished done: %+v", task)
	}
	f.gatePR(t, "t1", head)
	f.refused(t, f.repo, f.leadEnv, "merge", "t1", "--execute")
	f.landPR(t, task, head)
}
