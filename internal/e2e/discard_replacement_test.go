//go:build e2e

package e2e

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestApprovedWorkingDiscardResumesAfterCrash(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"worker.stop", "panes.close"} {
		for _, phase := range []string{"before", "after"} {
			t.Run(step+"/"+phase, func(t *testing.T) {
				f := newWorkerTabsFixture(t)
				task := f.start(t, "t1", "Cancel crash recovery", "cancel-crash-recovery")
				// Exercise explicit retry without a watch concurrently repairing
				// the same deliberately interrupted intent.
				db, err := store.Open(f.home)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				f.env = setEnv(f.env, "POSSE_WATCH_TOKEN", "e2e-manual-owner")
				f.leadEnv = setEnv(f.leadEnv, "POSSE_WATCH_TOKEN", "e2e-manual-owner")
				stopFixtureBackgroundWatch(t, f.root, f.env, db, f.projectID)
				command := exec.Command(f.binary, "teardown", "t1", "--discard", "--user-approved", "destroy t3 now")
				command.Dir = f.repo
				command.Env = setEnv(f.leadEnv, "POSSE_INTENT_CRASH_AT", "teardown:"+phase+":"+step)
				output, err := command.CombinedOutput()
				if err == nil || !strings.Contains(err.Error(), "exit status 86") {
					t.Fatalf("cancellation missed crash boundary: %v %s", err, output)
				}
				outputText := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1", "--discard", "--user-approved", "destroy t3 now")
				if current := f.task(t, "t1"); legacyState(current) != stateTornDown {
					t.Fatalf("cancellation did not resume: %#v output=%s", current, outputText)
				}
				f.assertGone(t, f.snapshot(t), task.PaneID)
				f.assertAlive(t, f.snapshot(t), f.leadPaneID)
			})
		}
	}
}
