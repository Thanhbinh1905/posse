//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// Reproduce #595: a Herdr restart left done and merging Tasks without Worker
// panes. posse send queued follow-ups that nothing delivered, and posse
// relaunch refused both states.
func TestCompletedTaskWithoutPaneRelaunchesAndReceivesQueuedMessage(t *testing.T) {
	t.Parallel()
	for _, state := range []store.State{stateDone, stateMerging} {
		t.Run(string(state), func(t *testing.T) {
			fixture := newPRLifecycleFixtureWithManualWatchOwner(t)
			defer fixture.db.Close()
			brief := filepath.Join(fixture.root, "change.md")
			if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR lifecycle change\ndone_when: committed change exists\n---\nMake a change.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			completed := fixture.startAndComplete(t, brief, "t1")
			fixture.writeGraphQL(t, "pr1", "OPEN", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", strings.TrimSpace(gitTest(t, fixture.env, fixture.remote, "rev-parse", completed.Branch)))
			if state == stateMerging {
				runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "merge", "t1")
			}
			before := fixture.mustTask(t, "t1")
			if legacyState(before) != state {
				t.Fatalf("t1 state = %s, want %s", before.State, state)
			}

			// The relaunched Worker reads its prompt without changing the
			// repository and declares done again, as relaunch.md asks. Each Lead
			// instruction gets a fresh done Signal.
			relaunched := `#!/bin/sh
set -eu
report() { herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state "$1" >/dev/null 2>&1; }
log="$POSSE_TEST_ROOT/relaunched-worker.log"
report idle
IFS= read -r prompt || exit 0
report working
printf '%s\n' "$prompt" >> "$log"
"$POSSE_E2E_POSSE_BIN" signal done "Work is still complete" --pr https://github.com/acme/shop/pull/17 >> "$log" 2>&1
report idle
: > "$POSSE_TEST_ROOT/relaunch-turn-ended-$(git rev-parse HEAD)"
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$log"
  case "$line" in *'Lead -> Worker '*) lead_message=seen ;; *) lead_message= ;; esac
  [ -n "$lead_message" ] || continue
  report working
  IFS= read -r body || body=
  printf '%s\n' "$body" >> "$log"
  "$POSSE_E2E_POSSE_BIN" publish "Follow-up applied" >> "$log" 2>&1
  "$POSSE_E2E_POSSE_BIN" signal done "Follow-up applied" --pr https://github.com/acme/shop/pull/17 >> "$log" 2>&1
  report idle
done
`
			if err := os.WriteFile(filepath.Join(fixture.root, "bin", "claude"), []byte(relaunched), 0o700); err != nil {
				t.Fatal(err)
			}
			client := herdr.NewWithEnv("herdr", fixture.env)
			killPane := func(paneID string) {
				t.Helper()
				if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": paneID}); err != nil {
					t.Fatal(err)
				}
				if !waitForCondition(10*time.Second, func() bool {
					snapshot, err := client.Snapshot(context.Background())
					if err != nil {
						return false
					}
					for _, pane := range snapshot.Panes {
						if pane.PaneID == paneID {
							return false
						}
					}
					return true
				}) {
					t.Fatalf("Worker pane %s did not close", paneID)
				}
			}
			relaunch := func() string {
				t.Helper()
				output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "relaunch", "t1")
				if !strings.Contains(output, "state: active") {
					t.Fatalf("relaunch did not report the active Task: %s", output)
				}
				return output
			}
			workerLog := func() string {
				log, _ := os.ReadFile(filepath.Join(fixture.root, "relaunched-worker.log"))
				return string(log)
			}

			// A relaunch keeps the gate and Sandbox; the Worker's new done restores the state.
			killPane(before.PaneID)
			relaunch()
			head := strings.TrimSpace(gitTest(t, fixture.env, before.WorktreePath, "rev-parse", "HEAD"))
			if !waitForCondition(15*time.Second, func() bool {
				_, err := os.Stat(filepath.Join(fixture.root, "relaunch-turn-ended-"+head))
				return err == nil
			}) {
				t.Fatalf("relaunched Worker did not finish its prompt turn: %s", workerLog())
			}
			time.Sleep(3 * time.Second)
			runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "status", "t1")
			first := fixture.mustTask(t, "t1")
			if legacyState(first) != state || first.WorktreePath != before.WorktreePath || first.Branch != before.Branch || first.GatedSHA != before.GatedSHA || first.PRURL != before.PRURL || first.Launches != before.Launches+1 || first.PaneID == before.PaneID {
				t.Fatalf("relaunch changed the completed Task: before=%#v after=%#v", before, first)
			}
			if !strings.Contains(workerLog(), "relaunch.md") {
				t.Fatalf("relaunched Worker did not receive the relaunch prompt: %s", workerLog())
			}

			killPane(first.PaneID)
			const followUp = "T595 follow-up queued while the Worker pane was gone"
			sent := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "send", "t1", followUp)
			for _, expected := range []string{"state: queued", "reason: worker_pane_missing", "posse relaunch t1"} {
				if !strings.Contains(sent, expected) {
					t.Fatalf("send to %s Task without a pane omitted %q: %s", state, expected, sent)
				}
			}
			gitTest(t, fixture.env, before.WorktreePath, "commit", "--allow-empty", "-m", "worker follow-up t1")
			nextHead := strings.TrimSpace(gitTest(t, fixture.env, before.WorktreePath, "rev-parse", "HEAD"))
			gitTest(t, fixture.env, before.WorktreePath, "push", "origin", "HEAD:"+before.Branch)

			relaunch()
			if !waitForCondition(20*time.Second, func() bool {
				runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "status", "t1")
				return strings.Contains(workerLog(), followUp)
			}) {
				show := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "status", "t1")
				t.Fatalf("queued follow-up never reached the relaunched Worker: %s\nshow: %s", workerLog(), show)
			}
			var status string
			if !waitForCondition(10*time.Second, func() bool {
				err := fixture.db.QueryRowContext(context.Background(), `SELECT status FROM messages WHERE task_id=? AND body=?`, before.ID, followUp).Scan(&status)
				return err == nil && status == "delivered"
			}) {
				t.Fatalf("follow-up status = %q; want delivered after Worker received it; log: %s", status, workerLog())
			}
			fixture.waitTaskState(t, "t1", stateDone)
			var discontinuities int
			if err := fixture.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='head_discontinuity'`, before.ID).Scan(&discontinuities); err != nil || discontinuities != 0 {
				t.Fatalf("head_discontinuity Notices = %d, %v; log: %s", discontinuities, err, workerLog())
			}
			if state == stateMerging {
				fixture.writeGraphQL(t, "pr1", "OPEN", "PENDING", "REVIEW_REQUIRED", "MERGEABLE", "", nextHead)
				runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "merge", "t1")
				if current := fixture.mustTask(t, "t1"); legacyState(current) != stateMerging || current.GatedSHA != nextHead {
					t.Fatalf("Merge after relaunch gated %q in state %s; want %s merging", current.GatedSHA, current.State, nextHead)
				}
			}
		})
	}
}
