package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const rewriteQuote = "approve hết nhé"

func newPublishedRewriteFixture(t *testing.T) *prMergeFixture {
	t.Helper()
	f := newPRMergeFixture(t, "pr", stateWorking)
	installValidationPlanForReview(t, f, "quick")
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("first publish: %d %s %s", code, output, stderr)
	}
	recordCandidateReviewPass(t, f, f.headSHA)
	currentTask, err := f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.task.Launches = currentTask.Launches
	return f
}

// amend rewrites the published commit and prepares the fake forge to report
// the rewritten head on the existing PR.
func (f *prMergeFixture) amend(t *testing.T, changeTree bool) string {
	t.Helper()
	if changeTree {
		if err := os.WriteFile(filepath.Join(f.worktree, "change.txt"), []byte("worker change, cleaned\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitTest(t, f.worktree, "add", "change.txt")
	}
	gitTest(t, f.worktree, "commit", "--amend", "-m", "feat: clean worker change")
	head := strings.TrimSpace(gitTest(t, f.worktree, "rev-parse", "HEAD"))
	openPR := fmt.Sprintf(`[{"url":"https://github.com/acme/shop/pull/17","headRefName":"posse/t1","headRefOid":"%s"}]`, head)
	if err := os.WriteFile(f.ghOpenPRs, []byte(openPR), 0o600); err != nil {
		t.Fatal(err)
	}
	f.setGHHead(t, head)
	return head
}

func (f *prMergeFixture) originHead(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(gitTest(t, f.remote, "rev-parse", "refs/heads/posse/t1"))
}

func TestPublishRefusesRewriteWithoutApprovalAndPushesApprovedRewrite(t *testing.T) {
	f := newPublishedRewriteFixture(t)
	oldHead := f.headSHA
	newHead := f.amend(t, false)

	code, output, _ := f.run("publish", "Worker completion summary")
	if code != 1 || !strings.Contains(output, "git_failed") {
		t.Fatalf("plain publish after amend: exit=%d output=%s", code, output)
	}
	if got := f.originHead(t); got != oldHead {
		t.Fatalf("refused publish moved origin to %s", got)
	}
	if code, output, _ := f.run("publish", "--rewrite", "Worker completion summary"); code == 0 || !strings.Contains(output, "--user-approved") {
		t.Fatalf("rewrite without a quote: exit=%d output=%s", code, output)
	}

	if code, output, stderr := f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary"); code != 0 || !strings.Contains(output, "rewritten: true") || !strings.Contains(output, "Include the rewritten PR head in the Worker done summary") {
		t.Fatalf("approved rewrite: %d %s %s", code, output, stderr)
	}
	if got := f.originHead(t); got != newHead {
		t.Fatalf("approved rewrite left origin at %s, want %s", got, newHead)
	}
	code, output, _ = f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary")
	requireFailureCode(t, code == 1, output, "usage")
}

func TestPublishRewriteLeavesOriginUnchangedWhenPushFails(t *testing.T) {
	f := newPublishedRewriteFixture(t)
	oldHead := f.originHead(t)
	f.amend(t, false)
	hook := filepath.Join(f.remote, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	code, output, _ := f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary")
	if code != 1 || !strings.Contains(output, "git_failed") {
		t.Fatalf("publish with rejected push: exit=%d output=%s", code, output)
	}
	if got := f.originHead(t); got != oldHead {
		t.Fatalf("rejected push moved origin to %s, want %s", got, oldHead)
	}
}

func TestPublishRewriteLeaseRefusesUnknownOriginHead(t *testing.T) {
	f := newPublishedRewriteFixture(t)
	other := filepath.Join(f.root, "other")
	gitTest(t, f.root, "clone", "-q", "--branch", "posse/t1", f.remote, other)
	gitTest(t, other, "-c", "user.name=Other", "-c", "user.email=other@example.test", "commit", "--allow-empty", "-m", "pushed by someone else")
	gitTest(t, other, "push", "-q", "origin", "posse/t1")
	foreign := f.originHead(t)
	f.amend(t, false)

	code, output, _ := f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary")
	requireFailureCode(t, code == 1, output, "user_only")
	if got := f.originHead(t); got != foreign {
		t.Fatalf("refused rewrite changed origin to %s", got)
	}
}
