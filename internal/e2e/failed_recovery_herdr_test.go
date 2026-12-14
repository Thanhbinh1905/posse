//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// Real Herdr starts a real fake-harness process for each attempt. The harness
// remains idle after every prompt, exercising Herdr's actual prompt-wait error.
func TestFailedRecoveryBoundWithRealHerdr(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	agentPath := filepath.Join(f.root, "bin", "claude")
	agent, err := os.ReadFile(agentPath)
	if err != nil {
		t.Fatal(err)
	}
	startsPath := filepath.Join(f.root, "recovery-starts.log")
	script := strings.Replace(string(agent), "#!/bin/sh\n", "#!/bin/sh\ncase \"$PWD/\" in \"$POSSE_E2E_WORKTREES/\"*) printf 'start\\n' >> \"$POSSE_TEST_ROOT/recovery-starts.log\";; esac\n", 1)
	script = strings.Replace(script, "      IFS= read -r prompt || exit 0\n", "      IFS= read -r prompt || exit 0\n    if [ -f \"$POSSE_TEST_ROOT/fail-recovery-prompts\" ]; then\n      while IFS= read -r line; do :; done\n      exit 0\n    fi\n", 1)
	if err := os.WriteFile(agentPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	before := f.start(t, "t1", "Always failing recovery", "always-failing-recovery")
	for _, setting := range [][]string{{"defaults.recovery_attempts", "2"}, {"defaults.recovery_backoff", "10ms"}} {
		runPosse(t, f.binary, f.repo, f.leadEnv, "config", "set", setting[0], setting[1], "--project", "shop")
	}
	if err := os.WriteFile(filepath.Join(f.root, "fail-recovery-prompts"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The restart stopped the Worker; with its agent live the Project would
	// adopt the current generation instead of holding.
	f.exitWorker(t, "t1")
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	// Stale persisted generations reproduce the incident's mismatch without
	// starting any unrelated server or depending on Herdr's restore timing.
	err = db.SetProjectServerStartedAt(context.Background(), f.projectID, "before-restart")
	if err == nil {
		observation := f.task(t, "t1").Observation()
		observation.AgentServerStartedAt = "before-restart"
		err = db.UpdateTaskObservation(context.Background(), before.ID, observation)
	}
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}
	startsBefore, err := os.ReadFile(startsPath)
	if err != nil {
		t.Fatal(err)
	}
	eventEnv := setEnv(f.env, "HERDR_PLUGIN_EVENT_JSON", fmt.Sprintf(`{"event":"pane.agent_status_changed","data":{"pane_id":%q,"agent_status":"working"}}`, f.leadPaneID))
	runPosse(t, f.binary, f.repo, eventEnv, "_event", "herdr", "pane.closed")
	for _, args := range [][]string{{"show", "t1"}, {"ack", "all"}, {"lead"}, {"watch", "--timeout", "10"}} {
		runPosse(t, f.binary, f.repo, f.leadEnv, args...)
	}
	if held, _ := os.ReadFile(startsPath); string(held) != string(startsBefore) || f.task(t, "t1").Launches != before.Launches {
		t.Fatal("plugin events or commands relaunched the Worker before the User restored")
	}
	for i := 0; i < 8; i++ {
		time.Sleep(20 * time.Millisecond)
		runPosse(t, f.binary, f.repo, f.env, "up", "--all")
		runPosse(t, f.binary, f.repo, eventEnv, "_event", "herdr", "pane.closed")
	}
	after := f.task(t, "t1")
	startsAfter, err := os.ReadFile(startsPath)
	if err != nil {
		t.Fatal(err)
	}
	db, err = store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	state, err := db.TaskRecovery(context.Background(), after.ID)
	if err != nil {
		t.Fatal(err)
	}
	var recoveryNotices, interruptedNotices int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='recovery_failed'`, after.ID).Scan(&recoveryNotices); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='worker_interrupted'`, after.ID).Scan(&interruptedNotices); err != nil {
		t.Fatal(err)
	}
	starts := strings.Count(string(startsAfter), "start\n") - strings.Count(string(startsBefore), "start\n")
	if after.Launches != before.Launches+2 || starts != 2 || state.Attempts != 2 || state.Status != "exhausted" || recoveryNotices != 1 || interruptedNotices != 0 || !strings.Contains(state.LastError, "prompt") {
		t.Fatalf("real Herdr failed recovery: launches %d -> %d, process starts=%d state=%#v recovery Notices=%d worker_interrupted Notices=%d", before.Launches, after.Launches, starts, state, recoveryNotices, interruptedNotices)
	}
	t.Logf("real Herdr: configured bound=2, launches=%d, Worker process starts=%d, recovery Notices=%d; last error=%s", after.Launches-before.Launches, starts, recoveryNotices, state.LastError)
}
