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
