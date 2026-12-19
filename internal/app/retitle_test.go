package app

import (
	"context"
	"strings"
	"testing"
)

func TestRetitleValidatesAndPersistsConventionalPRTitle(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateWorking)
	for _, invalid := range []string{"Not conventional", "fix:", "Fix(publish): capitalized type", "fix(publish): line one\nline two"} {
		code, output, stderr := fixture.run("retitle", "t1", invalid)
		if code == 0 || !strings.Contains(output+stderr, "pr_title_invalid") {
			t.Fatalf("invalid title %q was accepted: code=%d output=%s stderr=%s", invalid, code, output, stderr)
		}
	}
	before, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil || before.PRTitle != "" {
		t.Fatalf("invalid retitle changed the saved PR title: %#v, %v", before, err)
	}

	want := "fix(publish)!: preserve the explicit PR title"
	code, output, stderr := fixture.run("retitle", "t1", want)
	if code != 0 || !strings.Contains(output, want) {
		t.Fatalf("valid retitle: code=%d output=%s stderr=%s", code, output, stderr)
	}
	task, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil || task.Title != "E2E PR title" || task.PRTitle != want {
		t.Fatalf("retitled Task = %#v, %v", task, err)
	}

}

func TestRetitleRefusesNonPRChangeTask(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", stateWorking)
	code, output, stderr := fixture.run("retitle", "t1", "fix(publish): update the title")
	if code == 0 || !strings.Contains(output+stderr, "retitle_refused") {
		t.Fatalf("retitle of local Task was not refused: code=%d output=%s stderr=%s", code, output, stderr)
	}
	task, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil || task.PRTitle != "" {
		t.Fatalf("refused retitle changed the saved PR title: %#v, %v", task, err)
	}
}
