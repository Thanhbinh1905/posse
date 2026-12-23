//go:build e2e

package e2e

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"regexp"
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
	output := f.ok(t, f.repo, f.leadEnv, "close", "t1", "--discard", "--quote", "Discard this change but preserve its work")
	f.state(t, "t1", "discarded")
	_, quoted, found := strings.Cut(output, "Restore discarded work of shop with `")
	recoveryCommand, _, closed := strings.Cut(quoted, "`")
	bundleName := regexp.MustCompile(`discard/[^']+\.bundle`).FindString(recoveryCommand)
	if !found || !closed || bundleName == "" {
		t.Fatalf("discard output omitted recovery command: %s", output)
	}
	invalid, err := f.command(t, f.repo, f.leadEnv, "status", "t1", "--file", "not-listed.bundle")
	if err == nil || !strings.Contains(invalid, bundleName) {
		t.Fatalf("unlisted saved file refusal = %v, %s; want listed %s", err, invalid, bundleName)
	}
	if status := f.ok(t, f.repo, f.leadEnv, "status", "t1"); !strings.Contains(status, recoveryCommand) {
		t.Fatalf("status must print %q: %s", recoveryCommand, status)
	}
	command := exec.Command("sh", "-c", recoveryCommand)
	command.Dir, command.Env = f.repo, f.leadEnv
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("run printed recovery command: %v\n%s", err, out)
	}
	bundlePath := filepath.Join(f.repo, filepath.Base(bundleName))
	if err := exec.Command("git", "-C", f.repo, "bundle", "verify", bundlePath).Run(); err != nil {
		t.Fatalf("git bundle verify rejected saved output: %v", err)
	}
	if got := f.head(t, f.repo, "refs/heads/posse/t1"); got != head {
		t.Fatalf("recovered %s, want %s", got, head)
	}
	if got := strings.TrimSpace(gitTest(t, f.env, f.repo, "show", "refs/heads/posse/t1:unmerged.txt")); got != "contract work" {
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
	report := exec.Command("herdr", "pane", "report-agent", workspace.RootPane.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "working")
	report.Env = f.env
	if out, err := report.CombinedOutput(); err != nil {
		t.Fatalf("report the second agent: %v\n%s", err, out)
	}
	if setup := f.ok(t, f.repo, env, "up", "--instructions"); !strings.Contains(setup, "state: observer") {
		t.Fatalf("an agent beside the running Lead is not an observer:\n%s", setup)
	}
	f.ok(t, f.repo, env, "status", "t1")
	f.refused(t, f.repo, env, "send", "t1", "An observer must not steer")
	f.refused(t, f.repo, env, "config", "set", "max_workers", "9")
	f.refused(t, f.repo, env, "up", "--instructions", "--replace")
	f.refused(t, f.repo, env, "up", "--replace")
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
