//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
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

func TestContractGreenhouseDoneUsesDeliveredPR(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "greenhouse")
	contractWrite(t, filepath.Join(f.root, "bin", "greenhouse"), `#!/bin/sh
set -eu
head=$(git rev-parse HEAD)
printf '{"run":{"status":"ci-ready","candidate":"%s","pipeline":{"stages":[{"name":"review","status":"passed"}]}},"delivery":{"current":true,"pr_number":17,"pr_url":"https://github.com/acme/shop/pull/17","pushed_head":"%s","checks":[]} }\n' "$head" "$head"
`, 0700)
	brief := filepath.Join(f.root, "greenhouse.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: fix(test): greenhouse contract\ndone_when: Greenhouse PR is recorded\n---\nExercise Greenhouse delivery.\n", 0600)
	f.ok(t, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "contract-t1", "--profile", "author")
	task := f.show(t, "t1")
	head := f.commit(t, task, "greenhouse.txt")
	out := f.ok(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Greenhouse completed")
	if strings.Contains(out, "no_pr") {
		t.Fatalf("Greenhouse done retained no_pr: %s", out)
	}
	f.idle(t, task)
	f.state(t, "t1", "done")
	f.gatePR(t, "t1", head)
	if got := f.show(t, "t1").PR; got != "https://github.com/acme/shop/pull/17" {
		t.Fatalf("Task PR = %q, want Greenhouse PR", got)
	}
	if got := f.head(t, task.Worktree, "HEAD"); got != head {
		t.Fatalf("declared head = %s, want %s", got, head)
	}
	var count int
	f.withDB(t, func(db *store.DB, project store.Project) {
		if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM inbox WHERE kind='merge_ready' AND task_id=(SELECT id FROM tasks WHERE project_id=? AND seq=1)`, project.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
	})
	if count != 1 {
		t.Fatalf("merge_ready count = %d, want 1", count)
	}
	if out, err := f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Wrong PR", "--pr", "https://github.com/acme/shop/pull/18"); err == nil || !strings.Contains(out, "https://github.com/acme/shop/pull/17") || !strings.Contains(out, "https://github.com/acme/shop/pull/18") {
		t.Fatalf("mismatched --pr was not refused with both URLs: %v\n%s", err, out)
	}
}

func TestContractGreenhouseDoneRefusesMissingPR(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "greenhouse")
	contractWrite(t, filepath.Join(f.root, "bin", "greenhouse"), `#!/bin/sh
set -eu
head=$(git rev-parse HEAD)
printf '{"run":{"status":"ci-ready","candidate":"%s","pipeline":{"stages":[{"name":"review","status":"passed"}]}},"delivery":{"current":true,"pushed_head":"%s","checks":[]} }\n' "$head" "$head"
`, 0700)
	brief := filepath.Join(f.root, "greenhouse.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: fix(test): greenhouse without pr\ndone_when: missing PR is refused\n---\nExercise Greenhouse delivery.\n", 0600)
	f.ok(t, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "contract-t1", "--profile", "author")
	task := f.show(t, "t1")
	f.commit(t, task, "greenhouse.txt")
	out, err := f.command(t, task.Worktree, f.workerEnv(t, task), "signal", "done", "Greenhouse completed")
	if err == nil || !strings.Contains(out, "Greenhouse reports no PR for a Change with commits") {
		t.Fatalf("done without Greenhouse PR was not refused clearly: %v\n%s", err, out)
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
