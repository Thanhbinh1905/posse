package app

import (
	"context"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func recordCandidateReviewPass(t *testing.T, fixture *prMergeFixture, candidateHead string) {
	t.Helper()
	ctx := context.Background()
	if _, err := fixture.db.NextTaskLaunchWithIdentity(ctx, fixture.task.ID, "author", "model-a", true); err != nil {
		t.Fatal(err)
	}
	var err error
	fixture.task, err = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	reviewID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{
		Seq: 2, Type: "review", ReviewsTaskID: fixture.task.ID, Title: "Independent candidate review", State: store.StateActive,
		MergeMode: "local", ReviewTargets: []store.ReviewTarget{{Repository: fixture.project.Name, Commit: candidateHead}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.NextTaskLaunchWithIdentity(ctx, reviewID, "reviewer", "model-b", true); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, fixture.db, reviewID, "working"); err != nil {
		t.Fatal(err)
	}
	review, err := fixture.db.TaskByID(ctx, fixture.project.ID, reviewID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.Declare(ctx, review, store.Declaration{Verb: "done", Note: "Review passed", Verdict: &store.ReviewVerdictInput{
		Verdict: store.ReviewPass, ReportSHA256: strings.Repeat("a", 64),
	}}); err != nil {
		t.Fatalf("record independent candidate Review: %v", err)
	}
}
