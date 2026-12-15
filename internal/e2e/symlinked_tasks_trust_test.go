//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/store"
)

// Claude Code checks folder trust for the symlink-resolved working directory.
// With POSSE_HOME/tasks on another disk, a confined Claude Worker in a
// workspace Sandbox must find that path trusted in its per-Task config on
// start and on every relaunch.
func TestSymlinkedTasksClaudeWorkerSkipsTrustDialog(t *testing.T) {
	if _, err := confine.ABI(); err != nil {
		t.Skip(err)
	}
	var disk string
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{emptyFolder: true, prepareFolder: func(folder string, env []string) {
		root := filepath.Dir(folder)
		initRepository(t, filepath.Join(folder, "app"), filepath.Join(root, "origin.git"), env)
		disk = filepath.Join(root, "tasks-disk")
		if err := os.MkdirAll(disk, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(disk, filepath.Join(root, "posse", "tasks")); err != nil {
			t.Fatal(err)
		}
	}})
	agentPath := filepath.Join(f.root, "bin", "claude")
	agent, err := os.ReadFile(agentPath)
	if err != nil {
		t.Fatal(err)
	}
	worker := `case "$(pwd -P)/" in "$POSSE_TEST_ROOT/tasks-disk/"*)
  real=$(pwd -P)
  if ! python3 -c 'import json, os, sys; sys.exit(0 if json.load(open(os.environ["CLAUDE_CONFIG_DIR"] + "/.claude.json")).get("projects", {}).get(sys.argv[1], {}).get("hasTrustDialogAccepted") is True else 1)' "$real"; then
    printf '%s\n' "$real" >> "$TMPDIR/trust-dialogs"
    echo "Accessing workspace: $real. Is this a project you trust?"
    exit 1
  fi
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null 2>&1
  IFS= read -r prompt || exit 0
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1
  while IFS= read -r line; do :; done
  exit 0
  ;;
esac
`
	if err := os.WriteFile(agentPath, []byte(strings.Replace(string(agent), "#!/bin/sh\n", "#!/bin/sh\n"+worker, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	f.env = setEnv(f.env, "POSSE_TEST_CONFINE", "1")
	f.leadEnv = setEnv(f.leadEnv, "POSSE_TEST_CONFINE", "1")
	brief := filepath.Join(f.root, "symlinked-tasks.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Symlinked tasks trust\nrepos: [app]\ndone_when: the Worker starts without the trust dialog\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dialogs := filepath.Join(f.home, "scratch", "shop", "t1", "trust-dialogs")
	output, startErr := runPosseAllowFailure(f, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "symlinked-tasks")
	if shown, err := os.ReadFile(dialogs); err == nil {
		t.Fatalf("start stopped on the trust dialog for %s: %v: %s", strings.TrimSpace(string(shown)), startErr, output)
	}
	if startErr != nil {
		t.Fatalf("start failed: %v: %s", startErr, output)
	}
	f.waitState(t, "t1", store.StateWorking)
	task := f.task(t, "t1")
	resolved := mustEvalSymlinks(t, task.WorktreePath)
	if !strings.HasPrefix(resolved, disk+string(filepath.Separator)) {
		t.Fatalf("Sandbox %s does not resolve into the symlinked tasks directory: %s", task.WorktreePath, resolved)
	}

	// A per-Task config written by an older Posse trusts only the unresolved
	// Sandbox path, and it survives relaunches.
	taskConfig := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "harness-home", "state", "CLAUDE_CONFIG_DIR", ".claude.json")
	data, err := os.ReadFile(taskConfig)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		t.Fatal(err)
	}
	projects, _ := config["projects"].(map[string]any)
	delete(projects, resolved)
	if data, err = json.Marshal(config); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskConfig, data, 0o600); err != nil {
		t.Fatal(err)
	}
	output, relaunchErr := runPosseAllowFailure(f, f.repo, f.leadEnv, "relaunch", "t1")
	if shown, err := os.ReadFile(dialogs); err == nil {
		t.Fatalf("relaunch stopped on the trust dialog for %s: %v: %s", strings.TrimSpace(string(shown)), relaunchErr, output)
	}
	if relaunchErr != nil {
		t.Fatalf("relaunch failed: %v: %s", relaunchErr, output)
	}
	f.waitState(t, "t1", store.StateWorking)
}
