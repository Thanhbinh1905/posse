package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

const rewriteQuote = "approve hết nhé"

// newPublishedRewriteFixture publishes a quick-review PR Task, records a pass
// for the published head and delivers a fix instruction bound to that head.
func newPublishedRewriteFixture(t *testing.T) *prMergeFixture {
	t.Helper()
	f := newPRMergeFixture(t, "pr", store.StateWorking)
	installValidationPlanForReview(t, f, "quick")
	if code, output, stderr := f.run("publish", "Worker completion summary"); code != 0 {
		t.Fatalf("first publish: %d %s %s", code, output, stderr)
	}
	recordCandidateReviewPass(t, f, f.headSHA)
	queueDeliveredValidationFix(t, f)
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
	token, err := f.db.EnsurePRBodyMarker(context.Background(), f.task.ID, "", "https://github.com/acme/shop/pull/17")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GH_BODY", managedPublishBody("previous body", token))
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

func (f *prMergeFixture) rewriteNotices(t *testing.T) []map[string]string {
	t.Helper()
	notices, err := f.db.Notices(context.Background(), f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var rewrites []map[string]string
	for _, notice := range notices {
		if notice.Kind != "branch_rewritten" {
			continue
		}
		var data map[string]string
		if err := json.Unmarshal([]byte(notice.DataJSON), &data); err != nil {
			t.Fatal(err)
		}
		rewrites = append(rewrites, data)
	}
	return rewrites
}

func TestPublishRefusesRewriteWithoutApprovalAndRecordsApprovedRewrite(t *testing.T) {
	f := newPublishedRewriteFixture(t)
	oldHead := f.headSHA
	newHead := f.amend(t, false)

	code, output, _ := f.run("publish", "Worker completion summary")
	if code != 1 || !strings.Contains(output, "publish_rewrite_required") || !strings.Contains(output, "posse publish --rewrite --user-approved") {
		t.Fatalf("plain publish after amend: exit=%d output=%s", code, output)
	}
	if got := f.originHead(t); got != oldHead {
		t.Fatalf("refused publish moved origin to %s", got)
	}
	if code, output, _ := f.run("publish", "--rewrite", "Worker completion summary"); code == 0 || !strings.Contains(output, "--user-approved") {
		t.Fatalf("rewrite without a quote: exit=%d output=%s", code, output)
	}

	if code, output, stderr := f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary"); code != 0 {
		t.Fatalf("approved rewrite: %d %s %s", code, output, stderr)
	}
	if got := f.originHead(t); got != newHead {
		t.Fatalf("approved rewrite left origin at %s, want %s", got, newHead)
	}
	rewrites := f.rewriteNotices(t)
	if len(rewrites) != 1 || rewrites[0]["from_head"] != oldHead || rewrites[0]["to_head"] != newHead || rewrites[0]["user_quote"] != rewriteQuote {
		t.Fatalf("rewrite record = %#v", rewrites)
	}
	if code, output, _ := f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary"); code != 1 || !strings.Contains(output, "rewrite_not_needed") {
		t.Fatalf("rewrite of an already published head: exit=%d output=%s", code, output)
	}
}

func TestPublishRewriteRecordsBeforePushing(t *testing.T) {
	f := newPublishedRewriteFixture(t)
	oldHead := f.originHead(t)
	f.amend(t, false)
	if _, err := f.db.ExecContext(context.Background(), `CREATE TRIGGER reject_branch_rewrite BEFORE INSERT ON notices WHEN NEW.kind='branch_rewritten' BEGIN SELECT RAISE(ABORT, 'simulated record failure'); END`); err != nil {
		t.Fatal(err)
	}

	code, output, _ := f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary")
	if code == 0 || !strings.Contains(output, "simulated record failure") {
		t.Fatalf("publish with failed rewrite record: exit=%d output=%s", code, output)
	}
	if got := f.originHead(t); got != oldHead {
		t.Fatalf("record failure pushed rewritten head %s, want origin unchanged at %s", got, oldHead)
	}
}

func TestPublishRewriteKeepsRecordWhenPushFails(t *testing.T) {
	f := newPublishedRewriteFixture(t)
	oldHead := f.originHead(t)
	newHead := f.amend(t, false)
	hook := filepath.Join(f.remote, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	code, output, _ := f.run("publish", "--rewrite", "--user-approved", rewriteQuote, "Worker completion summary")
	if code != 1 || !strings.Contains(output, "pr_push_failed") {
		t.Fatalf("publish with rejected push: exit=%d output=%s", code, output)
	}
	if got := f.originHead(t); got != oldHead {
		t.Fatalf("rejected push moved origin to %s, want %s", got, oldHead)
	}
	rewrites := f.rewriteNotices(t)
	if len(rewrites) != 1 || rewrites[0]["from_head"] != oldHead || rewrites[0]["to_head"] != newHead || rewrites[0]["user_quote"] != rewriteQuote {
		t.Fatalf("rewrite record after rejected push = %#v", rewrites)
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
	if code != 1 || !strings.Contains(output, "publish_rewrite_refused") {
		t.Fatalf("rewrite over a foreign push: exit=%d output=%s", code, output)
	}
	if got := f.originHead(t); got != foreign || len(f.rewriteNotices(t)) != 0 {
		t.Fatalf("refused rewrite changed origin to %s or recorded %#v", got, f.rewriteNotices(t))
	}
}
