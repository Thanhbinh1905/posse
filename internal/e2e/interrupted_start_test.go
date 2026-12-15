//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestInterruptedStartRelaunchUsesFreshPane(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{prepareFolder: func(repo string, _ []string) {
		root := filepath.Dir(repo)
		shell := filepath.Join(root, "bin", "shell")
		command := "exec /bin/bash --norc"
		if zsh, err := exec.LookPath("zsh"); err == nil {
			command = "exec " + shellQuote(zsh) + " -f"
		}
		if err := os.WriteFile(shell, []byte("#!/bin/sh\n"+command+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := herdr.WriteIsolatedConfigWithShell(root, shell); err != nil {
			t.Fatal(err)
		}
	}})
	brief := filepath.Join(f.root, "interrupted.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Interrupted start\ndone_when: Worker launches\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(f.root, "paused")
	cmd := exec.Command(f.binary, "start", "--brief", brief, "--name", "interrupted")
	cmd.Dir = f.repo
	cmd.Env = setEnv(setEnv(f.leadEnv, "POSSE_INTENT_PAUSE_AT", "start:after:launch.write"), "POSSE_INTENT_PAUSE_FILE", marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if !waitForCondition(20*time.Second, func() bool { _, err := os.Stat(marker); return err == nil }) {
		t.Fatal("start did not reach launch.write")
	}
	old := f.task(t, "t1").PaneID
	ctx := context.Background()
	if _, err := f.client.Call(ctx, "pane.send_input", map[string]any{"pane_id": old, "text": "if true; then", "keys": []string{"enter"}}); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(5*time.Second, func() bool {
		screen, _ := (runtime.SystemProgress{}).ReadPane(ctx, f.client, old, 4)
		return strings.HasSuffix(strings.TrimSpace(screen), ">")
	}) {
		t.Fatal("Worker shell did not enter continuation mode")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := daemon.Stop(ctx, f.home); err != nil {
		t.Fatal(err)
	}
	startFixtureDaemon(t, f.binary, f.repo, f.env)
	f.waitState(t, "t1", store.StateFailed)
	if output, err := runPosseAllowFailure(f, f.repo, f.leadEnv, "relaunch", "t1"); err != nil {
		screen, _ := (runtime.SystemProgress{}).ReadPane(ctx, f.client, f.task(t, "t1").PaneID, 12)
		t.Fatalf("relaunch: %v %s\n%s", err, output, screen)
	}
	f.waitState(t, "t1", store.StateWorking)
	task := f.task(t, "t1")
	snapshot := f.snapshot(t)
	f.assertGone(t, snapshot, old)
	f.assertWorkerTab(t, snapshot, task)
	screen, err := (runtime.SystemProgress{}).ReadPane(ctx, f.client, task.PaneID, 60)
	if err != nil || strings.Contains(screen, "then>") || strings.Contains(screen, "dquote>") {
		t.Fatalf("Worker pane: %v %s", err, screen)
	}
}
