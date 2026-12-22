//go:build e2e

package e2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestDownExplainsFinishedTaskDecisionWithoutLead(t *testing.T) {
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	task := prepareDiscardPRTask(t, fixture)
	if err := declareForTest(context.Background(), fixture.db, task.ID, "done"); err != nil {
		t.Fatal(err)
	}
	fixture.writeGraphQL(t, "pr1", "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", task.GatedSHA)
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "status", "t1")
	decisions, err := fixture.db.Decisions(context.Background(), fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "merge" {
		t.Fatalf("merge Decision = %#v, %v", decisions, err)
	}
	command := exec.Command(fixture.binary, "down")
	command.Dir, command.Env = fixture.repo, fixture.env
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "t1 is finished and waits for your merge decision: "+decisions[0].Question) || !strings.Contains(string(output), "Run `posse up` and answer the Lead") {
		t.Fatalf("down did not explain the finished Task, Decision, and next step: err=%v output=%s", err, output)
	}
}

func TestDownExplainsFinishedTaskWithoutDecision(t *testing.T) {
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	task := prepareDiscardPRTask(t, fixture)
	if err := declareForTest(context.Background(), fixture.db, task.ID, "done"); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(fixture.binary, "down")
	command.Dir, command.Env = fixture.repo, fixture.env
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "t1 is finished and not closed") || !strings.Contains(string(output), "Run `posse up` and answer the Lead") {
		t.Fatalf("down did not explain the finished Task and next step: err=%v output=%s", err, output)
	}
}
