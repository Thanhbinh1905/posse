package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type reviewVerdictFixture struct {
	*prMergeFixture
	review     store.Task
	reviewTree string
}

// newReviewVerdictFixture builds a completed Change Task (t1, author profile
// "author") and a working Review Task (t2, profile "reviewer") bound to it.
func newReviewVerdictFixture(t *testing.T) *reviewVerdictFixture {
	t.Helper()
	ctx := context.Background()
	base := newPRMergeFixture(t, "local", stateDone)
	if _, err := base.db.NextTaskLaunchWithIdentity(ctx, base.task.ID, "author", "model-a", true); err != nil {
		t.Fatal(err)
	}
	change, err := base.db.TaskByID(ctx, base.project.ID, base.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	base.task = change
	targets, err := changeCandidateTargets(ctx, base.db, base.project, change)
	if err != nil {
		t.Fatal(err)
	}
	reviewTree := filepath.Join(base.root, "review-sandbox")
	gitTest(t, base.repo, "worktree", "add", "-b", "posse/t2", reviewTree, "refs/heads/posse/t1")
	reviewID, err := base.db.CreateTask(ctx, base.project.ID, store.Task{Seq: 2, Type: "review", ReviewsTaskID: change.ID, Title: "Review t1", State: store.StateActive, MergeMode: "local", Branch: "posse/t2", BaseRef: "posse/t1", WorktreePath: reviewTree, HerdrWorkspaceID: "w3", PaneID: "w3:p1", PaneLabel: "posse:shop:t2", ReviewTargets: targets})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.db.NextTaskLaunchWithIdentity(ctx, reviewID, "reviewer", "model-b", true); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, base.db, reviewID, "working"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base.home, "projects", "shop", "tasks", "t2"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reviewTree, "report.md"), []byte("Findings\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := base.service.Herdr.(*herdr.Fake)
	fake.SnapshotValue.Panes = append(fake.SnapshotValue.Panes, herdr.Pane{PaneID: "w3:p1", WorkspaceID: "w3", Label: "posse:shop:t2", CWD: reviewTree, Agent: "claude", AgentStatus: "idle"})
	review, err := base.db.TaskByID(ctx, base.project.ID, reviewID)
	if err != nil {
		t.Fatal(err)
	}
	return &reviewVerdictFixture{prMergeFixture: base, review: review, reviewTree: reviewTree}
}

func (f *reviewVerdictFixture) signal(t *testing.T, pane string, args ...string) (int, string) {
	t.Helper()
	for key, value := range map[string]string{"HERDR_PANE_ID": pane, workerHomeEnv: f.home} {
		previous, present := os.LookupEnv(key)
		_ = os.Setenv(key, value)
		defer func(key, previous string, present bool) {
			if present {
				_ = os.Setenv(key, previous)
			} else {
				_ = os.Unsetenv(key)
			}
		}(key, previous, present)
	}
	tree := map[string]string{f.review.PaneID: f.reviewTree, "w4:p1": filepath.Join(f.root, "legacy-sandbox")}[pane]
	args = append([]string(nil), args...)
	for i, arg := range args {
		if arg == "report.md" && tree != "" {
			args[i] = filepath.Join(tree, arg)
		}
	}
	code, out, errOut := f.run(append([]string{"signal"}, args...)...)
	return code, out + errOut
}

func (f *reviewVerdictFixture) pass(t *testing.T) (store.ReviewVerdict, bool) {
	t.Helper()
	verdict, err := f.db.ReviewVerdict(context.Background(), f.review.ID)
	if store.IsNotFound(err) {
		return verdict, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return verdict, verdict.Verdict == store.ReviewPass
}

func TestReviewVerdictRecordedFromPosseRecords(t *testing.T) {
	f := newReviewVerdictFixture(t)
	code, out := f.signal(t, f.review.PaneID, "done", "Looks right", "--report", "report.md", "--verdict", "pass")
	if code != 0 {
		t.Fatalf("signal exit=%d %s", code, out)
	}
	verdict, ok := f.pass(t)
	if !ok {
		t.Fatal("pass verdict does not qualify the current candidate")
	}
	wantSHA := strings.TrimSpace(gitTest(t, f.repo, "rev-parse", "refs/heads/posse/t1"))
	digest, err := fileSHA256(filepath.Join(f.home, "projects", "shop", "tasks", "t2", "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	if len(verdict.Targets) != 1 || verdict.Targets[0].Commit != wantSHA || verdict.ReportSHA256 != digest || verdict.Reviewer.Profile != "reviewer" || verdict.Reviewer.ConfiguredModel != "model-b" {
		t.Fatalf("verdict = %#v, want target %s digest %s", verdict, wantSHA, digest)
	}
	code, out, _ = f.run("show", "t2")
	if code != 0 || !strings.Contains(out, "review_verdict") || !strings.Contains(out, "current") {
		t.Fatalf("show omits verdict: %d %s", code, out)
	}
}

func TestReviewVerdictRefusedForMalformedSignals(t *testing.T) {
	f := newReviewVerdictFixture(t)
	for _, args := range [][]string{
		{"done", "x", "--report", "report.md", "--verdict", "approved"},
		{"working", "x", "--verdict", "pass"},
		{"done", "x", "--report", "report.md", "--verdict"},
	} {
		if code, out := f.signal(t, f.review.PaneID, args...); code == 0 {
			t.Fatalf("malformed %v accepted: %s", args, out)
		}
	}
	// A Review Worker that omits the verdict records the Report but never qualifies.
	if code, out := f.signal(t, f.review.PaneID, "done", "x", "--report", "report.md"); code != 0 {
		t.Fatalf("done without verdict: %d %s", code, out)
	}
	if _, ok := f.pass(t); ok {
		t.Fatal("missing verdict qualified")
	}
	if _, err := f.db.ReviewVerdict(context.Background(), f.review.ID); err == nil {
		t.Fatal("missing verdict recorded a row")
	}
}

func TestReviewVerdictDuplicateCompletionAndTeardownRebuild(t *testing.T) {
	f := newReviewVerdictFixture(t)
	ctx := context.Background()
	if code, out := f.signal(t, f.review.PaneID, "done", "first", "--report", "report.md", "--verdict", "pass"); code != 0 {
		t.Fatalf("signal: %d %s", code, out)
	}
	if code, out := f.signal(t, f.review.PaneID, "done", "again", "--report", "report.md", "--verdict", "changes_requested"); code != 0 {
		t.Fatalf("duplicate completion: %d %s", code, out)
	}
	if verdict, err := f.db.ReviewVerdict(ctx, f.review.ID); err != nil || verdict.Verdict != "pass" {
		t.Fatalf("duplicate replaced verdict: %#v %v", verdict, err)
	}
	if err := declareForTest(ctx, f.db, f.review.ID, "torn-down"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.pass(t); !ok {
		t.Fatal("Teardown removed the current pass")
	}
	if count, err := f.db.RebuildFromSnapshots(ctx, f.home); err != nil || count != 2 {
		t.Fatalf("rebuild = %d, %v", count, err)
	}
	if _, ok := f.pass(t); !ok {
		t.Fatal("rebuild lost the current pass")
	}
}

func TestReviewAdmissionRefusesIncompleteChangeAndPinsCompletedRevision(t *testing.T) {
	fixture := newStartFixture(t)
	configureReviewIdentityFixture(t, fixture, "[profiles.reviewer]\nkind = \"pi\"\nmodel = \"model-b\"\n")
	seedReviewAuthor(t, fixture)
	brief := filepath.Join(filepath.Dir(fixture.brief), "review-brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: review\ntitle: Review launch identity\ndone_when: the author change is independently reviewed\nreview_of: t1\n---\nReview the candidate.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func() (int, string) {
		var output strings.Builder
		cli := fixture.service.CLI()
		cli.Out, cli.ErrOut = &output, &output
		code := cli.Run([]string{"start", "--brief", brief, "--name", "review-launch-identity", "--profile", "reviewer"})
		return code, output.String()
	}
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var authorID int64
	if err := db.QueryRowContext(context.Background(), `SELECT id FROM tasks WHERE seq=1`).Scan(&authorID); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(context.Background(), db, authorID, "working"); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code == 0 || !strings.Contains(out, "review_target_incomplete") {
		t.Fatalf("review of a working Change: %d %s", code, out)
	}
	if err := declareForTest(context.Background(), db, authorID, "done"); err != nil {
		t.Fatal(err)
	}
	if code, out := run(); code != 0 {
		t.Fatalf("review of a done Change: %d %s", code, out)
	}
	wantSHA := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "refs/heads/posse/author"))
	var gotSHA string
	if err := db.QueryRowContext(context.Background(), `SELECT commit_sha FROM review_targets WHERE task_id=(SELECT id FROM tasks WHERE seq=2)`).Scan(&gotSHA); err != nil || gotSHA != wantSHA {
		t.Fatalf("pinned target = %q, %v; want %s", gotSHA, err, wantSHA)
	}
}
