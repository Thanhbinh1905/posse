//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestContractCoreLoopLocal(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	head := f.commit(t, task, "local.txt")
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

func TestContractCoreLoopPR(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "pr")
	task := f.start(t, "t1", "change", "")
	head := f.commit(t, task, "pr.txt")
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
