//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/daemon"
)

func TestUpStartsDaemonWithRunningLead(t *testing.T) {
	f := newWorkerTabsFixture(t)
	if err := daemon.Stop(context.Background(), f.home); err != nil {
		t.Fatal(err)
	}
	before := f.project(t)
	previousPID := 0
	for range 2 {
		command := exec.Command(f.binary, "up")
		command.Dir, command.Env = f.repo, f.userPaneEnv(f.userBefore)
		output, err := command.CombinedOutput()
		requireFailureCode(t, err != nil, string(output), "lead_exists")
		pid := daemon.Running(f.home)
		t.Logf("posse up: %sdaemon PID: %d", output, pid)
		if pid == 0 {
			t.Fatal("posse up left the daemon stopped while the Lead is running")
		}
		if previousPID != 0 && pid != previousPID {
			t.Fatal("repeated posse up replaced the running daemon")
		}
		previousPID = pid
		after := f.project(t)
		if after.LeadPaneID != before.LeadPaneID || !f.leadRunning(t, "shop") {
			t.Fatal("posse up replaced or stopped the existing Lead")
		}
	}
}

func TestUpdateDevBuildChecksReleaseBeforeDeciding(t *testing.T) {
	root := newFixtureRoot(t, fixturePrefix("update-dev-"))
	env := isolatedE2EEnv(t, root)
	binary := filepath.Join(root, "posse-dev")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir, build.Env = moduleRoot(t), env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, output)
	}
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("delivery = \"pr\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env = setEnv(env, "HTTPS_PROXY", "http://127.0.0.1:1")
	for _, args := range [][]string{{"update"}, {"update", "--version", "v0.37.0"}} {
		code, output := runReleaseCLI(t, binary, root, env, args...)
		t.Logf("posse %s: %s", strings.Join(args, " "), output)
		if code == 0 || !strings.Contains(output, "update_failed") || strings.Contains(output, "a dev build cannot update") || !strings.Contains(output, "api.github.com/repos/Thanhbinh1905/posse/releases") {
			t.Fatalf("dev build did not inspect the release before deciding: exit %d\n%s", code, output)
		}
	}
}
