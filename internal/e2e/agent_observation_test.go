//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// posse, posse list and posse show label the agent status that harness hooks
// report beside the stored Task state. The Task state never takes the
// observation.
func TestTaskViewsShowObservedAgentStatusBesideTaskState(t *testing.T) {
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	stopBackgroundWatch(t, fixture)

	fakeAgent := `#!/bin/sh
set -eu
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null 2>&1
case "$PWD/" in
  "$POSSE_E2E_WORKTREES/"*)
    IFS= read -r prompt || exit 0
    herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1
    "$POSSE_E2E_POSSE_BIN" _event claude UserPromptSubmit '{}'
    ;;
esac
while IFS= read -r line; do :; done
`
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "claude"), []byte(fakeAgent), 0o700); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(fixture.root, "research.md")
	if err := os.WriteFile(brief, []byte("---\ntype: research\ntitle: Observed agent\ndone_when: report.md is complete\n---\nWrite a concise Report.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", brief, "--name", "observed-agent"); !strings.Contains(output, "t1") {
		t.Fatalf("start did not return t1: %s", output)
	}
	fixture.waitTaskState(t, "t1", store.StateWorking)
	hookEnv := setEnv(setEnv(fixture.env, "POSSE_PROJECT", fixture.project.Name), "POSSE_TASK", "t1")
	hook := func(event string) {
		runPosse(t, fixture.binary, fixture.repo, hookEnv, "_event", "claude", event, "{}")
	}
	waitStatus := func(status string) {
		t.Helper()
		if !waitForCondition(10*time.Second, func() bool { return fixture.mustTask(t, "t1").AgentStatus == status }) {
			t.Fatalf("t1 agent status = %q, want %q", fixture.mustTask(t, "t1").AgentStatus, status)
		}
	}
	expectEvery := func(step, status string) {
		t.Helper()
		for _, args := range [][]string{nil, {"--full"}, {"list"}, {"show", "t1"}} {
			output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, args...)
			if !strings.Contains(output, "observed-agent") || !strings.Contains(output, "agent: "+status) && !strings.Contains(output, ","+status) {
				t.Errorf("%s: posse %v omitted agent %q:\n%s", step, args, status, output)
			}
		}
		if list := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "list", "--json"); !strings.Contains(list, `"agent":"`+status+`"`) && !strings.Contains(list, `"agent": "`+status+`"`) {
			t.Errorf("%s: posse list --json lacks agent %q: %s", step, status, list)
		}
		if state := fixture.mustTask(t, "t1").State; state != store.StateWorking {
			t.Fatalf("%s: Task state = %s; want working", step, state)
		}
	}

	waitStatus("working")
	expectEvery("working", "working")

	// A turn end is an observation, never the Task's done state.
	hook("Stop")
	waitStatus("idle")
	expectEvery("idle", "idle")

	hook("UserPromptSubmit")
	waitStatus("working")
	expectEvery("resumed", "working")
}
