//go:build e2e

package e2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
)

func TestDownExplainsFinishedTasksWithoutLead(t *testing.T) {
	for _, test := range []struct {
		name     string
		decision bool
		want     string
	}{
		{name: "merge Decision", decision: true, want: "is finished and waits for your merge decision:"},
		{name: "no Decision", want: "is finished and not closed"},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newPRLifecycleFixture(t)
			defer fixture.db.Close()
			task := prepareDiscardPRTask(t, fixture)
			if err := declareForTest(context.Background(), fixture.db, task.ID, "done"); err != nil {
				t.Fatal(err)
			}
			if test.decision {
				fixture.writeGraphQL(t, "pr1", "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", task.GatedSHA)
				runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "status", "t1")
			}
			command := exec.Command(fixture.binary, "down")
			command.Dir, command.Env = fixture.repo, fixture.env
			output, err := command.CombinedOutput()
			if err == nil || !strings.Contains(string(output), "t1 "+test.want) || !strings.Contains(string(output), "Run `posse up` and ask the Lead to finish or close them") {
				t.Fatalf("down did not explain the finished Task and next step: err=%v output=%s", err, output)
			}
		})
	}
}
