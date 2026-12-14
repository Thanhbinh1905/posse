//go:build e2e

package e2e

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWatchKeepsWatchingAfterRetryableForgeProbeTimeout(t *testing.T) {
	t.Parallel()
	f, probeLog := newRetryableForgeWatchFixture(t)
	defer f.db.Close()
	ctx := context.Background()
	glab := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + probeLog + "\"\ncase \"$1 $2\" in\n  'auth status')\n    count=$(grep -c '^auth status' \"" + probeLog + "\")\n    if [ \"$count\" -eq 1 ]; then exec sleep 3; fi\n    sleep 0.7\n    exit 0 ;;\n  'api --hostname')\n    case \"$*\" in\n      *approvals*) printf '%s\\n' '{\"approved\":false,\"approvals_left\":1}' ;;\n      *) printf '%s\\n' '{\"web_url\":\"https://git.paas.vn/acme/shop/-/merge_requests/17\",\"title\":\"Retry forge probe\",\"state\":\"opened\",\"sha\":\"1111111111111111111111111111111111111111\",\"source_branch\":\"posse/t1\",\"target_branch\":\"main\",\"detailed_merge_status\":\"not_approved\",\"has_conflicts\":false,\"head_pipeline\":{\"status\":\"running\"}}' ;;\n    esac ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(f.root, "bin", "glab"), []byte(glab), 0o700); err != nil {
		t.Fatal(err)
	}
	startFixtureDaemon(t, f.binary, f.repo, f.env)
	if !waitForCondition(8*time.Second, func() bool {
		contents, err := os.ReadFile(probeLog)
		return err == nil && strings.Count(string(contents), "auth status") >= 2
	}) {
		t.Fatal("the daemon did not retry the forge probe on the next pass")
	}
	taskID := retryableWatchTaskID(t, f.db, f.project.ID)
	notices, err := f.db.Notices(ctx, f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "pr_watch_failing" {
			t.Fatalf("one transient forge timeout created a pr_watch_failing Notice: %#v", notices)
		}
	}
	if !waitForCondition(6*time.Second, func() bool {
		state, err := f.db.ProjectWatchState(ctx, f.project.ID)
		return err == nil && state.PRConsecutiveFailures == 0 && prTaskWatchFailureCount(t, f.db, taskID) == 0
	}) {
		t.Fatal("successful forge observation did not reset the failure streak")
	}
	if daemon.Running(f.home) == 0 {
		t.Fatal("the daemon exited after a transient forge timeout")
	}
	notices, err = f.db.Notices(ctx, f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "pr_watch_failing" {
			t.Fatalf("recovered forge probe left a spurious pr_watch_failing Notice: %#v", notices)
		}
	}
}

func TestWatchReportsPersistentForgeProbeFailureAfterThreePolls(t *testing.T) {
	t.Parallel()
	f, probeLog := newRetryableForgeWatchFixture(t)
	defer f.db.Close()
	glab := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"" + probeLog + "\"\ncase \"$1 $2\" in\n  'auth status') exec sleep 3 ;;\n  *) exit 1 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(f.root, "bin", "glab"), []byte(glab), 0o700); err != nil {
		t.Fatal(err)
	}
	startFixtureDaemon(t, f.binary, f.repo, f.env)
	taskID := retryableWatchTaskID(t, f.db, f.project.ID)
	for failure := 1; failure <= 3; failure++ {
		wantCalls := failure
		if !waitForCondition(8*time.Second, func() bool {
			contents, err := os.ReadFile(probeLog)
			return err == nil && strings.Count(string(contents), "auth status") >= wantCalls
		}) {
			t.Fatalf("the daemon did not run forge probe %d", failure)
		}
		if !waitForCondition(6*time.Second, func() bool {
			state, err := f.db.ProjectWatchState(context.Background(), f.project.ID)
			return err == nil && state.PRConsecutiveFailures >= failure
		}) {
			t.Fatalf("Project forge failure streak did not reach %d", failure)
		}
		if failure < 3 {
			notices, err := f.db.Notices(context.Background(), f.project.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			for _, notice := range notices {
				if notice.Kind == "pr_watch_failing" {
					t.Fatalf("failure %d raised a premature pr_watch_failing Notice: %#v", failure, notice)
				}
			}
		}
	}
	if !waitForCondition(3*time.Second, func() bool {
		notices, err := f.db.Notices(context.Background(), f.project.ID, false)
		for _, notice := range notices {
			if err == nil && notice.Kind == "pr_watch_failing" {
				return true
			}
		}
		return false
	}) {
		t.Fatal("the daemon did not raise the persistent forge failure Notice")
	}
	if failures := prTaskWatchFailureCount(t, f.db, taskID); failures != 0 {
		t.Fatalf("host-level forge failure incremented a Task streak: %d", failures)
	}
	state, err := f.db.ProjectWatchState(context.Background(), f.project.ID)
	if err != nil || state.PRConsecutiveFailures != 3 {
		t.Fatalf("Project forge failure streak = %#v, %v; want three", state, err)
	}
}

func retryableWatchTaskID(t *testing.T, db *store.DB, projectID int64) int64 {
	t.Helper()
	var taskID int64
	if err := db.QueryRowContext(context.Background(), `SELECT id FROM tasks WHERE project_id=? AND title='Retry forge probe'`, projectID).Scan(&taskID); err != nil {
		t.Fatal(err)
	}
	return taskID
}

func prTaskWatchFailureCount(t *testing.T, db *store.DB, taskID int64) int {
	t.Helper()
	var failures int
	if err := db.QueryRowContext(context.Background(), `SELECT COALESCE((SELECT consecutive_failures FROM pr_task_watch_failures WHERE task_id=? AND repo=''), 0)`, taskID).Scan(&failures); err != nil {
		t.Fatal(err)
	}
	return failures
}

func newRetryableForgeWatchFixture(t *testing.T) (*prLifecycleFixture, string) {
	t.Helper()
	f := newPRLifecycleFixture(t)
	stopBackgroundWatch(t, f)
	return seedRetryableForgeWatchFixture(t, f)
}

func seedRetryableForgeWatchFixture(t *testing.T, f *prLifecycleFixture) (*prLifecycleFixture, string) {
	t.Helper()
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("[defaults]\ndelivery = \"pr\"\nforge = \"auto\"\npr_poll = \"1ms\"\nauto_teardown = \"never\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, f.repo, "remote", "set-url", "origin", "https://git.paas.vn/acme/shop.git")
	gitTest(t, f.env, f.repo, "config", "url.file://"+f.remote+".insteadOf", "https://git.paas.vn/acme/shop.git")
	taskID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{
		Seq: 1, Type: "change", Title: "Retry forge probe", MergeMode: "pr", Branch: "posse/t1",
		PRURL: "https://git.paas.vn/acme/shop/-/merge_requests/17",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{
		{store.StateSpawning, store.StateWorking, "cli"},
		{store.StateWorking, store.StateFailed, "worker"},
	} {
		if err := f.db.Transition(ctx, taskID, transition.from, transition.to, transition.source, "test"); err != nil {
			t.Fatal(err)
		}
	}
	task, err := f.db.TaskByID(ctx, f.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.RecordPRObservation(ctx, store.PRObservation{
		ProjectID: f.project.ID, TaskID: taskID, PRURL: task.PRURL, HeadSHA: "1111111111111111111111111111111111111111",
		State: "OPEN", Checks: `{"state":"PENDING","failures":[]}`, Review: "REVIEW_REQUIRED", Mergeable: "UNKNOWN", ObservedAt: time.Now().UnixMilli(),
	}, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
	return f, filepath.Join(f.root, "glab-probes.log")
}

// Stop the fixture's independent poll-only Watch when a test needs to isolate
// one command from competing message delivery or Teardown maintenance.
func stopBackgroundWatch(t *testing.T, f *prLifecycleFixture) {
	t.Helper()
	// Mark subsequent commands as the current watch so their normal supervision
	// does not restart the isolated process during this test.
	f.env = setEnv(f.env, "POSSE_WATCH_TOKEN", "e2e-manual-owner")
	f.leadEnv = setEnv(f.leadEnv, "POSSE_WATCH_TOKEN", "e2e-manual-owner")
	stopFixtureBackgroundWatch(t, f.root, f.env, f.db, f.project.ID)
}

func stopFixtureBackgroundWatch(t *testing.T, root string, env []string, db *store.DB, projectID int64) {
	t.Helper()
	_ = herdr.NewWithEnv("herdr", env) // Keep the fixture's Herdr environment isolated.
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(root)) == 1 }) {
		t.Fatalf("initial Watch did not start: %v", watchPIDs(root))
	}
	for _, pid := range watchPIDs(root) {
		// SIGTERM lets active maintenance release its leases and SQLite writes.
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("stop background Watch: %v", err)
		}
	}
	if !waitForCondition(5*time.Second, func() bool { return len(watchPIDs(root)) == 0 }) {
		t.Fatalf("background Watch did not stop: %v", watchPIDs(root))
	}
}

func noticeAckedAt(t *testing.T, db *store.DB, projectID, noticeID int64) int64 {
	t.Helper()
	var ackedAt int64
	if err := db.QueryRowContext(context.Background(), `SELECT COALESCE(acked_at, 0) FROM notices WHERE project_id=? AND id=?`, projectID, noticeID).Scan(&ackedAt); err != nil {
		t.Fatal(err)
	}
	return ackedAt
}
