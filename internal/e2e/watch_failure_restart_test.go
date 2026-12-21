//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/daemon"
)

func TestWatchFailureNoticeDeduplicatesAcrossDaemonRestart(t *testing.T) {
	fixture := newPRLifecycleFixtureWithOptions(t, false, false, true, "")
	defer fixture.db.Close()
	taskRoot := filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks")
	if err := os.WriteFile(taskRoot, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	runWatchPass(t, fixture.binary, fixture.repo, fixture.leadEnv)
	if !waitForCondition(5*time.Second, func() bool { return countWatchFailures(t, fixture, "maintenance") == 1 }) {
		t.Fatal("Watch did not raise the first maintenance failure Notice")
	}
	if err := stopFixtureWatchRuntimes(fixture.root); err != nil {
		t.Fatal(err)
	}
	waitForFixtureDaemonStop(t, fixture.home)
	startFixtureDaemon(t, fixture.binary, fixture.repo, fixture.leadEnv)
	runWatchPass(t, fixture.binary, fixture.repo, fixture.leadEnv)
	if got := countWatchFailures(t, fixture, "maintenance"); got != 1 {
		t.Fatalf("unchanged maintenance failure raised %d Notices after daemon restart, want 1", got)
	}
}

func waitForFixtureDaemonStop(t *testing.T, home string) {
	t.Helper()
	if !waitForCondition(10*time.Second, func() bool { return daemon.Running(home) == 0 }) {
		t.Fatalf("fixture daemon still holds its lock in %s (pid %d)", home, daemon.Running(home))
	}
}

func countWatchFailures(t *testing.T, fixture *prLifecycleFixture, phase string) int {
	t.Helper()
	notices, err := fixture.db.Notices(context.Background(), fixture.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "Watch " + phase + " failed (retryable):"
	count := 0
	for _, notice := range notices {
		if notice.Kind == "pr_watch_failing" && strings.HasPrefix(notice.Summary, prefix) {
			count++
		}
	}
	return count
}
