package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestDecisionsReconcileAfterTaskTeardown(t *testing.T) {
	ctx := context.Background()
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "A", MergeMode: "local", State: StateQueued})
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, taskID, "torn-down"); err != nil {
		t.Fatal(err)
	}
	d, err := db.RaiseDecision(ctx, DecisionRequest{ProjectID: project.ID, TaskID: taskID, Origin: "late-question", Kind: "question", Question: "Continue?", Options: []string{"yes", "no"}})
	if err != nil {
		t.Fatal(err)
	}
	review, err := db.RaiseDecision(ctx, DecisionRequest{ProjectID: project.ID, TaskID: taskID, Origin: "late-discard", Kind: "discard", Question: "Discard it?", Options: []string{"approve", "keep"}})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := db.Decisions(ctx, project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("torn-down Task Decision remains pending: %#v", pending)
	}
	for _, id := range []int64{d.ID, review.ID} {
		decision, err := db.Decision(ctx, project.ID, id)
		if err != nil || decision.ObsoleteAt == 0 {
			t.Fatalf("Decision %d not obsoleted: %#v %v", id, decision, err)
		}
	}
}

func TestTornDownTaskDecisionsCannotBeAnsweredDirectly(t *testing.T) {
	for _, kind := range []string{"discard", "question"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
			if err != nil {
				t.Fatal(err)
			}
			taskID, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "A", MergeMode: "local", State: StateQueued})
			if err != nil {
				t.Fatal(err)
			}
			decision, err := db.RaiseDecision(ctx, DecisionRequest{ProjectID: project.ID, TaskID: taskID, Origin: "direct-answer", Kind: kind, Question: "Continue?", Options: []string{"yes", "no"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := declareForTest(ctx, db, taskID, "torn-down"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.AnswerDecision(ctx, project.ID, decision.ID, "yes", "user", "Continue"); err == nil {
				t.Fatal("torn-down Task Decision accepted direct answer")
			}
			decision, err = db.Decision(ctx, project.ID, decision.ID)
			if err != nil || decision.ObsoleteAt == 0 || decision.Answer != "" {
				t.Fatalf("Decision was not obsoleted: %#v %v", decision, err)
			}
		})
	}
}
