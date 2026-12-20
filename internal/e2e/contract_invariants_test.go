//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestContractI2DiscardPreservesUnmergedWork(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	task := f.start(t, "t1", "change", "")
	head := f.commit(t, task, "unmerged.txt")
	f.done(t, task)
	f.state(t, "t1", "done")
	f.refused(t, f.repo, f.leadEnv, "close", "t1", "--discard")
	if got := f.head(t, task.Worktree, "HEAD"); got != head {
		t.Fatalf("refused discard lost %s", head)
	}
	f.ok(t, f.repo, f.leadEnv, "close", "t1", "--discard", "--quote", "Discard this change but preserve its work")
	f.state(t, "t1", "discarded")
	var bundlePath string
	for path, contents := range f.archivedTaskFiles(t, "t1") {
		if strings.HasPrefix(path, "discard/") && strings.HasSuffix(path, ".bundle") {
			bundlePath = filepath.Join(f.root, "recovered.bundle")
			if err := os.WriteFile(bundlePath, contents, 0o600); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if bundlePath == "" {
		t.Fatal("recoverable discard bundle was not archived")
	}
	recovered := filepath.Join(f.root, "recovered")
	gitTest(t, f.env, f.repo, "clone", f.remote, recovered)
	refs := strings.Fields(gitTest(t, f.env, f.repo, "bundle", "list-heads", bundlePath))
	if len(refs) != 2 || refs[0] != head {
		t.Fatalf("bundle does not advertise %s: %v", head, refs)
	}
	gitTest(t, f.env, recovered, "fetch", bundlePath, refs[1])
	gitTest(t, f.env, recovered, "checkout", "FETCH_HEAD")
	if got := f.head(t, recovered, "HEAD"); got != head {
		t.Fatalf("recovered %s, want %s", got, head)
	}
	if got := readTestFile(t, filepath.Join(recovered, "unmerged.txt")); got != "contract work\n" {
		t.Fatalf("recovered content: %q", got)
	}
}

func TestContractI3ExclusiveSandboxAndLead(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	first := f.start(t, "t1", "change", "")
	second := f.start(t, "t2", "change", "")
	if first.Worktree == second.Worktree {
		t.Fatalf("Tasks share Sandbox %s", first.Worktree)
	}
	f.commit(t, first, "first.txt")
	f.commit(t, second, "second.txt")
	for _, pair := range [][2]string{{first.Worktree, "second.txt"}, {second.Worktree, "first.txt"}} {
		if out, err := gitCommand(f.env, pair[0], "cat-file", "-e", "HEAD:"+pair[1]); err == nil {
			t.Fatalf("cross-Sandbox content: %s", out)
		}
	}
	cmd := exec.Command("herdr", "workspace", "create", "--cwd", f.repo, "--label", "second-lead", "--no-focus")
	cmd.Env = f.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("create isolated second workspace: %v\n%s", err, out)
	}
	var response struct {
		Result workspaceResult `json:"result"`
	}
	if err := json.Unmarshal(out, &response); err != nil {
		t.Fatalf("workspace: %v\n%s", err, out)
	}
	workspace := response.Result
	if workspace.RootPane.PaneID == "" {
		t.Fatalf("workspace has no pane: %s", out)
	}
	env := setEnv(f.callerEnv, "HERDR_PANE_ID", workspace.RootPane.PaneID)
	env = setEnv(env, "HERDR_TAB_ID", workspace.RootPane.TabID)
	env = setEnv(env, "HERDR_WORKSPACE_ID", workspace.Workspace.WorkspaceID)
	f.refused(t, f.repo, env, "up", "--name", "shop", "--yes")
	third := f.start(t, "t3", "change", "")
	if third.Worktree == first.Worktree || third.Worktree == second.Worktree {
		t.Fatalf("third Task reused an occupied Sandbox: %+v", third)
	}
}

func TestContractI4ConfiguredSkillRequired(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	f.ok(t, f.repo, f.env, "config", "set", "skills.change", `["posse-unslop"]`)
	task := f.start(t, "t1", "change", "")
	f.commit(t, task, "skill.txt")
	env := f.workerEnv(t, task)
	if out, err := f.command(t, task.Worktree, env, "signal", "done", "Finished without skill"); err == nil || !strings.Contains(out, "skills_unused") {
		t.Fatalf("done with an unused configured skill was not refused with skills_unused: err=%v\n%s", err, out)
	}
	if task := f.show(t, "t1"); task.Declared == "done" || !strings.Contains(task.DoneRefused, "posse-unslop") {
		t.Fatalf("refused done is not shown with its unused skill: %+v", task)
	}
	if status := f.ok(t, task.Worktree, env, "status"); !strings.Contains(status, "done_refused: posse-unslop") {
		t.Fatalf("posse status does not show the refused done:\n%s", status)
	}
	f.ok(t, task.Worktree, env, "_event", "pi", "tool_call", `{"toolName":"read","input":{"path":"/skills/posse-unslop/SKILL.md"}}`)
	f.done(t, task)
	f.state(t, "t1", "done")
}
