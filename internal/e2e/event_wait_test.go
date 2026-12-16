//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func runWatchPass(t *testing.T, binary, cwd string, env []string) string {
	t.Helper()
	ensureFixtureDaemon(t, binary, cwd, env)
	return runPosse(t, binary, cwd, env, "_watch-pass")
}

// waitForWatchPasses runs up to passes Watch passes and reports whether
// condition held after one of them. A pass that serves the request starts
// after it, so the bound counts Watch work instead of wall-clock time.
func waitForWatchPasses(t *testing.T, binary, cwd string, env []string, passes int, condition func() bool) bool {
	t.Helper()
	for range passes {
		if condition() {
			return true
		}
		runWatchPass(t, binary, cwd, env)
	}
	return condition()
}

// eventWaitMargin keeps time to report a failure and clean up the fixture
// before the test binary's own deadline. eventWaitLimit bounds a wait when the
// binary runs with -timeout 0.
const (
	eventWaitMargin = time.Minute
	eventWaitLimit  = 30 * time.Minute
)

// waitForEvent polls condition until it holds. It has no wall-clock budget of
// its own: it gives up when abandoned returns a reason the event can no longer
// happen, such as the process that would cause it having exited, or when the
// test binary's deadline, or eventWaitLimit without one, is near.
func waitForEvent(t *testing.T, condition func() bool, abandoned func() string) (bool, string) {
	t.Helper()
	deadline, bounded := t.Deadline()
	if !bounded {
		deadline = time.Now().Add(eventWaitLimit)
	}
	for {
		if condition() {
			return true, ""
		}
		if abandoned != nil {
			if reason := abandoned(); reason != "" {
				return condition(), reason
			}
		}
		if time.Until(deadline) < eventWaitMargin {
			return condition(), "the wait deadline is near"
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitForTaskState(t *testing.T, db *store.DB, projectID int64, ref string, want store.State) (store.Task, bool, string) {
	t.Helper()
	var task store.Task
	ok, reason := waitForEvent(t, func() bool {
		current, err := db.Task(context.Background(), projectID, ref)
		if err != nil {
			return false
		}
		task = current
		return legacyState(current) == want
	}, func() string { return taskStateUnreachable(ref, task, want) })
	return task, ok, reason
}

func taskStateUnreachable(ref string, task store.Task, want store.State) string {
	if legacyState(task) != want && slices.Contains([]store.State{stateFailed, stateLost, stateStalled, stateTornDown}, legacyState(task)) {
		return fmt.Sprintf("Task %s reached %s", ref, legacyState(task))
	}
	return ""
}
