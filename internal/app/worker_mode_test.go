package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"golang.org/x/sys/unix"
)

type workerFixture struct {
	root, repo, home, sandbox string
	project                   store.Project
}

func newWorkerFixture(t *testing.T) workerFixture {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	sandbox := filepath.Join(home, "pool", "shop", "sandbox-1")
	gitTest(t, repo, "worktree", "add", "--detach", sandbox)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Work", State: store.StateSpawning, MergeMode: "local", PaneID: "w2:p1", WorktreePath: sandbox})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id,acquired_at,released_at) VALUES(?,?,?,?,?,0,0)`, project.ID, 1, sandbox, "held", taskID); err != nil {
		t.Fatal(err)
	}
	return workerFixture{root: root, repo: repo, home: home, sandbox: sandbox, project: project}
}

func decodeCLIJSON(t *testing.T, output string) []byte {
	t.Helper()
	value, err := axi.DecodeCLIOutput(output)
	if err != nil {
		t.Fatalf("decode CLI output: %v: %s", err, output)
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		t.Fatalf("encode decoded CLI output: %v", err)
	}
	return bytes.TrimSpace(encoded.Bytes())
}

func normalizeAgentCLIArgs(root *axi.Command, args []string) ([]string, bool, bool) {
	command := root
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		for _, child := range command.Subcommands {
			if child.Name == arg {
				command = child
				break
			}
		}
	}
	if command.HumanOutput || command.MachineJSON {
		return args, false, false
	}
	actualArgs := make([]string, 0, len(args))
	changed := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--json" || strings.HasPrefix(args[i], "--format=") {
			changed = true
			continue
		}
		if args[i] == "--format" {
			changed = true
			i++
			continue
		}
		actualArgs = append(actualArgs, args[i])
	}
	return actualArgs, true, changed
}

func runCLI(t *testing.T, service *Service, args ...string) (int, string) {
	t.Helper()
	var output bytes.Buffer
	cli := service.CLI()
	cli.Out, cli.ErrOut = &output, &output
	actualArgs, agentOnly, changed := normalizeAgentCLIArgs(cli.Root, args)
	code := cli.Run(actualArgs)
	text := output.String()
	if agentOnly && changed {
		text = string(decodeCLIJSON(t, text))
	}
	return code, text
}

func TestWorkerShowFullWorksWithReadOnlyStore(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.sandbox)
	previousProcRoot := procRoot
	procRoot = fakeProc(t, fixture.sandbox, []string{"PI_CODING_AGENT=1", workerHomeEnv + "=" + fixture.home, "HERDR_PANE_ID=w2:p1"})
	t.Cleanup(func() { procRoot = previousProcRoot })

	code, output := runCLI(t, testService(fixture.home, herdr.NewFake()), "show", "t1", "--full")
	if code != 0 || !strings.Contains(output, "launch_identity_history_known:") || !strings.Contains(output, "signals:") {
		t.Fatalf("Worker show --full failed or omitted full Task details: code=%d output=%s", code, output)
	}
}

func TestWorkerCannotRunStateChangingCommandsAgainstItsHome(t *testing.T) {
	fixture := newWorkerFixture(t)
	brief := filepath.Join(fixture.root, "brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: T\ndone_when: d\n---\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	forbidden := [][]string{
		{"start", "--brief", brief},
		{"project", "add", "--name", "stray"},
		{"project", "remove", "shop", "--yes"},
		{"up", "--claude"},
		{"setup", "--check"},
		{"_home", "--set", filepath.Join(fixture.root, "elsewhere")},
		{"config", "set", "defaults.max_workers", "6"},
		{"teardown", "t1"},
		{"accept", "t1"},
		{"list"},
		{},
	}
	for _, caller := range []struct {
		name  string
		setup func(t *testing.T)
	}{
		{"pane", func(t *testing.T) {
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", "w2:p1")
			t.Chdir(fixture.repo)
		}},
		{"marker", func(t *testing.T) {
			t.Setenv(workerHomeEnv, fixture.home)
			t.Chdir(fixture.root)
		}},
		{"sandbox", func(t *testing.T) {
			t.Chdir(filepath.Join(fixture.sandbox))
		}},
	} {
		t.Run(caller.name, func(t *testing.T) {
			caller.setup(t)
			service := testService(fixture.home, herdr.NewFake())
			for _, args := range forbidden {
				if code, output := runCLI(t, service, args...); code == 0 || !strings.Contains(output, "worker_forbidden") || !strings.Contains(output, "did not run") || !strings.Contains(output, "posse show <own-task>") || !strings.Contains(output, "posse review <own-task>") {
					t.Fatalf("Worker (%s) ran `posse %s`: code=%d output=%s", caller.name, strings.Join(args, " "), code, output)
				}
			}
			if code, output := runCLI(t, service, "config", "show"); code != 0 {
				t.Fatalf("Worker (%s) could not read config: code=%d output=%s", caller.name, code, output)
			}
		})
	}
}

func TestWorkerCanReadOwnTaskAndReviewButNotAnotherTask(t *testing.T) {
	fixture := newWorkerFixture(t)
	otherSandbox := filepath.Join(fixture.home, "pool", "shop", "sandbox-2")
	gitTest(t, fixture.repo, "worktree", "add", "--detach", otherSandbox)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(context.Background(), fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Other", State: store.StateSpawning, MergeMode: "local", PaneID: "w3:p1", WorktreePath: otherSandbox}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.sandbox)
	previousProcRoot := procRoot
	procRoot = fakeProc(t, fixture.sandbox, []string{"PI_CODING_AGENT=1", workerHomeEnv + "=" + fixture.home, "HERDR_PANE_ID=w2:p1"})
	t.Cleanup(func() { procRoot = previousProcRoot })
	service := testService(fixture.home, herdr.NewFake())
	for _, command := range [][]string{{"show", "t1"}, {"review", "t1"}} {
		if code, output := runCLI(t, service, command...); code != 0 {
			t.Fatalf("Worker could not run read-only `posse %s` on its Task: code=%d output=%s", strings.Join(command, " "), code, output)
		}
	}
	for _, command := range [][]string{{"show", "t2"}, {"review", "t2"}, {"review", "start", "t1"}} {
		if code, output := runCLI(t, service, command...); code == 0 || !strings.Contains(output, "worker_forbidden") || !strings.Contains(output, "did not run") || !strings.Contains(output, "Allowed Posse commands:") {
			t.Fatalf("Worker could access out-of-scope `posse %s`: code=%d output=%s", strings.Join(command, " "), code, output)
		}
	}
	t.Setenv("HERDR_PANE_ID", "w3:p1")
	t.Chdir(otherSandbox)
	for _, command := range [][]string{{"show", "t2"}, {"review", "t2"}} {
		if code, output := runCLI(t, service, command...); code == 0 || !strings.Contains(output, "worker_forbidden") {
			t.Fatalf("Worker read another Task after spoofing its pane id with `posse %s`: code=%d output=%s", strings.Join(command, " "), code, output)
		}
	}

	procRoot = fakeProc(t, fixture.root, []string{"PATH=/usr/bin"})
	t.Setenv("HERDR_PANE_ID", "w3:p1")
	t.Chdir(fixture.root)
	for _, command := range [][]string{{"show", "t2"}, {"review", "t2"}} {
		if code, output := runCLI(t, service, command...); code == 0 || !strings.Contains(output, "worker_forbidden") {
			t.Fatalf("Worker outside its Sandbox read another Task by spoofing HERDR_PANE_ID with `posse %s`: code=%d output=%s", strings.Join(command, " "), code, output)
		}
	}
	procRoot = fakeProc(t, fixture.repo, []string{"PI_CODING_AGENT=1", workerHomeEnv + "=" + fixture.home, "HERDR_PANE_ID=w2:p1"})
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.repo)
	if code, output := runCLI(t, service, "show", "t1"); code != 0 {
		t.Fatalf("Worker could not inspect its Task from outside its Sandbox: code=%d output=%s", code, output)
	}
	t.Setenv(workerHomeEnv, "")
	t.Setenv("HERDR_PANE_ID", "")
	t.Chdir(fixture.sandbox)
	procRoot = fakeProc(t, fixture.sandbox, []string{"PATH=/usr/bin"})
	if code, output := runCLI(t, service, "show", "t1"); code == 0 || !strings.Contains(output, "worker_forbidden") {
		t.Fatalf("Sandbox path alone granted Task identity: code=%d output=%s", code, output)
	}
}

func TestWorkerCanReadOwnTaskWithoutWorkerHomeMarker(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Setenv(workerHomeEnv, "")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.sandbox)
	previousProcRoot := procRoot
	procRoot = fakeProc(t, fixture.sandbox, []string{"PI_CODING_AGENT=1", "HERDR_PANE_ID=w2:p1"})
	t.Cleanup(func() { procRoot = previousProcRoot })

	service := testService(fixture.home, herdr.NewFake())
	if code, output := runCLI(t, service, "show", "t1"); code != 0 {
		t.Fatalf("Worker without POSSE_WORKER_HOME could not inspect its Task: code=%d output=%s", code, output)
	}

	otherSandbox := filepath.Join(fixture.home, "pool", "shop", "sandbox-2")
	gitTest(t, fixture.repo, "worktree", "add", "--detach", otherSandbox)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(context.Background(), fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Other", State: store.StateSpawning, MergeMode: "local", PaneID: "w3:p1", WorktreePath: otherSandbox}); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HERDR_PANE_ID", "w3:p1")
	procRoot = fakeProc(t, fixture.sandbox, []string{"PI_CODING_AGENT=1", "HERDR_PANE_ID=w2:p1"})
	if code, output := runCLI(t, service, "show", "t2"); code == 0 || !strings.Contains(output, "worker_forbidden") {
		t.Fatalf("Worker without POSSE_WORKER_HOME read another Task using its pane id: code=%d output=%s", code, output)
	}
}

func TestSandboxAloneDoesNotGrantWorkerTaskIdentity(t *testing.T) {
	fixture := newWorkerFixture(t)
	otherSandbox := filepath.Join(fixture.home, "pool", "shop", "sandbox-2")
	gitTest(t, fixture.repo, "worktree", "add", "--detach", otherSandbox)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	otherID, err := db.CreateTask(context.Background(), fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Other", State: store.StateSpawning, MergeMode: "local", PaneID: "w3:p1", WorktreePath: otherSandbox})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO mounts(project_id,n,path,state,task_id,acquired_at,released_at) VALUES(?,?,?,?,?,0,0)`, fixture.project.ID, 2, otherSandbox, "held", otherID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Chdir(otherSandbox)
	previousProcRoot := procRoot
	procRoot = fakeProc(t, otherSandbox, []string{workerHomeEnv + "=" + fixture.home, "PATH=/usr/bin"})
	t.Cleanup(func() { procRoot = previousProcRoot })
	if code, output := runCLI(t, testService(fixture.home, herdr.NewFake()), "show", "t2"); code == 0 || !strings.Contains(output, "worker_forbidden") {
		t.Fatalf("Sandbox path alone granted Task identity: code=%d output=%s", code, output)
	}
}

func TestStaleDoneSignalHelpNamesAnyCurrentTurnToken(t *testing.T) {
	fixture := newWorkerFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO task_turn_tokens(task_id,token,updated_at) VALUES(?,?,0)`, task.ID, "launch:1"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	refusal := staleWorkerTurnFailure(context.Background(), db, task.ID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(refusal.Help, " "), "Current turn token: launch:1") {
		t.Fatalf("stale Signal help omitted the current launch token: %#v", refusal.Help)
	}
}

func TestStaleDoneSignalHelpPrioritizesDeliveredInstruction(t *testing.T) {
	fixture := newWorkerFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO task_turn_tokens(task_id,token,updated_at) VALUES(?,?,0)`, task.ID, "message:1"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO messages(task_id,body,created_at,delivered_at,status) VALUES(?,?,1,2,'delivered')`, task.ID, "Update the Task before completion"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	refusal := staleWorkerTurnFailure(context.Background(), db, task.ID)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	help := strings.Join(refusal.Help, " ")
	if !strings.Contains(help, "Current turn token: message:1") || !strings.Contains(help, "Handle the delivered instruction before sending another done Signal") || strings.Contains(help, "Retry the same Signal") {
		t.Fatalf("stale Signal help did not prioritize the delivered instruction: %#v", refusal.Help)
	}
}

func TestNeedsDecisionWorkerCanSignalWorkingAndGetsUsableRefusalHelp(t *testing.T) {
	fixture := newWorkerFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), task.ID, store.StateWorking, store.StateNeedsDecision, "worker", "Waiting on a decision"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", task.PaneID)
	t.Chdir(fixture.sandbox)
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: task.PaneID, Label: task.PaneLabel, Agent: "claude", AgentStatus: "working"}}}
	service := testService(fixture.home, fake)
	if code, output := runCLI(t, service, "signal", "working", "Resuming after my question"); code != 0 || !strings.Contains(output, "state: working") {
		t.Fatalf("needs-decision Worker could not signal working: code=%d output=%s", code, output)
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	current, err := db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil || current.State != store.StateWorking {
		db.Close()
		t.Fatalf("working Signal did not reopen Task: %#v %v", current, err)
	}
	if err := db.Transition(context.Background(), task.ID, store.StateWorking, store.StateDone, "worker", "done"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), task.ID, store.StateDone, store.StateMerged, "cli", "merged"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if code, output := runCLI(t, service, "signal", "working", "Still working"); code == 0 || !strings.Contains(output, "Ask the Lead") || strings.Contains(output, "posse show") || strings.Contains(output, "posse status") {
		t.Fatalf("Worker refusal help suggested an unusable command: code=%d output=%s", code, output)
	}
}

func TestWorkingSignalReopensOwnCompletedTaskWithReason(t *testing.T) {
	for _, initial := range []store.State{store.StateDone, store.StateMerging, store.StateStalled, store.StateNeedsDecision} {
		t.Run(string(initial), func(t *testing.T) {
			fixture := newWorkerFixture(t)
			ctx := context.Background()
			db, err := store.Open(fixture.home)
			if err != nil {
				t.Fatal(err)
			}
			task, err := db.Task(ctx, fixture.project.ID, "t1")
			if err != nil {
				db.Close()
				t.Fatal(err)
			}
			switch initial {
			case store.StateDone, store.StateMerging:
				if err := db.Transition(ctx, task.ID, store.StateWorking, store.StateDone, "worker", "done"); err != nil {
					db.Close()
					t.Fatal(err)
				}
				if err := db.SetTaskGatedSHA(ctx, task.ID, "old-gate"); err != nil {
					db.Close()
					t.Fatal(err)
				}
				if initial == store.StateMerging {
					if err := db.Transition(ctx, task.ID, store.StateDone, store.StateMerging, "cli", "gate passed"); err != nil {
						db.Close()
						t.Fatal(err)
					}
					if err := db.StartIntent(ctx, fixture.project.ID, task.ID, "merge --execute", "started", `{}`, os.Getpid()); err != nil {
						db.Close()
						t.Fatal(err)
					}
					if err := db.CreateTaskRepos(ctx, task.ID, []store.TaskRepo{{Repo: "shop", WorktreePath: fixture.sandbox, MergeMode: "pr"}}); err != nil {
						db.Close()
						t.Fatal(err)
					}
					if err := db.UpdateTaskRepo(ctx, store.TaskRepo{TaskID: task.ID, Repo: "shop", WorktreePath: fixture.sandbox, MergeMode: "pr", State: store.TaskRepoMerge, GatedSHA: "old-member-gate", PRURL: "https://github.com/acme/shop/pull/1"}); err != nil {
						db.Close()
						t.Fatal(err)
					}
					if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: fixture.project.ID, TaskID: task.ID, Kind: "merge_ready", Summary: "Task is ready", DataJSON: `{}`}); err != nil {
						db.Close()
						t.Fatal(err)
					}
					if _, err := db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: fixture.project.ID, TaskID: task.ID, Origin: "merge-ready", Kind: "merge_ready", Question: "Merge Task?", Options: []string{"merge", "wait"}}); err != nil {
						db.Close()
						t.Fatal(err)
					}
					if initial == store.StateMerging {
						observed, err := db.TaskByID(ctx, fixture.project.ID, task.ID)
						if err != nil {
							db.Close()
							t.Fatal(err)
						}
						now := time.Now()
						for _, status := range []string{"working", "idle", "working"} {
							if _, err := db.ObserveCompletedWorker(ctx, observed, task.PaneID, "generation", status, now); err != nil {
								db.Close()
								t.Fatalf("watcher observation %s: %v", status, err)
							}
							now = now.Add(time.Second)
						}
					} else if err := db.StartIntent(ctx, fixture.project.ID, task.ID, "merge --open-pr", "pr.lookup", `{}`, os.Getpid()); err != nil {
						db.Close()
						t.Fatal(err)
					}
				}
			case store.StateStalled:
				if err := db.Transition(ctx, task.ID, store.StateWorking, store.StateStalled, "cli", "stalled"); err != nil {
					db.Close()
					t.Fatal(err)
				}
			case store.StateNeedsDecision:
				if err := db.Transition(ctx, task.ID, store.StateWorking, store.StateNeedsDecision, "worker", "needs answer"); err != nil {
					db.Close()
					t.Fatal(err)
				}
			}
			reason := "The User asked me to make one more change."
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			t.Setenv(workerHomeEnv, fixture.home)
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", task.PaneID)
			t.Chdir(fixture.sandbox)
			fake := herdr.NewFake()
			fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: task.PaneID, Label: task.PaneLabel, Agent: "claude", AgentStatus: "working"}}}
			service := testService(fixture.home, fake)
			if code, output := runCLI(t, service, "signal", "working", reason); code != 0 || !strings.Contains(output, "state: working") {
				t.Fatalf("working Signal did not reopen %s Task: code=%d output=%s", initial, code, output)
			}
			db, err = store.Open(fixture.home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			current, err := db.Task(ctx, fixture.project.ID, "t1")
			if err != nil || current.State != store.StateWorking || current.GatedSHA != "" {
				t.Fatalf("reopened Task retained its state or gate: %#v %v", current, err)
			}
			transitions, err := db.TaskTransitions(ctx, task.ID, 10)
			if err != nil || len(transitions) == 0 {
				t.Fatalf("read Task transitions: %#v %v", transitions, err)
			}
			last := transitions[0]
			if last.From != string(initial) || last.To != string(store.StateWorking) || last.Source != "worker" || last.Note != reason {
				t.Fatalf("reopen transition = %#v; want Worker transition with quoted reason", last)
			}
			signals, err := db.TaskSignals(ctx, task.ID, 10)
			if err != nil || len(signals) == 0 || signals[0].Verb != "working" || signals[0].Note != reason {
				t.Fatalf("working Signal = %#v %v", signals, err)
			}
			notices, err := db.Notices(ctx, fixture.project.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, notice := range notices {
				if notice.TaskID == task.ID && notice.Kind == "worker_resumed" && strings.Contains(notice.Summary, `"`+reason+`"`) && strings.Contains(notice.DataJSON, reason) {
					found = true
				}
			}
			if !found {
				t.Fatalf("no worker_resumed Notice quoted %q: %#v", reason, notices)
			}
			if _, err := db.IntentByTask(ctx, task.ID); !store.IsNotFound(err) {
				t.Fatalf("pending Merge intent was not canceled: %v", err)
			}
			if initial == store.StateMerging {
				repos, err := db.TaskRepos(ctx, task.ID)
				if err != nil || len(repos) != 1 || repos[0].State != store.TaskRepoOpen || repos[0].GatedSHA != "" {
					t.Fatalf("reopened Task retained member Merge evidence: %#v %v", repos, err)
				}
				decisions, err := db.Decisions(ctx, fixture.project.ID, false)
				if err != nil || len(decisions) != 1 || decisions[0].ObsoleteAt == 0 {
					t.Fatalf("reopened Task retained its merge_ready Decision: %#v %v", decisions, err)
				}
			}
		})
	}
}

func TestWorkingSignalRefusesWhilePullRequestMergeIsInFlight(t *testing.T) {
	fixture := newWorkerFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, fixture.project.ID, "t1")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Transition(ctx, task.ID, store.StateWorking, store.StateDone, "worker", "done"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Transition(ctx, task.ID, store.StateDone, store.StateMerging, "cli", "gate passed"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.StartIntent(ctx, fixture.project.ID, task.ID, "merge --execute", "in_progress:pr.merge:shop", `{}`, os.Getpid()); err != nil {
		db.Close()
		t.Fatal(err)
	}
	observed, err := db.TaskByID(ctx, fixture.project.ID, task.ID)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	now := time.Now()
	for _, status := range []string{"working", "idle", "working"} {
		if notice, err := db.ObserveCompletedWorker(ctx, observed, task.PaneID, "generation", status, now); err != nil || notice != nil {
			db.Close()
			t.Fatalf("watcher reopened Task during in-flight merge at %s: notice=%#v err=%v", status, notice, err)
		}
		now = now.Add(time.Second)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", task.PaneID)
	t.Chdir(fixture.sandbox)
	service := testService(fixture.home, herdr.NewFake())
	if code, output := runCLI(t, service, "signal", "working", "The User asked me to make one more change."); code == 0 || !strings.Contains(output, "merge") || !strings.Contains(output, "in progress") {
		t.Fatalf("working Signal did not clearly refuse an in-flight merge: code=%d output=%s", code, output)
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	current, err := db.Task(ctx, fixture.project.ID, "t1")
	if err != nil || current.State != store.StateMerging {
		t.Fatalf("in-flight merge refusal changed Task: %#v %v", current, err)
	}
	if _, err := db.IntentByTask(ctx, task.ID); err != nil {
		t.Fatalf("in-flight merge intent was canceled: %v", err)
	}
	signals, err := db.TaskSignals(ctx, task.ID, 10)
	if err != nil || len(signals) != 0 {
		t.Fatalf("in-flight merge refusal recorded a Signal: %#v %v", signals, err)
	}
}

func TestWorkingSignalRejectsTerminalTaskStates(t *testing.T) {
	for _, target := range []store.State{store.StateMerged, store.StateTornDown, store.StateFailed, store.StateLost} {
		t.Run(string(target), func(t *testing.T) {
			fixture := newWorkerFixture(t)
			ctx := context.Background()
			db, err := store.Open(fixture.home)
			if err != nil {
				t.Fatal(err)
			}
			task, err := db.Task(ctx, fixture.project.ID, "t1")
			if err != nil {
				db.Close()
				t.Fatal(err)
			}
			switch target {
			case store.StateMerged:
				if err := db.Transition(ctx, task.ID, store.StateWorking, store.StateDone, "worker", "done"); err != nil {
					db.Close()
					t.Fatal(err)
				}
				if err := db.Transition(ctx, task.ID, store.StateDone, store.StateMerged, "cli", "merged"); err != nil {
					db.Close()
					t.Fatal(err)
				}
			case store.StateTornDown:
				if err := db.TransitionWithApproval(ctx, task.ID, store.StateWorking, store.StateTornDown, "user", "discarded", "discard", "User approved discard"); err != nil {
					db.Close()
					t.Fatal(err)
				}
			default:
				source := "worker"
				if target == store.StateLost {
					source = "cli"
				}
				if err := db.Transition(ctx, task.ID, store.StateWorking, target, source, "terminal"); err != nil {
					db.Close()
					t.Fatal(err)
				}
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			t.Setenv(workerHomeEnv, fixture.home)
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", task.PaneID)
			t.Chdir(fixture.sandbox)
			service := testService(fixture.home, herdr.NewFake())
			if code, output := runCLI(t, service, "signal", "working", "Late follow-up"); code == 0 || !strings.Contains(output, "signal_state_invalid") {
				t.Fatalf("working Signal reopened terminal %s Task: code=%d output=%s", target, code, output)
			}
			db, err = store.Open(fixture.home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			signals, err := db.TaskSignals(ctx, task.ID, 10)
			if err != nil || len(signals) != 0 {
				t.Fatalf("terminal-state refusal recorded a Signal: %#v %v", signals, err)
			}
		})
	}
}

func TestBriefShowsAcceptedTurnTokenAfterWorkingAndReviewFixInstructions(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.sandbox)
	gitTest(t, fixture.sandbox, "switch", "-c", "posse/t1")
	if err := os.WriteFile(filepath.Join(fixture.sandbox, "change.txt"), []byte("change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.sandbox, "add", "change.txt")
	gitTest(t, fixture.sandbox, "commit", "-m", "Apply review fix")
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE tasks SET branch='posse/t1',base_ref='main' WHERE id=?`, task.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	launchPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "launch.md")
	if err := os.MkdirAll(filepath.Dir(launchPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launchPath, []byte("Current Worker turn token: `launch:1`. Pass `--turn launch:1` to done.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(fixture.home, herdr.NewFake())
	code, signal := runCLI(t, service, "signal", "working", "Continuing after the review fix")
	if code != 0 {
		t.Fatalf("working Signal failed: code=%d output=%s", code, signal)
	}
	if !strings.Contains(signal, `turn_token: "signal:1"`) {
		t.Fatalf("working Signal did not return the refreshed token: %s", signal)
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE tasks SET state='working' WHERE seq=1 AND project_id=?`, fixture.project.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	head, err := gitOutput(context.Background(), fixture.sandbox, "rev-parse", "HEAD")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	pattern, err := db.ExecContext(context.Background(), `INSERT INTO review_patterns(ship_task_id,seq,key,title,rule,root_cause,fix_guidance,created_round) VALUES(?,1,'turn-token','Refresh turn token','brief shows current token','The launch file is stale','Refresh the launch protocol',1)`, task.ID)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	patternID, err := pattern.LastInsertId()
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	secondPattern, err := db.ExecContext(context.Background(), `INSERT INTO review_patterns(ship_task_id,seq,key,title,rule,root_cause,fix_guidance,created_round) VALUES(?,2,'turn-token-two','Refresh second turn token','both instructions agree','The second pattern is independently selected','Refresh the second pattern',1)`, task.ID)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	secondPatternID, err := secondPattern.LastInsertId()
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	for seq, findingPatternID := range []int64{patternID, secondPatternID} {
		if _, err := db.ExecContext(context.Background(), `INSERT INTO review_findings(ship_task_id,seq,pattern_id,fingerprint,round,repository,path,symbol,excerpt,line_at_report,head_sha,severity,origin,in_scope,state) VALUES(?,?,?,?,1,'shop','internal/app/tasks.go','brief','Current Worker turn token',1,?,'P1','introduced',1,'open')`, task.ID, seq+1, findingPatternID, strings.Repeat("a", 63)+fmt.Sprintf("%x", seq+1), head); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	queued, err := db.QueueReviewFixInstruction(context.Background(), task.ID, head, nil, "review:"+head+":P-1,P-2", "Fix patterns P-1 and P-2. Commit the fixes on the Task branch; do not rewrite published history.", nil, nil)
	if err != nil || !queued.Queued {
		db.Close()
		t.Fatalf("queue Review fix: %#v, %v", queued, err)
	}
	claimed, err := db.ClaimMessage(context.Background(), queued.MessageID, "delivery", 100, 0)
	if err != nil || !claimed {
		db.Close()
		t.Fatalf("claim Review fix instruction = %v, %v", claimed, err)
	}
	if err := db.MarkMessageSubmitting(context.Background(), queued.MessageID, "delivery"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.MarkClaimedMessageDelivered(context.Background(), queued.MessageID, "delivery", 101); err != nil {
		db.Close()
		t.Fatal(err)
	}
	var instruction, instructionStatus string
	if err := db.QueryRowContext(context.Background(), `SELECT body,status FROM messages WHERE id=?`, queued.MessageID).Scan(&instruction, &instructionStatus); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if instructionStatus != "delivered" || !strings.Contains(instruction, "P-1 and P-2") || !strings.Contains(instruction, "Commit the fixes on the Task branch; do not rewrite published history") {
		db.Close()
		t.Fatalf("delivered instruction = %q status=%s; want both patterns and commit guidance", instruction, instructionStatus)
	}
	turnToken, err := db.TaskTurnToken(context.Background(), task.ID)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if code, output := runCLI(t, service, "brief"); code != 0 || !strings.Contains(output, "Current Worker turn token: `"+turnToken+"`") {
		t.Fatalf("brief did not advertise the delivered Review fix turn token %q: code=%d output=%s", turnToken, code, output)
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE tasks SET state='working' WHERE id=?`, task.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	scratch, err := taskScratchPath(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	resolutions := filepath.Join(scratch, "resolutions.json")
	if err := os.WriteFile(resolutions, []byte(`{"schema":"posse.review-resolutions.v1","patterns":[{"pattern":"P-1","status":"fixed"},{"pattern":"P-2","status":"fixed"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := runCLI(t, service, "signal", "done", "Review fix complete", "--turn", turnToken, "--resolutions", resolutions); code != 0 || !strings.Contains(output, "state: done") {
		t.Fatalf("done Signal with the token from brief and required resolutions was rejected: code=%d output=%s", code, output)
	}
}

func TestWorkerStatusListsOpenGreenhousePatterns(t *testing.T) {
	fixture := newWorkerFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(context.Background(), fixture.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	head, err := gitOutput(context.Background(), fixture.sandbox, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	verdict := store.Verdict{
		TaskID: task.ID, Repository: fixture.project.Name, Provider: store.GreenhouseReviewProvider,
		Protocol: "2", Grant: "shop/t1/shop/r1", Head: head, Target: head, ReviewBase: head,
		Outcome: "findings", Blocking: 2, FindingsPath: "findings.md", Mode: "gate",
		Findings: []store.ProviderFinding{
			{Key: "first", Severity: "P1", Origin: "introduced", Path: "internal/app/one.go", Line: 10, Excerpt: "first", Rule: "First rule", Guidance: "Fix first", Head: head},
			{Key: "second", Severity: "P1", Origin: "introduced", Path: "internal/app/two.go", Line: 20, Excerpt: "second", Rule: "Second rule", Guidance: "Fix second", Head: head},
		},
	}
	if recorded, err := db.RecordGreenhouseVerdict(context.Background(), verdict, func(context.Context) (string, error) { return head, nil }); err != nil || !recorded {
		t.Fatalf("record Greenhouse Verdict: recorded=%v err=%v", recorded, err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	t.Chdir(fixture.sandbox)
	service := testService(fixture.home, herdr.NewFake())
	code, output := runCLI(t, service, "status")
	if code != 0 || !strings.Contains(output, "P-1") || !strings.Contains(output, "P-2") {
		t.Fatalf("Worker status = %d %s; want both Greenhouse patterns", code, output)
	}
}

func TestDoneSignalAcceptsDeliveredTaskInstructions(t *testing.T) {
	fixture := newWorkerFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, fixture.project.ID, "t1")
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	gitTest(t, fixture.sandbox, "switch", "-c", "posse/t1")
	if err := os.WriteFile(filepath.Join(fixture.sandbox, "instruction.txt"), []byte("applied\n"), 0o600); err != nil {
		db.Close()
		t.Fatal(err)
	}
	gitTest(t, fixture.sandbox, "add", "instruction.txt")
	gitTest(t, fixture.sandbox, "commit", "-m", "Apply delivered instruction")
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET branch='posse/t1',base_ref='main' WHERE id=?`, task.ID); err != nil {
		db.Close()
		t.Fatal(err)
	}
	messageID, err := db.QueueMessage(ctx, task.ID, "Apply the final instruction", false)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	claimed, err := db.ClaimMessage(ctx, messageID, "delivery", 100, 0)
	if err != nil || !claimed {
		db.Close()
		t.Fatalf("claim queued instruction = %v, %v", claimed, err)
	}
	if err := db.MarkMessageSubmitting(ctx, messageID, "delivery"); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.MarkClaimedMessageDelivered(ctx, messageID, "delivery", 101); err != nil {
		db.Close()
		t.Fatal(err)
	}
	pending, err := db.HasPendingTaskInstructions(ctx, task.ID)
	if err != nil || pending {
		db.Close()
		t.Fatalf("delivered instruction remained pending: %v %v", pending, err)
	}
	turnToken, err := db.TaskTurnToken(ctx, task.ID)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", task.PaneID)
	t.Chdir(fixture.sandbox)
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: task.PaneID, Label: task.PaneLabel, Agent: "claude", AgentStatus: "working"}}}
	service := testService(fixture.home, fake)
	if code, output := runCLI(t, service, "signal", "done", "Applied the delivered instruction", "--turn", turnToken); code != 0 || !strings.Contains(output, "state: done") {
		t.Fatalf("done Signal after delivered instruction was rejected: code=%d output=%s", code, output)
	}
}

func TestWorkerMayExperimentAgainstATemporaryHome(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	scratch := filepath.Join(fixture.root, "scratch")
	initRepo(t, scratch)
	t.Chdir(scratch)
	service := testService(filepath.Join(fixture.root, "experiment-home"), herdr.NewFake())
	if code, output := runCLI(t, service, "project", "add", "--name", "scratch"); code != 0 || !strings.Contains(output, "registered: true") {
		t.Fatalf("Worker could not register a Project in a temporary home: code=%d output=%s", code, output)
	}
}

func TestStatusReportsHeavyWaitAndSurvivingHolderPID(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Chdir(fixture.sandbox)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("POSSE_TASK_ID", "")
	lockDir := filepath.Join(runtimeDir, "posse", "heavy")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wait := fmt.Sprintf(`{"pid":%d,"home":%q,"project":"shop","task":"t1"}`, os.Getpid(), fixture.home)
	if err := os.WriteFile(filepath.Join(lockDir, "wait-424242.json"), []byte(wait), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(lockDir, "cpu-0.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	holder := fmt.Sprintf(`{"pid":%d,"project":"other","task":"t8","command":"go test"}`, os.Getpid())
	if err := os.WriteFile(filepath.Join(lockDir, "cpu-0.json"), []byte(holder), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output := runCLI(t, testService(fixture.home, nil), "status", "--json")
	if code != 0 || !strings.Contains(output, `"waiting":"heavy slot"`) || !strings.Contains(output, fmt.Sprintf("pid %d", os.Getpid())) {
		t.Fatalf("status exit=%d output=%s", code, output)
	}
}

func TestWorkerProtocolRequiresIsolatedExperiments(t *testing.T) {
	protocol := workerProtocol("/tmp/posse", store.Project{Name: "shop"}, store.Task{Seq: 3, Type: "change", MergeMode: "local"}, dispatch.Brief{DoneWhen: "done"}, "/tmp/launch.md", "/tmp/posse/scratch/shop/t3", "none")
	for _, want := range []string{"# Worker protocol", "isolated Herdr server", "POSSE_HOME under a temp dir", "never touch panes, tabs or workspaces you did not create", "A `done` Signal is rejected while queued, claimed or interrupting Lead instructions remain undelivered", "Wrap heavy commands, including multi-package `go test`, every `-race` run, `scripts/preflight.sh` and E2E shard runs, with `posse heavy -- <command>`", "Wrap Greenhouse `cmd/eval run`, `judge` and `fix-run` with `posse heavy --class reviewer -- <command>`", "first run `posse signal working \"<reason>\"` and wait for success before acting", "Each delivered Lead instruction carries a new `turn` token in its Posse envelope; `done` must use the latest one", "Files passed to `--findings`, `--report` and `--attach` may be in this Worker's worktree or this Task's scratch directory (`/tmp/posse/scratch/shop/t3`); relative paths resolve against the shell's current directory, and paths outside those locations are refused. Scratch attachments are saved under the Task Report's `scratch/` directory"} {
		if !strings.Contains(protocol, want) {
			t.Fatalf("Worker protocol lacks %q:\n%s", want, protocol)
		}
	}
}

func TestProjectRemoveUnregistersOnlyEmptyProjects(t *testing.T) {
	fixture := newWorkerFixture(t)
	stray := filepath.Join(fixture.root, "stray")
	initRepo(t, stray)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	strayProject, err := db.CreateProject(context.Background(), "stray", stray, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), strayProject.ID, "w9", "w9:p1", "posse:stray:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	strayHome := filepath.Join(fixture.home, "projects", "stray")
	if err := os.MkdirAll(strayHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(strayHome, "lead.md"), []byte("lead\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(fixture.root)
	fake := herdr.NewFake()
	service := testService(fixture.home, fake)

	if code, output := runCLI(t, service, "project", "remove", "shop", "--yes"); code == 0 || !strings.Contains(output, "project_not_empty") {
		t.Fatalf("removed a Project with Tasks: code=%d output=%s", code, output)
	}
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w9:p1", Label: "posse:stray:lead", Agent: "claude"}}}
	if code, output := runCLI(t, service, "project", "remove", "stray", "--yes"); code == 0 || !strings.Contains(output, "lead_running") {
		t.Fatalf("removed a Project with a live Lead: code=%d output=%s", code, output)
	}
	fake.SnapshotValue = herdr.Snapshot{}
	if code, output := runCLI(t, service, "project", "remove", "stray"); code != 0 || !strings.Contains(output, "removed: false") {
		t.Fatalf("dry run failed: code=%d output=%s", code, output)
	}
	if _, err := os.Stat(strayHome); err != nil {
		t.Fatalf("dry run deleted the Project home: %v", err)
	}
	if code, output := runCLI(t, service, "project", "remove", "stray", "--yes"); code != 0 || !strings.Contains(output, "removed: true") {
		t.Fatalf("remove failed: code=%d output=%s", code, output)
	}
	if _, err := os.Stat(strayHome); !os.IsNotExist(err) {
		t.Fatalf("Project home survived removal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stray, "README.md")); err != nil {
		t.Fatalf("removal touched the repository: %v", err)
	}
	observer, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	if _, err := observer.ProjectByName(context.Background(), "stray"); !store.IsNotFound(err) {
		t.Fatalf("stray Project is still registered: %v", err)
	}
	if _, err := observer.ProjectByName(context.Background(), "shop"); err != nil {
		t.Fatalf("removal touched another Project: %v", err)
	}
}

// fakeProc builds a /proc tree where this process descends from a shell
// (pid 50) that descends from an agent (pid 20).
func fakeProc(t *testing.T, agentCWD string, agentEnv []string) string {
	t.Helper()
	root := t.TempDir()
	write := func(pid, parent int, cwd string, env []string) {
		directory := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "stat"), []byte(fmt.Sprintf("%d (proc name) S %d 0 0", pid, parent)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "environ"), []byte(strings.Join(env, "\x00")+"\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		if cwd != "" {
			if err := os.Symlink(cwd, filepath.Join(directory, "cwd")); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(os.Getpid(), 50, "/", nil)
	write(50, 20, "/", []string{"PATH=/usr/bin"})
	write(20, 1, agentCWD, agentEnv)
	return root
}

func TestWorkerIdentitySurvivesRemovedEnvironmentAndCwd(t *testing.T) {
	fixture := newWorkerFixture(t)
	brief := filepath.Join(fixture.root, "brief.md")
	t.Chdir(fixture.root)
	t.Setenv(workerHomeEnv, "")
	for _, testCase := range []struct {
		name string
		cwd  string
		env  []string
	}{
		{"marker", "/", []string{workerHomeEnv + "=" + fixture.home}},
		{"sandbox", filepath.Join(fixture.sandbox, "internal"), nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Join(fixture.sandbox, "internal"), 0o700); err != nil {
				t.Fatal(err)
			}
			previous := procRoot
			procRoot = fakeProc(t, testCase.cwd, testCase.env)
			t.Cleanup(func() { procRoot = previous })
			service := testService(fixture.home, herdr.NewFake())
			for _, args := range [][]string{{"config", "set", "defaults.auto_teardown", "never"}, {"start", "--brief", brief}} {
				if code, output := runCLI(t, service, args...); code == 0 || !strings.Contains(output, "worker_forbidden") {
					t.Fatalf("a descendant of a Worker ran `posse %s`: code=%d output=%s", strings.Join(args, " "), code, output)
				}
			}
			if !service.workerCaller(context.Background(), fixture.home) {
				t.Fatal("workerCaller missed the Worker ancestor")
			}
			if service.workerCaller(context.Background(), filepath.Join(fixture.root, "other-home")) {
				t.Fatal("a Worker ancestor made this process a Worker of another home")
			}
		})
	}
	previous := procRoot
	procRoot = fakeProc(t, "/", []string{"PATH=/usr/bin"})
	t.Cleanup(func() { procRoot = previous })
	if testService(fixture.home, herdr.NewFake()).workerCaller(context.Background(), fixture.home) {
		t.Fatal("a process with no Worker ancestor was taken for a Worker")
	}
}

func TestMigrationGateAllowsOnlyTheInstalledBuildOutsideWorkers(t *testing.T) {
	fixture := newWorkerFixture(t)
	path := filepath.Join(fixture.home, "posse.db")
	t.Chdir(fixture.root)
	service := testService(fixture.home, herdr.NewFake())
	if err := service.MigrationGate(path, []int64{13}, false); err != nil {
		t.Fatalf("a home without setup.json refused migration: %v", err)
	}
	if err := writeSetupManifest(filepath.Join(fixture.home, setupManifestName), setupManifest{Version: "1", Binary: "/opt/posse/bin/posse"}); err != nil {
		t.Fatal(err)
	}
	if err := service.MigrationGate(path, []int64{13}, false); err == nil || !strings.Contains(err.Error(), "only the installed posse") {
		t.Fatalf("a foreign build may migrate the home: %v", err)
	}
	if err := service.MigrationGate(path, []int64{13}, true); err != nil {
		t.Fatalf("the User could not force a migration: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSetupManifest(filepath.Join(fixture.home, setupManifestName), setupManifest{Version: "1", Binary: self}); err != nil {
		t.Fatal(err)
	}
	if err := service.MigrationGate(path, []int64{13}, false); err != nil {
		t.Fatalf("the installed build could not migrate: %v", err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	for _, forced := range []bool{false, true} {
		var schema *store.SchemaError
		if err := service.MigrationGate(path, []int64{13}, forced); !errors.As(err, &schema) || schema.Code != "migration_refused" {
			t.Fatalf("a Worker may migrate its home (forced=%v): %v", forced, err)
		}
	}
}
