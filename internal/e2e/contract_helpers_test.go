//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	toon "github.com/toon-format/toon-go"
)

type contractFixture struct{ *prLifecycleFixture }

type contractTask struct {
	ID          string `json:"id"`
	State       string `json:"state"`
	Declared    string `json:"declared"`
	CloseReason string `json:"close_reason"`
	DoneRefused string `json:"done_refused"`
	Worktree    string `json:"worktree_path"`
	Pane        string `json:"pane_id"`
	Workspace   string `json:"herdr_workspace_id"`
	Branch      string `json:"branch"`
	PR          string `json:"pr_url"`
}

func newContractFixture(t *testing.T, mode string) *contractFixture {
	t.Helper()
	infrastructure, _ := newPRLifecycleInfrastructure(t, false, false, true, "")
	f := &contractFixture{infrastructure}
	var session struct {
		Role string `json:"role"`
	}
	contractDecode(t, f.ok(t, f.repo, f.leadEnv, "_context"), &session)
	if session.Role != "lead" {
		t.Fatalf("up did not establish the Lead: %+v", session)
	}
	cmd := exec.Command("herdr", "pane", "report-agent", envValue(f.leadEnv, "HERDR_PANE_ID"), "--source", "posse.fake", "--agent", "claude", "--state", "working")
	cmd.Env = f.env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("mark Lead busy: %v\n%s", err, out)
	}
	script := `#!/bin/sh
set -eu
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null
while IFS= read -r line; do
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null
  line=$line env > "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending"
  mv "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID.pending" "$POSSE_TEST_ROOT/env-$HERDR_PANE_ID"
done
`
	contractWrite(t, filepath.Join(f.root, "bin", "claude"), script, 0700)
	if mode == "greenhouse" {
		contractWrite(t, filepath.Join(f.root, "bin", "greenhouse"), "#!/bin/sh\nexit 0\n", 0700)
	}
	for _, setting := range [][2]string{
		{"delivery", mode}, {"max_workers", "8"},
		{"profiles.author.harness", "claude"}, {"profiles.author.model", "model-a"},
		{"profiles.reviewer.harness", "claude"}, {"profiles.reviewer.model", "model-b"},
	} {
		f.ok(t, f.repo, f.env, "config", "set", setting[0], setting[1])
	}
	return f
}

func contractWrite(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func (f *contractFixture) command(t *testing.T, cwd string, env []string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(f.binary, args...)
	var stdout, stderr strings.Builder
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = cwd, env, &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

func (f *contractFixture) ok(t *testing.T, cwd string, env []string, args ...string) string {
	t.Helper()
	out, err := f.command(t, cwd, env, args...)
	if err != nil {
		t.Fatalf("posse %v: %v\n%s", args, err, out)
	}
	return out
}

func (f *contractFixture) refused(t *testing.T, cwd string, env []string, args ...string) {
	t.Helper()
	out, err := f.command(t, cwd, env, args...)
	if err == nil {
		t.Fatalf("posse %v unexpectedly succeeded:\n%s", args, out)
	}
	if _, ok := err.(*exec.ExitError); !ok {
		t.Fatalf("could not execute posse: %v", err)
	}
	t.Logf("refused posse %v:\n%s", args, out)
}

func contractDecode(t *testing.T, out string, dest any) {
	t.Helper()
	value, err := toon.Decode([]byte(strings.TrimSpace(out)))
	if err != nil {
		t.Fatalf("decode CLI output: %v\n%s", err, out)
	}
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, dest); err != nil {
		t.Fatalf("read CLI fields: %v\n%s", err, out)
	}
}

func (f *contractFixture) clientSnapshot(t *testing.T) herdr.Snapshot {
	t.Helper()
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), f.env...)}
	snapshot, err := client.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func (f *contractFixture) show(t *testing.T, id string) contractTask {
	t.Helper()
	var task contractTask
	contractDecode(t, f.ok(t, f.repo, f.leadEnv, "status", id, "--full"), &task)
	return task
}

func (f *contractFixture) start(t *testing.T, id, kind, extra string) contractTask {
	t.Helper()
	path := filepath.Join(f.root, id+".md")
	contractWrite(t, path, fmt.Sprintf("---\ntype: %s\ntitle: Contract %s\ndone_when: observable result exists\n%s---\nExercise the CLI contract.\n", kind, id, extra), 0600)
	profile := "author"
	if kind == "review" {
		profile = "reviewer"
	}
	f.ok(t, f.repo, f.leadEnv, "start", "--brief", path, "--name", "contract-"+id, "--profile", profile)
	task := f.show(t, id)
	if task.Pane == "" || task.Worktree == "" {
		t.Fatalf("missing Worker location: %+v", task)
	}
	f.workerEnv(t, task)
	return task
}

func (f *contractFixture) workerEnv(t *testing.T, task contractTask) []string {
	t.Helper()
	var data []byte
	if !waitForCondition(15*time.Second, func() bool {
		var err error
		data, err = os.ReadFile(filepath.Join(f.root, "env-"+task.Pane))
		return err == nil && len(data) > 0
	}) {
		t.Fatalf("Worker %s never consumed its prompt", task.Pane)
	}
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}

func (f *contractFixture) idle(t *testing.T, task contractTask) {
	t.Helper()
	cmd := exec.Command("herdr", "pane", "report-agent", task.Pane, "--source", "posse.fake", "--agent", "claude", "--state", "idle")
	cmd.Env = f.env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("idle Worker: %v\n%s", err, out)
	}
}

func (f *contractFixture) commit(t *testing.T, task contractTask, name string) string {
	t.Helper()
	contractWrite(t, filepath.Join(task.Worktree, name), "contract work\n", 0600)
	gitTest(t, f.env, task.Worktree, "add", name)
	gitTest(t, f.env, task.Worktree, "commit", "-m", "Add "+name)
	return strings.TrimSpace(gitTest(t, f.env, task.Worktree, "rev-parse", "HEAD"))
}

func (f *contractFixture) done(t *testing.T, task contractTask, args ...string) {
	t.Helper()
	f.ok(t, task.Worktree, f.workerEnv(t, task), append([]string{"signal", "done", "Contract result"}, args...)...)
	f.idle(t, task)
}

func archivedTaskFiles(t *testing.T, home string, taskID int64) map[string][]byte {
	t.Helper()
	db, err := store.OpenReadOnly(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, err := db.TaskFiles(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func (f *contractFixture) archivedTaskFiles(t *testing.T, id string) map[string][]byte {
	t.Helper()
	var taskID int64
	f.withDB(t, func(db *store.DB, project store.Project) {
		task, err := db.Task(context.Background(), project.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		taskID = task.ID
	})
	return archivedTaskFiles(t, f.home, taskID)
}

// state waits until the Task is closed with reason want, or active with the
// current declaration want.
func (f *contractFixture) state(t *testing.T, id, want string) contractTask {
	t.Helper()
	var task contractTask
	if !waitForCondition(15*time.Second, func() bool {
		task = f.show(t, id)
		return task.State == "closed" && task.CloseReason == want || task.State == "active" && task.Declared == want
	}) {
		t.Fatalf("%s: want state %s, got %+v", id, want, task)
	}
	return task
}

func (f *contractFixture) head(t *testing.T, repo, ref string) string {
	t.Helper()
	return strings.TrimSpace(gitTest(t, f.env, repo, "rev-parse", ref))
}

func (f *contractFixture) publish(t *testing.T, task contractTask) {
	t.Helper()
	f.ok(t, task.Worktree, f.workerEnv(t, task), "publish", "Contract change", "--verify", "CLI contract")
}

func (f *contractFixture) gatePR(t *testing.T, id, head string) {
	t.Helper()
	f.ok(t, f.repo, f.leadEnv, "merge", id)
	f.forge(t, "OPEN", head, "")
	f.show(t, id)
}

func (f *contractFixture) forge(t *testing.T, state, head, merged string) {
	t.Helper()
	pull := map[string]any{
		"url":   "https://github.com/acme/shop/pull/17",
		"state": state, "headRefOid": head, "baseRefName": "main", "baseRef": map[string]any{"refUpdateRule": map[string]any{"requiredStatusCheckContexts": []string{}}},
		"mergeable": "MERGEABLE", "reviewDecision": "APPROVED",
		"mergeCommit":       map[string]any{"oid": merged},
		"statusCheckRollup": map[string]any{"state": "SUCCESS", "contexts": map[string]any{"nodes": []any{map[string]any{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS"}}}},
	}
	data, err := json.Marshal(map[string]any{"data": map[string]any{"repo1": map[string]any{"pr1": pull}}})
	if err != nil {
		t.Fatal(err)
	}
	contractWrite(t, f.ghState, string(data), 0600)
}

func (f *contractFixture) landPR(t *testing.T, task contractTask, head string) {
	t.Helper()
	f.ok(t, f.repo, f.leadEnv, "merge", task.ID, "--execute", "--user-approved", "Merge this contract change")
	calls := readTestFile(t, f.ghLog)
	if !strings.Contains(calls, "pr merge") || !strings.Contains(calls, "--match-head-commit "+head) {
		t.Fatalf("forge merge was not pinned to done head %s:\n%s", head, calls)
	}
	// The forge fake records requests; emulate its accepted fast-forward in the bare origin.
	gitTest(t, f.env, f.remote, "update-ref", "refs/heads/main", head)
	f.forge(t, "MERGED", head, head)
	f.state(t, task.ID, "merged")
	if got := f.head(t, f.repo, "main"); got != head {
		t.Fatalf("landed %s, want done head %s", got, head)
	}
}
