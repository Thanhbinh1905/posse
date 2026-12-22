//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// TestDoneChangesFreeSlotsAndReopenForMessages covers #1957: Changes that wait
// for their merge hold no Worker slot, and a message brings back a Worker whose
// pane the User closed.
func TestDoneChangesFreeSlotsAndReopenForMessages(t *testing.T) {
	t.Parallel()
	f := newPRLifecycleFixtureWithOptions(t, true, false, true, "")
	defer f.db.Close()
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "max_workers", "1")
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), f.env...)}
	brief := filepath.Join(f.root, "change.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Waits for review\ndone_when: committed change exists\n---\nCommit a change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pass := func(condition func() bool) bool {
		return waitForWatchPasses(t, f.binary, f.repo, f.leadEnv, 20, condition)
	}
	paneOpen := func(task store.Task) bool {
		t.Helper()
		snapshot, err := client.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		_, open := findPane(snapshot, task.PaneID, task.ContainmentMarker)
		return open
	}
	closePane := func(taskID string) {
		t.Helper()
		if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": f.mustTask(t, taskID).PaneID}); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(taskID string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.root, "signal-gates", taskID), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.waitTaskState(t, taskID, stateDone)
	}

	first := f.startAndComplete(t, brief, "t1")
	// t2 and t3 run while the done panes are open, t4 and t5 after they closed.
	for _, ids := range [][2]string{{"t2", "t3"}, {"t4", "t5"}} {
		f.runStartWithStoreBusyRetry(t, brief, "started-"+ids[0])
		runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "queued-"+ids[1], "--queue")
		runWatchPass(t, f.binary, f.repo, f.leadEnv)
		if task := f.mustTask(t, ids[1]); task.State != store.StateQueued {
			t.Fatalf("%s started beside the working %s: %s", ids[1], ids[0], task.State)
		}
		finish(ids[0])
		if !pass(func() bool { return f.mustTask(t, ids[1]).Launches == 1 }) {
			t.Fatalf("queued %s did not start after %s was done", ids[1], ids[0])
		}
		finish(ids[1])
		if ids[0] == "t2" {
			for _, id := range []string{"t1", "t2", "t3"} {
				if !paneOpen(f.mustTask(t, id)) {
					t.Fatalf("Posse closed the pane of done %s", id)
				}
				closePane(id)
			}
		}
	}
	if task := f.mustTask(t, "t1"); paneOpen(task) || task.Launches != 1 || !task.Done() {
		t.Fatalf("closed done Change reopened without a message: %#v", task)
	}

	input, arguments := filepath.Join(f.root, "reopened-input.log"), filepath.Join(f.root, "reopened-args.log")
	agent := `#!/bin/sh
turn() {
  herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state "$1" >/dev/null 2>&1
  "$POSSE_E2E_POSSE_BIN" _event claude "$2" '{}' >/dev/null 2>&1
}
printf '%s\n' "$*" >> '` + arguments + `'
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null 2>&1
while IFS= read -r line; do
  turn working UserPromptSubmit
  printf '%s\n' "$line" >> '` + input + `'
  case "$line" in *body:*) "$POSSE_E2E_POSSE_BIN" signal done "Applied" --pr ` + first.PRURL + ` >> "$POSSE_TEST_ROOT/worker-delivery.log" 2>&1 ;; esac
  turn idle Stop
done
`
	if err := os.WriteFile(filepath.Join(f.root, "bin", "claude"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	const session = "11111111-2222-4333-8444-555555555555"
	if _, err := f.db.Exec(`UPDATE tasks SET agent_session=?,agent_session_kind='claude' WHERE id=?`, session, first.ID); err != nil {
		t.Fatal(err)
	}
	reopened := func(launch int, text string) {
		t.Helper()
		if !pass(func() bool {
			task := f.mustTask(t, "t1")
			return task.Launches == launch && task.Done() && strings.Contains(readTestFile(t, input), text)
		}) {
			t.Fatalf("message %q did not reopen the Worker: %#v", text, f.mustTask(t, "t1"))
		}
		runWatchPass(t, f.binary, f.repo, f.leadEnv)
		task, args := f.mustTask(t, "t1"), strings.Split(strings.TrimSpace(readTestFile(t, arguments)), "\n")
		if task.Profile != first.Profile || !paneOpen(task) || len(args) != launch-1 || !strings.Contains(args[len(args)-1], "--resume "+session) {
			t.Fatalf("reopened Worker lost its Profile or conversation: task=%#v args=%q", task, args)
		}
		if got := strings.Count(readTestFile(t, input), text); got != 1 {
			t.Fatalf("Worker received %q %d times:\n%s", text, got, readTestFile(t, input))
		}
		if !strings.Contains(readTestFile(t, input), "Apply it and run `posse signal done` again without asking first") {
			t.Fatalf("done follow-up omitted its instruction to act without asking:\n%s", readTestFile(t, input))
		}
	}
	for _, path := range []string{input, arguments} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "send", "t1", "Rename the helper"); !strings.Contains(output, "worker_reopening") || strings.Contains(output, "posse relaunch") {
		t.Fatalf("send to a closed done Worker = %s", output)
	}
	reopened(2, "Rename the helper")

	closePane("t1")
	f.writeGraphQL(t, "pr1", "OPEN", "FAILURE", "REVIEW_REQUIRED", "MERGEABLE", "", strings.TrimSpace(gitTest(t, f.env, f.remote, "rev-parse", "refs/heads/posse/t1")))
	reopened(3, "Required checks failed on")
}

// TestTeammateMergeClosesDoneChangeWithClosedPane covers the company case of
// #1957: another person squash-merges the GitLab MR days after the done.
func TestTeammateMergeClosesDoneChangeWithClosedPane(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "pr")
	const origin = "https://git.example.com/group/sub/shop.git"
	const mrURL = "https://git.example.com/group/sub/shop/-/merge_requests/"
	gitTest(t, f.env, f.repo, "remote", "set-url", "origin", origin)
	gitTest(t, f.env, f.repo, "config", "url.file://"+f.remote+".insteadOf", origin)
	f.ok(t, f.repo, f.leadEnv, "config", "set", "repositories.shop.forge", "gitlab", "--project", "shop", "--user-approved", "Use GitLab for this test")
	f.ok(t, f.repo, f.env, "config", "set", "max_workers", "2")
	contractWrite(t, filepath.Join(f.root, "bin", "glab"), `#!/bin/sh
set -eu
number=$(printf '%s\n' "$*" | sed -n 's/.*merge_requests\/\([0-9]*\).*/\1/p')
case "$*" in
  *"merge_requests?state=opened"*) printf '[]\n' ;;
  *"/approvals"*) printf '{"approved":false,"approvals_left":1}\n' ;;
  *"merge_requests/"*) cat "$POSSE_TEST_ROOT/mr-$number.json" ;;
  "mr create "*) printf '`+mrURL+`%s\n' "$(printf '%s\n' "$*" | sed -n 's/.*--source-branch posse\/t\([0-9]*\).*/\1/p')" ;;
  *) printf 'unexpected glab invocation: %s\n' "$*" >&2; exit 90 ;;
esac
`, 0o700)
	writeMR := func(number, state, status, head, squash string) {
		t.Helper()
		contractWrite(t, filepath.Join(f.root, "mr-"+number+".json"), `{"web_url":"`+mrURL+number+`","state":"`+state+`","sha":"`+head+`","source_branch":"posse/t`+number+`","target_branch":"main","source_project_id":7,"target_project_id":7,"detailed_merge_status":"`+status+`","squash_commit_sha":"`+squash+`","head_pipeline":{"status":"success"}}`, 0o600)
	}
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.ProjectByName(context.Background(), "shop")
	if err != nil {
		t.Fatal(err)
	}
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), f.env...)}
	var worktree, head string
	for _, number := range []string{"1", "2"} {
		task := f.start(t, "t"+number, "change", "")
		head = f.commit(t, task, "change-"+number+".txt")
		writeMR(number, "opened", "not_approved", head, "")
		f.publish(t, task)
		f.done(t, task, "--pr", mrURL+number)
		if _, err := client.Call(context.Background(), "pane.close", map[string]any{"pane_id": task.Pane}); err != nil {
			t.Fatal(err)
		}
		worktree = task.Worktree
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	f.start(t, "t3", "change", "")

	checkout := filepath.Join(f.root, "teammate")
	gitTest(t, f.env, f.root, "clone", "--branch", "main", f.remote, checkout)
	gitTest(t, f.env, checkout, "merge", "--squash", "origin/posse/t2")
	gitTest(t, f.env, checkout, "commit", "-m", "Squashed by the team lead")
	gitTest(t, f.env, checkout, "push", "origin", "main", ":posse/t2")
	writeMR("2", "merged", "merged", head, strings.TrimSpace(gitTest(t, f.env, checkout, "rev-parse", "HEAD")))
	var task store.Task
	if !waitForWatchPasses(t, f.binary, f.repo, f.leadEnv, 20, func() bool {
		task, err = db.Task(context.Background(), project.ID, "t2")
		return err == nil && task.State == store.StateClosed
	}) {
		t.Fatalf("teammate's merge did not close t2: %#v, %v", task, err)
	}
	if task.CloseReason != store.ClosedMerged || task.Launches != 1 {
		t.Fatalf("t2 reopened or did not close as merged: %#v", task)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("t2 kept its Sandbox: %v", err)
	}
	if branches := gitTest(t, f.env, f.repo, "branch", "--all", "--list", "*posse/t2"); strings.TrimSpace(branches) != "" {
		t.Fatalf("t2 kept its branch: %s", branches)
	}
	notices, err := db.Notices(context.Background(), project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, notice := range notices {
		if notice.TaskID == task.ID {
			kinds = append(kinds, notice.Kind)
		}
	}
	slices.Sort(kinds)
	if want := []string{"pr_merged", "pr_opened", "task_done"}; !slices.Equal(kinds, want) {
		t.Fatalf("Notices of t2 = %v, want %v", kinds, want)
	}
	if decisions, err := db.PendingDecisions(context.Background(), project.ID); err != nil || len(decisions) != 0 {
		t.Fatalf("a Decision still asks the User: %#v, %v", decisions, err)
	}
}
