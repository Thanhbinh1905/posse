//go:build e2e

package e2e

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/store"
)

// Claude Code checks folder trust for the symlink-resolved working directory,
// here a workspace Sandbox under POSSE_HOME/tasks linked to another disk.
func TestSymlinkedTasksClaudeWorkerSkipsTrustDialog(t *testing.T) {
	if _, err := confine.ABI(); err != nil {
		t.Skip(err)
	}
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{emptyFolder: true, prepareFolder: func(folder string, env []string) {
		root := filepath.Dir(folder)
		initRepository(t, filepath.Join(folder, "app"), filepath.Join(root, "origin.git"), env)
		if err := errors.Join(os.MkdirAll(filepath.Join(root, "tasks-disk"), 0o700), os.Symlink(filepath.Join(root, "tasks-disk"), filepath.Join(root, "posse", "tasks"))); err != nil {
			t.Fatal(err)
		}
	}})
	agentPath := filepath.Join(f.root, "bin", "claude")
	worker := `case "$(pwd -P)/" in "$POSSE_TEST_ROOT/tasks-disk/"*)
  python3 -c 'import json, os, sys; sys.exit(json.load(open(os.environ["CLAUDE_CONFIG_DIR"] + "/.claude.json")).get("projects", {}).get(sys.argv[1], {}).get("hasTrustDialogAccepted") is not True)' "$(pwd -P)" || { pwd -P >> "$TMPDIR/trust-dialogs"; echo 'Is this a project you trust?'; exit 1; } ;;
esac
`
	if err := os.WriteFile(agentPath, []byte(strings.Replace(readTestFile(t, agentPath), "#!/bin/sh\n", "#!/bin/sh\n"+worker, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	f.leadEnv = setEnv(f.leadEnv, "POSSE_TEST_CONFINE", "1")
	brief := filepath.Join(f.root, "symlinked-tasks.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Symlinked tasks trust\nrepos: [app]\ndone_when: the Worker starts without the trust dialog\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	launch := func(args ...string) {
		output, err := runPosseAllowFailure(f, f.repo, f.leadEnv, args...)
		if shown, readErr := os.ReadFile(filepath.Join(f.home, "scratch", "shop", "t1", "trust-dialogs")); readErr == nil || err != nil {
			t.Fatalf("%s stopped on the trust dialog for %q: %v: %s", args[0], shown, err, output)
		}
		f.waitState(t, "t1", store.StateWorking)
	}
	launch("start", "--brief", brief, "--name", "symlinked-tasks")
	resolved := `"` + mustEvalSymlinks(t, f.task(t, "t1").WorktreePath) + `"`
	// A per-Task config from an older Posse lacks the resolved path and survives relaunches.
	taskConfig := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "harness-home", "state", "CLAUDE_CONFIG_DIR", ".claude.json")
	data, err := os.ReadFile(taskConfig)
	if err != nil || !strings.Contains(string(data), resolved) || !strings.HasPrefix(resolved, `"`+filepath.Join(f.root, "tasks-disk")) {
		t.Fatalf("per-Task config does not trust the resolved Sandbox %s: %v: %s", resolved, err, data)
	}
	if err := os.WriteFile(taskConfig, []byte(strings.ReplaceAll(string(data), resolved, `"stale"`)), 0o600); err != nil {
		t.Fatal(err)
	}
	launch("relaunch", "t1")
}
