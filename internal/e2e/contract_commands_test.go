//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
)

func TestContractPiAndCodexLaunchPrompts(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"pi", "codex"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newContractFixture(t, "local")
			f.ok(t, f.repo, f.leadEnv, "config", "set", "profiles.author.harness", kind, "--user-approved", "Use this harness in the contract test")
			argsPath := filepath.Join(f.root, kind+"-args")
			promptPath := filepath.Join(f.root, kind+"-prompt")
			var script string
			if kind == "codex" {
				script = `#!/bin/sh
set -eu
printf '%s\n' "$@" > "$POSSE_TEST_ROOT/codex-args"
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent codex --state idle >/dev/null
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent codex --state working >/dev/null
env > "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending"
mv "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending" "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID"
while IFS= read -r line; do :; done
`
			} else {
				script = `#!/bin/sh
set -eu
printf '%s\n' "$@" > "$POSSE_TEST_ROOT/pi-args"
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent pi --state idle >/dev/null
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$POSSE_TEST_ROOT/pi-prompt"
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent pi --state working >/dev/null
  env > "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending"
  mv "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending" "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID"
done
`
			}
			contractWrite(t, filepath.Join(f.root, "bin", kind), script, 0700)
			task := f.start(t, "t1", "change", "")
			f.workerEnv(t, task)
			if kind == "codex" {
				args := readTestFile(t, argsPath)
				if !strings.Contains(args, "check_for_update_on_startup=false") || !strings.Contains(args, "Read ") || !strings.Contains(args, "launch.md and follow it.") {
					t.Fatalf("Codex launch omitted update suppression or its opening prompt: %s", args)
				}
			} else if prompt := readTestFile(t, promptPath); !strings.Contains(prompt, "launch.md and follow it.") {
				t.Fatalf("Pi did not receive its opening prompt: %s", prompt)
			}
		})
	}
}

func TestContractSendQueueAndInterruptReachWorker(t *testing.T) {
	t.Parallel()
	f := &contractFixture{newPRLifecycleFixtureWithOptions(t, false, false, false, "")}
	f.ok(t, f.repo, f.leadEnv, "config", "set", "profiles.author.harness", "pi", "--user-approved", "Use Pi for the send contract")
	contractWrite(t, filepath.Join(f.root, "bin", "pi"), `#!/usr/bin/env python3
import os
import subprocess
import sys
import termios
import time
import tty

pane = os.environ["HERDR_PANE_ID"]
root = os.environ["POSSE_TEST_ROOT"]
input_log = os.path.join(root, "fake-agent-input.log")
key_log = os.path.join(root, "fake-agent-keys.log")
fd = sys.stdin.fileno()

report = lambda state: subprocess.run(["herdr", "pane", "report-agent", pane, "--source", "posse.fake", "--agent", "pi", "--state", state], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)

report("idle")
open(os.path.join(root, "env-" + pane), "wb").write(subprocess.check_output(["env"]))
old = termios.tcgetattr(fd)
tty.setraw(fd)
line = bytearray()
busy = False
try:
    while value := os.read(fd, 1):
        if value == b"\x1b":
            open(key_log, "a").write("pi:escape\n")
            busy = False; report("idle"); time.sleep(0.2); line.clear()
            continue
        if value in (b"\r", b"\n"):
            text = line.decode("utf-8", errors="replace").strip(); line.clear()
            if text:
                open(input_log, "a").write("pi:" + text + "\n")
                if not busy: busy = True; report("working")
            continue
        line.extend(value)
finally:
    termios.tcsetattr(fd, termios.TCSADRAIN, old)
`, 0700)
	task := f.start(t, "t1", "change", "")
	client := herdr.NewWithEnv("herdr", f.env)
	workspaceID := ""
	if !waitForCondition(10*time.Second, func() bool {
		snapshot, err := client.Snapshot(context.Background())
		if err != nil {
			return false
		}
		for _, pane := range snapshot.Panes {
			if pane.PaneID == task.Pane {
				workspaceID = pane.WorkspaceID
				return pane.AgentStatus == "working"
			}
		}
		return false
	}) {
		t.Fatal("Worker did not become busy after its launch prompt")
	}
	worker := f.workerEnv(t, task)
	f.ok(t, task.Worktree, worker, "signal", "ask", "Apply the Decision answer")
	f.ok(t, f.repo, f.leadEnv, "decide", "1", "Use the new answer")
	if status := f.ok(t, task.Worktree, worker, "status", "t1"); !strings.Contains(status, "Use the new answer") {
		t.Fatalf("Worker status did not print the Decision answer:\n%s", status)
	}
	if done := f.ok(t, task.Worktree, worker, "signal", "done", "Applied the Decision answer"); strings.Contains(done, "instruction_pending") {
		t.Fatalf("done after reading the Decision answer was stale:\n%s", done)
	}
	queued := f.ok(t, f.repo, f.leadEnv, "send", "t1", "Wait until the current turn ends", "--queue")
	if !strings.Contains(queued, "state: queued") || !strings.Contains(queued, "reason: waiting_for_idle") {
		t.Fatalf("queued send did not wait for Worker idle:\n%s", queued)
	}
	if done := f.ok(t, task.Worktree, worker, "signal", "done", "Finished the current turn"); !strings.Contains(done, "instruction_pending") {
		t.Fatalf("done with an unseen queued instruction was not pending:\n%s", done)
	}
	idle := exec.Command("herdr", "pane", "report-agent", task.Pane, "--source", "posse.fake", "--agent", "pi", "--state", "idle")
	idle.Env = f.env
	if output, err := idle.CombinedOutput(); err != nil {
		t.Fatalf("mark Pi idle: %v\n%s", err, output)
	}
	event, err := json.Marshal(map[string]any{"event": "pane_agent_status_changed", "data": map[string]any{
		"pane_id": task.Pane, "workspace_id": workspaceID, "agent_status": "idle", "agent": "pi",
	}})
	if err != nil {
		t.Fatal(err)
	}
	idleEnv := setEnv(f.leadEnv, "HERDR_PLUGIN_EVENT_JSON", string(event))
	f.ok(t, f.repo, idleEnv, "status", "t1")
	inputLog := filepath.Join(f.root, "fake-agent-input.log")
	if !waitForCondition(5*time.Second, func() bool {
		contents, err := os.ReadFile(inputLog)
		return err == nil && strings.Contains(string(contents), "Wait until the current turn ends")
	}) {
		contents, _ := os.ReadFile(inputLog)
		t.Fatalf("queued instruction did not reach the Worker: %s", contents)
	}
	cmd := exec.Command("herdr", "pane", "report-agent", task.Pane, "--source", "posse.fake", "--agent", "pi", "--state", "working")
	cmd.Env = f.env
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mark Worker busy before interrupt: %v\n%s", err, output)
	}
	interrupt := f.ok(t, f.repo, f.leadEnv, "send", "t1", "--interrupt", "Stop and redirect this turn")
	if !strings.Contains(interrupt, "state: delivered") || !strings.Contains(interrupt, "reason: delivered_after_interrupt") {
		t.Fatalf("interrupt did not deliver the redirect:\n%s", interrupt)
	}
	if !waitForCondition(5*time.Second, func() bool {
		contents, err := os.ReadFile(inputLog)
		return err == nil && strings.Contains(string(contents), "Stop and redirect this turn")
	}) {
		contents, _ := os.ReadFile(inputLog)
		t.Fatalf("interrupt redirect did not reach the Worker: %s", contents)
	}
	contents, err := os.ReadFile(inputLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"Wait until the current turn ends", "Stop and redirect this turn"} {
		if count := strings.Count(string(contents), message); count != 1 {
			t.Errorf("Worker received %q %d times, want once: %s", message, count, contents)
		}
	}
	if keys, err := os.ReadFile(filepath.Join(f.root, "fake-agent-keys.log")); err != nil || !strings.Contains(string(keys), "pi:escape") {
		t.Fatalf("interrupt keys = %q, err=%v; want Pi Escape", keys, err)
	}
}

func TestContractWorkspaceLocalMergeLeavesUnchangedMemberUntouched(t *testing.T) {
	t.Parallel()
	fixture, client := newPRLifecycleInfrastructure(t, false, false, true, "")
	f := &contractFixture{fixture}
	workspaceRoot := filepath.Join(fixture.root, "workspace")
	gitTest(t, fixture.env, fixture.remote, "symbolic-ref", "HEAD", "refs/heads/main")
	for _, name := range []string{"shop", "api"} {
		repo := filepath.Join(workspaceRoot, name)
		if err := os.MkdirAll(filepath.Dir(repo), 0700); err != nil {
			t.Fatal(err)
		}
		gitTest(t, fixture.env, fixture.root, "clone", fixture.remote, repo)
	}
	workspace, err := createWorkspace(client, workspaceRoot)
	if err != nil {
		t.Fatalf("create isolated workspace: %v", err)
	}
	leadEnv := setEnv(fixture.callerEnv, "HERDR_PANE_ID", workspace.RootPane.PaneID)
	leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", workspace.Workspace.WorkspaceID)
	leadEnv = setEnv(leadEnv, "HERDR_TAB_ID", workspace.RootPane.TabID)
	if _, err := client.Run(context.Background(), "integration", "install", "claude"); err != nil {
		t.Fatalf("install Claude integration: %v", err)
	}
	command := exec.Command(fixture.binary, "up", "--name", "workspace", "--yes")
	command.Dir, command.Env = workspaceRoot, leadEnv
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("posse up workspace: %v\n%s", err, output)
	}
	stopLeadFinalizers(t, fixture.root, fixture.binary)
	fixture.leadEnv = leadEnv
	fixture.leadEnv = setEnv(fixture.leadEnv, "HERDR_PANE_ID", workspace.RootPane.PaneID)
	fixture.leadEnv = setEnv(fixture.leadEnv, "HERDR_WORKSPACE_ID", workspace.Workspace.WorkspaceID)
	fixture.repo = workspaceRoot
	f.ok(t, workspaceRoot, fixture.leadEnv, "config", "set", "delivery", "local")
	f.ok(t, workspaceRoot, fixture.leadEnv, "config", "set", "max_workers", "2")
	f.ok(t, workspaceRoot, fixture.leadEnv, "config", "set", "profiles.author.harness", "claude", "--user-approved", "Use Claude for this contract Worker")
	contractWrite(t, filepath.Join(fixture.root, "bin", "claude"), `#!/bin/sh
set -eu
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null
while IFS= read -r line; do
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null
  env > "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending"
  mv "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending" "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID"
done
`, 0700)
	brief := filepath.Join(fixture.root, "workspace-change.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: Workspace contract\ndone_when: one member is merged\nrepos: [shop, api]\n---\nChange one workspace member.\n", 0600)
	f.ok(t, workspaceRoot, fixture.leadEnv, "start", "--brief", brief, "--name", "contract-workspace", "--profile", "author")
	var task contractTask
	contractDecode(t, f.ok(t, workspaceRoot, fixture.leadEnv, "status", "t1", "--full"), &task)
	workerEnv := f.workerEnv(t, task)
	shopWorktree := filepath.Join(task.Worktree, "shop")
	apiWorktree := filepath.Join(task.Worktree, "api")
	if _, err := os.Stat(filepath.Join(shopWorktree, ".git")); err != nil {
		t.Fatalf("shop member worktree missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(apiWorktree, ".git")); err != nil {
		t.Fatalf("api member worktree missing: %v", err)
	}
	contractWrite(t, filepath.Join(shopWorktree, "workspace.txt"), "merged shop member\n", 0600)
	gitTest(t, fixture.env, shopWorktree, "add", "workspace.txt")
	gitTest(t, fixture.env, shopWorktree, "commit", "-m", "Change shop member")
	f.ok(t, task.Worktree, workerEnv, "signal", "done", "Changed shop only")
	f.idle(t, task)
	f.ok(t, workspaceRoot, fixture.leadEnv, "merge", "t1")
	f.ok(t, workspaceRoot, fixture.leadEnv, "merge", "t1", "--execute", "--user-approved", "Merge the changed workspace member")
	f.state(t, "t1", "merged")
	if got := readTestFile(t, filepath.Join(workspaceRoot, "shop", "workspace.txt")); got != "merged shop member\n" {
		t.Fatalf("changed member content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(workspaceRoot, "api", "workspace.txt")); !os.IsNotExist(err) {
		t.Fatalf("unchanged member was modified: %v", err)
	}
}

func TestContractWorkspacePRSettlementClosesAfterAllMemberPRsMerge(t *testing.T) {
	t.Parallel()
	fixture, client := newPRLifecycleInfrastructure(t, false, false, true, "")
	f := &contractFixture{fixture}
	workspaceRoot := filepath.Join(fixture.root, "workspace")
	gitTest(t, fixture.env, fixture.remote, "symbolic-ref", "HEAD", "refs/heads/main")
	for _, name := range []string{"shop", "api"} {
		remote := filepath.Join(fixture.root, name+"-origin.git")
		gitTest(t, fixture.env, fixture.root, "clone", "--bare", fixture.remote, remote)
		repo := filepath.Join(workspaceRoot, name)
		if err := os.MkdirAll(filepath.Dir(repo), 0700); err != nil {
			t.Fatal(err)
		}
		gitTest(t, fixture.env, fixture.root, "clone", fixture.remote, repo)
		origin := "https://github.com/acme/" + name + ".git"
		gitTest(t, fixture.env, repo, "remote", "set-url", "origin", origin)
		gitTest(t, fixture.env, repo, "config", "url.file://"+remote+".insteadOf", origin)
	}
	workspace, err := createWorkspace(client, workspaceRoot)
	if err != nil {
		t.Fatalf("create isolated workspace: %v", err)
	}
	leadEnv := setEnv(fixture.callerEnv, "HERDR_PANE_ID", workspace.RootPane.PaneID)
	leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", workspace.Workspace.WorkspaceID)
	leadEnv = setEnv(leadEnv, "HERDR_TAB_ID", workspace.RootPane.TabID)
	if _, err := client.Run(context.Background(), "integration", "install", "claude"); err != nil {
		t.Fatalf("install Claude integration: %v", err)
	}
	command := exec.Command(fixture.binary, "up", "--name", "workspace", "--yes")
	command.Dir, command.Env = workspaceRoot, leadEnv
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("posse up workspace: %v\n%s", err, output)
	}
	stopLeadFinalizers(t, fixture.root, fixture.binary)
	fixture.leadEnv = leadEnv
	fixture.repo = workspaceRoot
	f.ok(t, workspaceRoot, leadEnv, "config", "set", "max_workers", "2")
	f.ok(t, workspaceRoot, leadEnv, "config", "set", "profiles.author.harness", "claude", "--user-approved", "Use Claude for this workspace PR contract")
	contractWrite(t, filepath.Join(fixture.root, "bin", "claude"), `#!/bin/sh
set -eu
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null
while IFS= read -r line; do
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null
  env > "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending"
  mv "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending" "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID"
done
`, 0700)
	contractWrite(t, filepath.Join(fixture.root, "bin", "gh"), `#!/bin/sh
set -eu
origin=$(git config --get remote.origin.url)
case "$origin" in
  *"/shop.git") name=shop ;;
  *"/api.git") name=api ;;
  *) printf 'unexpected test origin: %s\n' "$origin" >&2; exit 90 ;;
esac
case "$1 $2" in
  "pr list") printf '[]\n' ;;
  "pr create") printf 'https://github.com/acme/%s/pull/17\n' "$name" ;;
  "api graphql") cat "$POSSE_TEST_ROOT/gh-$name-state.json" ;;
  *) printf 'unexpected fake gh command: %s\n' "$*" >&2; exit 90 ;;
esac
`, 0700)
	brief := filepath.Join(fixture.root, "workspace-pr-change.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: Workspace PR contract\ndone_when: every member PR is merged\nrepos: [shop, api]\n---\nChange both workspace members.\n", 0600)
	f.ok(t, workspaceRoot, leadEnv, "start", "--brief", brief, "--name", "contract-workspace-pr", "--profile", "author")
	task := f.show(t, "t1")
	workerEnv := f.workerEnv(t, task)
	heads := map[string]string{}
	for _, name := range []string{"shop", "api"} {
		repo := filepath.Join(task.Worktree, name)
		contractWrite(t, filepath.Join(repo, "workspace.txt"), name+" member change\n", 0600)
		gitTest(t, fixture.env, repo, "add", "workspace.txt")
		gitTest(t, fixture.env, repo, "commit", "-m", "Change "+name+" member")
		head := strings.TrimSpace(gitTest(t, fixture.env, repo, "rev-parse", "HEAD"))
		heads[name] = head
		published := f.ok(t, task.Worktree, workerEnv, "publish", "--repo", name, "Workspace member change")
		if wantURL := "https://github.com/acme/" + name + "/pull/17"; !strings.Contains(published, wantURL) {
			t.Fatalf("publish %s returned no member PR URL %s:\n%s", name, wantURL, published)
		}
	}
	writeForgeState := func(name, state string) {
		pull := map[string]any{
			"url": "https://github.com/acme/" + name + "/pull/17", "state": state,
			"headRefOid": heads[name], "baseRefName": "main", "mergeable": "MERGEABLE",
			"reviewDecision": "APPROVED", "mergeCommit": map[string]any{"oid": heads[name]},
			"statusCheckRollup": map[string]any{"state": "SUCCESS", "contexts": map[string]any{"nodes": []any{}}},
		}
		data, err := json.Marshal(map[string]any{"data": map[string]any{"repo1": map[string]any{"pr1": pull}}})
		if err != nil {
			t.Fatal(err)
		}
		contractWrite(t, filepath.Join(fixture.root, "gh-"+name+"-state.json"), string(data), 0600)
	}
	writeForgeState("shop", "OPEN")
	writeForgeState("api", "OPEN")
	f.done(t, task)
	writeForgeState("shop", "MERGED")
	f.ok(t, workspaceRoot, leadEnv, "status", "t1")
	partiallyMerged := f.show(t, "t1")
	if partiallyMerged.State == "closed" || partiallyMerged.CloseReason == "merged" {
		t.Fatalf("workspace Task closed after only shop PR merged: %+v", partiallyMerged)
	}
	writeForgeState("api", "MERGED")
	f.ok(t, workspaceRoot, leadEnv, "status", "t1")
	f.state(t, "t1", "merged")
}

func TestContractGitLabPublishAndGate(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "pr")
	const origin = "https://git.example.com/group/sub/shop.git"
	gitTest(t, f.env, f.repo, "remote", "set-url", "origin", origin)
	gitTest(t, f.env, f.repo, "config", "url.file://"+f.remote+".insteadOf", origin)
	f.ok(t, f.repo, f.leadEnv, "config", "set", "repositories.shop.forge", "gitlab", "--project", "shop", "--user-approved", "Use GitLab for this test")

	mrPath := filepath.Join(f.root, "gitlab-mr.json")
	approvalsPath := filepath.Join(f.root, "gitlab-approvals.json")
	f.env = setEnv(setEnv(f.env, "POSSE_TEST_GLAB_MR", mrPath), "POSSE_TEST_GLAB_APPROVALS", approvalsPath)
	f.leadEnv = setEnv(setEnv(f.leadEnv, "POSSE_TEST_GLAB_MR", mrPath), "POSSE_TEST_GLAB_APPROVALS", approvalsPath)
	glab := `#!/bin/sh
set -eu
case "$*" in
  *"merge_requests?state=opened"*) printf '[]\n' ;;
  *"merge_requests/17/approvals"*) cat "$POSSE_TEST_GLAB_APPROVALS" ;;
  *"merge_requests/17"*) cat "$POSSE_TEST_GLAB_MR" ;;
  "mr create "*) printf '%s\n' 'https://git.example.com/group/sub/shop/-/merge_requests/17' ;;
  *) printf 'unexpected glab invocation: %s\n' "$*" >&2; exit 90 ;;
esac
`
	contractWrite(t, filepath.Join(f.root, "bin", "glab"), glab, 0700)
	contractWrite(t, approvalsPath, `{"approved":true,"approvals_left":0}`, 0600)

	task := f.start(t, "t1", "change", "")
	head := f.commit(t, task, "gitlab.txt")
	mr, err := json.Marshal(map[string]any{
		"web_url": "https://git.example.com/group/sub/shop/-/merge_requests/17",
		"state":   "opened", "sha": head, "source_branch": task.Branch,
		"target_branch": "main", "source_project_id": 7, "target_project_id": 7,
		"detailed_merge_status": "mergeable", "head_pipeline": map[string]any{"status": "success"},
	})
	if err != nil {
		t.Fatal(err)
	}
	contractWrite(t, mrPath, string(mr), 0600)
	f.publish(t, task)
	mrURL := "https://git.example.com/group/sub/shop/-/merge_requests/17"
	f.done(t, task, "--pr", mrURL)
	f.state(t, "t1", "done")
	if out := f.ok(t, f.repo, f.leadEnv, "merge", "t1"); !strings.Contains(out, "merging") {
		t.Fatalf("GitLab Merge Request did not reach the gate:\n%s", out)
	}
	if got := f.show(t, "t1").PR; got != mrURL {
		t.Fatalf("recorded GitLab Merge Request URL %q, want %q", got, mrURL)
	}
	mergedSHA := strings.Repeat("c", 40)
	mergedMR, err := json.Marshal(map[string]any{
		"web_url": mrURL, "state": "merged", "sha": head, "source_branch": task.Branch,
		"target_branch": "main", "source_project_id": 7, "target_project_id": 7,
		"detailed_merge_status": "mergeable", "merge_commit_sha": mergedSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	contractWrite(t, mrPath, string(mergedMR), 0600)
	f.ok(t, f.repo, f.leadEnv, "status", "t1")
	f.state(t, "t1", "merged")
}
