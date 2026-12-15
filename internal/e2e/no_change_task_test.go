//go:build e2e && linux

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	posseruntime "github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

func runPosseExpectingFailure(t *testing.T, f *workerTabsFixture, dir string, env []string, want string, args ...string) {
	t.Helper()
	command := exec.Command(f.binary, args...)
	command.Dir, command.Env = dir, env
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), want) {
		t.Fatalf("posse %v: want failure containing %q, got err=%v output=%s", args, want, err, output)
	}
}

func workerSignalEnv(f *workerTabsFixture, task store.Task) []string {
	env := setEnv(setEnv(f.env, "HERDR_ENV", "1"), "HERDR_PANE_ID", task.PaneID)
	return env
}

// TestNoChangeTaskFinishesAndTearsDownWithoutDiscard covers a Change Task whose
// correct outcome is "already satisfied": the Worker finishes with evidence and
// the Lead tears it down without a User-approved discard.
func TestNoChangeTaskFinishesAndTearsDownWithoutDiscard(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	if err := os.WriteFile(filepath.Join(f.root, "quiet-agent"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	task := f.start(t, "t1", "Already satisfied", "already-satisfied")
	workerEnv := workerSignalEnv(f, task)

	runPosseExpectingFailure(t, f, task.WorktreePath, workerEnv, "--no-change", "signal", "done", "Already fixed on main")
	runPosse(t, f.binary, task.WorktreePath, workerEnv, "signal", "done", "--no-change", "Focused test passes on main: go test ./... -> ok")
	if done := f.task(t, "t1"); done.State != store.StateDone {
		t.Fatalf("no-change done Signal left Task in %s", done.State)
	}
	late := filepath.Join(task.WorktreePath, "late.txt")
	if err := os.WriteFile(late, []byte("late edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosseExpectingFailure(t, f, f.repo, f.leadEnv, "teardown_refused", "teardown", "t1")
	if err := os.Remove(late); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	intentPID := os.Getpid()
	if err := db.StartAction(t.Context(), f.projectID, task.ID, "teardown", "panes.close", `{}`, intentPID); err != nil {
		t.Fatal(err)
	}
	if _, err := posseruntime.ReconcileSnapshot(t.Context(), db, f.projectID, herdr.Snapshot{}, time.Now()); err != nil {
		t.Fatal(err)
	}
	notices, err := db.Notices(t.Context(), f.projectID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.TaskID == task.ID && notice.Kind == "worker_exited" {
			t.Fatalf("deliberate teardown raised worker_exited Notice: %#v", notice)
		}
	}
	intent, err := db.ActionByTask(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.FinishAction(t.Context(), intent.ID, intentPID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1")
	if !strings.Contains(output, "torn-down") {
		t.Fatalf("teardown without --discard did not tear down the no-change Task: %s", output)
	}
	if torn := f.task(t, "t1"); torn.State != store.StateTornDown {
		t.Fatalf("teardown left Task in %s", torn.State)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "list")
	db, err = store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project := f.project(t)
	notices, err = db.Notices(t.Context(), project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.TaskID == task.ID && notice.Kind == "worker_exited" {
			t.Fatalf("deliberate teardown raised worker_exited Notice: %#v", notice)
		}
	}
	decisions, err := db.Decisions(t.Context(), project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, decision := range decisions {
		if decision.TaskID == task.ID && decision.Kind == "worker_exited" {
			t.Fatalf("deliberate teardown raised worker_exited Decision: %#v", decision)
		}
	}
	if out, err := exec.Command("git", "-C", f.repo, "show-ref", "--verify", "refs/heads/"+task.Branch).CombinedOutput(); err == nil {
		t.Fatalf("empty Task branch survived teardown: %s", out)
	}
}

// TestTeardownStillRefusesUnapprovedUnmergedWork keeps the safety rule: commits
// beyond base or a dirty Sandbox still need a User-approved discard.
func TestTeardownStillRefusesUnapprovedUnmergedWork(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"committed", "dirty", "untracked"} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerTabsFixture(t)
			task := f.start(t, "t1", "Has work", "has-work")
			workerEnv := workerSignalEnv(f, task)
			file := filepath.Join(task.WorktreePath, "work.txt")
			switch name {
			case "committed":
				if err := os.WriteFile(file, []byte("work\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				gitTest(t, f.env, task.WorktreePath, "add", "work.txt")
				gitTest(t, f.env, task.WorktreePath, "commit", "-m", "work")
				runPosseExpectingFailure(t, f, task.WorktreePath, workerEnv, "signal_invalid", "signal", "done", "--no-change", "claims no change")
				command := exec.Command(f.binary, "signal", "done", "Work complete")
				command.Dir, command.Env = task.WorktreePath, workerEnv
				if out, err := command.CombinedOutput(); err != nil || strings.Contains(string(out), "--no-change") {
					t.Fatalf("committed work must keep commit guidance: err=%v output=%s", err, out)
				}
			case "dirty":
				if err := os.WriteFile(filepath.Join(task.WorktreePath, "README.md"), []byte("edited\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runPosseExpectingFailure(t, f, task.WorktreePath, workerEnv, "signal_invalid", "signal", "done", "--no-change", "claims no change")
				command := exec.Command(f.binary, "signal", "done", "Dirty")
				command.Dir, command.Env = task.WorktreePath, workerEnv
				if out, err := command.CombinedOutput(); err == nil || strings.Contains(string(out), "posse signal done <note> --no-change") {
					t.Fatalf("dirty worktree must keep commit guidance: err=%v output=%s", err, out)
				}
			case "untracked":
				if err := os.WriteFile(file, []byte("work\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				runPosseExpectingFailure(t, f, task.WorktreePath, workerEnv, "signal_invalid", "signal", "done", "--no-change", "claims no change")
			}
			runPosseExpectingFailure(t, f, f.repo, f.leadEnv, "teardown_refused", "teardown", "t1")
			if current := f.task(t, "t1"); current.State == store.StateTornDown {
				t.Fatalf("teardown without approval tore down a Task with unmerged work")
			}
			f.assertAlive(t, f.snapshot(t), task.PaneID)
		})
	}
}

// TestNoChangeDoneTaskDirectsMergeToTeardown covers both delivery modes: Merge
// has nothing to deliver for a no-change Task, so it points to teardown instead
// of failing while building a pull request.
func TestNoChangeDoneTaskDirectsMergeToTeardown(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"pr", "local"} {
		t.Run(mode, func(t *testing.T) {
			f := newWorkerTabsFixture(t)
			brief := filepath.Join(f.root, "no-change-"+mode+".md")
			contents := "---\ntype: change\ntitle: Already satisfied\ndone_when: the test tears it down\ndelivery: " + mode + "\n---\nWait.\n"
			if err := os.WriteFile(brief, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "no-change-"+mode, "--user-approved", "test selects the delivery mode")
			f.waitState(t, "t1", store.StateWorking)
			task := f.task(t, "t1")
			runPosse(t, f.binary, task.WorktreePath, workerSignalEnv(f, task), "signal", "done", "--no-change", "Already fixed on main")
			if done := f.task(t, "t1"); done.State != store.StateDone {
				t.Fatalf("no-change done Signal left Task in %s", done.State)
			}
			if show := runPosse(t, f.binary, f.repo, f.leadEnv, "show", "t1"); strings.Contains(show, "posse merge t1") || !strings.Contains(show, "posse teardown t1") {
				t.Fatalf("show must direct a no-change Task to teardown: %s", show)
			}
			runPosseExpectingFailure(t, f, f.repo, f.leadEnv, "posse teardown t1", "merge", "t1", "--execute", "--user-approved", "test")
			if out := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1"); !strings.Contains(out, "torn-down") {
				t.Fatalf("teardown did not finish the no-change Task: %s", out)
			}
		})
	}
}
