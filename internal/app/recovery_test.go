package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestRecoverRebuildMovesCorruptDatabaseAside(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "research", Title: "Snapshot", MergeMode: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	databasePath := filepath.Join(home, "posse.db")
	if err := os.WriteFile(databasePath, []byte("corrupt database contents"), 0o600); err != nil {
		t.Fatal(err)
	}

	service := testService(home, herdr.NewFake())
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Setenv("HERDR_PANE_ID", "")
	t.Chdir(repo)
	if code := cli.Run([]string{"recover", "--rebuild"}); code != 0 {
		t.Fatalf("recover --rebuild failed: code=%d out=%s err=%s", code, output, errorsOut)
	}
	// The WAL and shared-memory files persist after close and move aside with
	// the database.
	corruptCopies, err := filepath.Glob(databasePath + ".corrupt-*[0-9]")
	if err != nil || len(corruptCopies) != 1 {
		t.Fatalf("corrupt database was not preserved aside: %v, %v", corruptCopies, err)
	}
	preserved, err := os.ReadFile(corruptCopies[0])
	if err != nil || string(preserved) != "corrupt database contents" {
		t.Fatalf("preserved corrupt database = %q, %v", preserved, err)
	}
	backups, err := filepath.Glob(filepath.Join(home, "backup", "posse-before-rebuild-*.db"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("pre-rebuild VACUUM backup missing: %v, %v", backups, err)
	}
	rebuilt, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer rebuilt.Close()
	restored, err := rebuilt.Task(context.Background(), project.ID, "t1")
	if err != nil || restored.Title != "Snapshot" {
		t.Fatalf("snapshot Task was not restored: %#v, %v", restored, err)
	}
}

func TestRecoverRebuildWithHeldSandboxAndAcknowledgedDecisionNotices(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	changeID, err := db.CreateTask(ctx, project.ID, store.Task{
		Seq: 1, Type: "change", ShortName: "change", Title: "Change with a held Sandbox", MergeMode: "pr",
		Branch: "posse/change", PRURL: "https://example.test/pr/1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, changeID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	sandbox, err := db.AcquireSandbox(ctx, project.ID, changeID, filepath.Join(home, "pool", "shop"))
	if err != nil {
		t.Fatal(err)
	}
	researchID, err := db.CreateTask(ctx, project.ID, store.Task{
		Seq: 2, Type: "research", ShortName: "research", Title: "Research report", MergeMode: "local",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, researchID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(home, "projects", project.Name, "tasks", "t2", "report.md")
	if err := os.WriteFile(reportPath, []byte("# Findings\n\nThe Project is healthy.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	research, err := db.TaskByID(ctx, project.ID, researchID)
	if err != nil {
		t.Fatal(err)
	}
	state, err := db.RecordWorkerSignal(ctx, research, "done", "Report ready", nil, "task_done")
	if err != nil || state != store.StateReported {
		t.Fatalf("Research done Signal state = %q, %v", state, err)
	}
	decision, err := db.RaiseDecision(ctx, store.DecisionRequest{
		ProjectID: project.ID, TaskID: changeID, Origin: "recover-rebuild-e2e", Kind: "worker_question",
		Question: "Should the Change continue?", Options: []string{"continue", "stop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AnswerDecision(ctx, project.ID, decision.ID, "continue", "Continue the Change."); err != nil {
		t.Fatal(err)
	}
	noticeID, err := db.CreateNotice(ctx, store.Notice{
		ProjectID: project.ID, TaskID: researchID, Kind: "report_ready", Summary: "Research report is ready",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AckNotices(ctx, project.ID, []string{"all"}); err != nil {
		t.Fatal(err)
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil || len(notices) < 2 {
		t.Fatalf("fixture Notices = %#v, %v", notices, err)
	}
	lastNoticeID := notices[len(notices)-1].ID
	if err := db.AdvanceDecisionNoticeCursor(ctx, project.ID, lastNoticeID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	service := testService(home, herdr.NewFake())
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Setenv("HERDR_PANE_ID", "")
	t.Chdir(repo)
	if code := cli.Run([]string{"recover", "--rebuild"}); code != 0 {
		t.Fatalf("recover --rebuild failed: code=%d out=%s err=%s", code, output, errorsOut)
	}

	assertRestored := func() {
		rebuilt, err := store.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		defer rebuilt.Close()
		foreignKeys, err := rebuilt.QueryContext(ctx, "PRAGMA foreign_key_check")
		if err != nil {
			t.Fatal(err)
		}
		defer foreignKeys.Close()
		if foreignKeys.Next() {
			var table string
			var rowID, parent string
			var foreignKeyID int
			if err := foreignKeys.Scan(&table, &rowID, &parent, &foreignKeyID); err != nil {
				t.Fatal(err)
			}
			t.Fatalf("rebuilt database has foreign-key violation: table=%s row=%s parent=%s fk=%d", table, rowID, parent, foreignKeyID)
		}
		if err := foreignKeys.Err(); err != nil {
			t.Fatal(err)
		}
		restoredProject, err := rebuilt.ProjectByName(ctx, "shop")
		if err != nil || restoredProject.Root != repo {
			t.Fatalf("rebuilt Project = %#v, %v", restoredProject, err)
		}
		restoredChange, err := rebuilt.Task(ctx, project.ID, "t1")
		if err != nil || restoredChange.PRURL != "https://example.test/pr/1" || restoredChange.SandboxID != sandbox.ID {
			t.Fatalf("rebuilt Change lost its PR or held Sandbox reference: %#v, %v", restoredChange, err)
		}
		restoredSandbox, err := rebuilt.SandboxByTask(ctx, changeID)
		if err != nil || restoredSandbox.State != "held" || restoredSandbox.Path != sandbox.Path {
			t.Fatalf("rebuilt held Sandbox = %#v, %v", restoredSandbox, err)
		}
		restoredResearch, err := rebuilt.Task(ctx, project.ID, "t2")
		if err != nil || restoredResearch.State != store.StateReported {
			t.Fatalf("rebuilt Research = %#v, %v", restoredResearch, err)
		}
		if _, err := os.Stat(reportPath); err != nil {
			t.Fatalf("Research Report was lost: %v", err)
		}
		restoredDecision, err := rebuilt.Decisions(ctx, project.ID, false)
		if err != nil || len(restoredDecision) != 1 || restoredDecision[0].Answer != "continue" {
			t.Fatalf("rebuilt Decision = %#v, %v", restoredDecision, err)
		}
		restoredNotices, err := rebuilt.Notices(ctx, project.ID, false)
		if err != nil || len(restoredNotices) < 2 {
			t.Fatalf("rebuilt Notices = %#v, %v", restoredNotices, err)
		}
		acked := false
		for _, notice := range restoredNotices {
			if notice.ID == noticeID && notice.AckedAt != 0 {
				acked = true
			}
		}
		if !acked {
			t.Fatalf("acknowledged Notice %d was not restored: %#v", noticeID, restoredNotices)
		}
		var restoredCursor int64
		if err := rebuilt.QueryRowContext(ctx, `SELECT last_notice_id FROM decision_notice_cursors WHERE project_id=?`, project.ID).Scan(&restoredCursor); err != nil || restoredCursor != lastNoticeID {
			t.Fatalf("Decision Notice cursor = %d, %v; want %d", restoredCursor, err, lastNoticeID)
		}
	}
	assertListWorks := func() {
		output.Reset()
		errorsOut.Reset()
		cli := service.CLI()
		cli.Out, cli.ErrOut = output, errorsOut
		if code := cli.Run([]string{"config", "show", "--project", "shop"}); code != 0 || !strings.Contains(output.String(), "shop") {
			t.Fatalf("posse config show after rebuild failed: code=%d out=%s err=%s", code, output, errorsOut)
		}
	}
	assertRestored()
	assertListWorks()

	if err := os.Remove(filepath.Join(home, "posse.db")); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	errorsOut.Reset()
	cli = service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	if code := cli.Run([]string{"recover", "--rebuild"}); code != 0 {
		t.Fatalf("recover --rebuild after deleting posse.db failed: code=%d out=%s err=%s", code, output, errorsOut)
	}
	assertRestored()
	assertListWorks()
}

func TestRecoverRebuildFailureKeepsBeforeRebuildBackup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "research", Title: "Original state", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	snapshotPath := filepath.Join(home, "projects", project.Name, "tasks", "t1", "task.toml")
	data, err := os.ReadFile(snapshotPath)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot store.TaskSnapshot
	if _, err := toml.Decode(string(data), &snapshot); err != nil {
		t.Fatal(err)
	}
	snapshot.LaunchIdentities = []store.TaskLaunchIdentity{{TaskID: taskID, LaunchNumber: 1}}
	var damaged bytes.Buffer
	if err := toml.NewEncoder(&damaged).Encode(snapshot); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshotPath, damaged.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	service := testService(home, herdr.NewFake())
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Setenv("HERDR_PANE_ID", "")
	t.Chdir(repo)
	if code := cli.Run([]string{"recover", "--rebuild"}); code == 0 || !strings.Contains(output.String(), "invalid launch number") {
		t.Fatalf("damaged rebuild result: code=%d out=%s err=%s", code, output, errorsOut)
	}

	backups, err := filepath.Glob(filepath.Join(home, "backup", "posse-before-rebuild-*.db"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("pre-rebuild backup missing after interruption: %v, %v", backups, err)
	}
	backupHome := filepath.Join(root, "backup-check")
	if err := os.MkdirAll(backupHome, 0o700); err != nil {
		t.Fatal(err)
	}
	backupData, err := os.ReadFile(backups[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backupHome, "posse.db"), backupData, 0o600); err != nil {
		t.Fatal(err)
	}
	backupDB, err := store.OpenReadOnly(backupHome)
	if err != nil {
		t.Fatalf("pre-rebuild backup is not a readable database: %v", err)
	}
	backupTask, err := backupDB.Task(ctx, project.ID, "t1")
	if closeErr := backupDB.Close(); err == nil {
		err = closeErr
	}
	if err != nil || backupTask.Title != "Original state" {
		t.Fatalf("pre-rebuild backup lost its original Task: %#v, %v", backupTask, err)
	}
	untouched, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer untouched.Close()
	original, err := untouched.Task(ctx, project.ID, "t1")
	if err != nil || original.Title != "Original state" {
		t.Fatalf("failed rebuild changed the original database: %#v, %v", original, err)
	}
}

func TestNativeHerdrResumeRequiresWorkerRecovery(t *testing.T) {
	task := store.Task{State: store.StateWorking, PaneID: "w1:p2", PaneLabel: "posse:shop:t1", AgentServerStartedAt: "old-generation"}
	resumed := herdr.Snapshot{ServerStartedAt: "new-generation", Panes: []herdr.Pane{{PaneID: task.PaneID, Label: task.PaneLabel, Agent: "codex", AgentStatus: "working"}}}
	if !taskNeedsRestartRecovery(task, resumed) {
		t.Fatal("native Herdr resume without the Posse launch environment was treated as a healthy Worker")
	}
}

func TestRestartLeadPromptsWhenProfileArgsExistWithoutSystemPromptArg(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	configText := "[lead]\nkind = \"claude\"\n\n[lead.profiles]\nclaude = \"lead-profile\"\n\n[kinds.claude]\nsystem_prompt_args = []\n\n[profiles.lead-profile]\nkind = \"claude\"\nargs = [\"--profile-arg\"]\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err == nil {
		err = db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead")
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	project.HerdrWorkspaceID = "w1"
	project.LeadPaneID = "w1:p1"
	project.LeadLabel = "posse:shop:lead"
	pendingHandoff := writeTestHandoff(t, home, project, "Recovery must retain the prompt-only handoff.\n")
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "claude", AgentStatus: "working"}}}
	fake.Results["agent.get"] = []byte(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	service := testService(home, shellAfterInterruptAdapter{Fake: fake})
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := service.restartLead(ctx, db, home, project, cfg, fake.SnapshotValue); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pendingHandoff); err != nil {
		t.Fatalf("recovery consumed the handoff before posse lead returned it: %v", err)
	}
	found, restartedWithBypass := false, false
	for _, call := range fake.Calls {
		if call.Method == "agent.prompt" && call.Params["target"] == "w1:p1" && strings.Contains(call.Params["text"].(string), "posse lead") {
			found = true
		}
		if call.Method == "agent.start" {
			args := call.Params["args"].([]string)
			restartedWithBypass = len(args) >= 3 && equalStrings(args[:3], []string{"--settings", claudeNoAttributionSettings, "--dangerously-skip-permissions"})
		}
	}
	if !found {
		t.Fatalf("Profile args suppressed restart Lead instructions: %#v", fake.Calls)
	}
	if !restartedWithBypass {
		t.Fatalf("restarted Claude Lead omitted its default bypass argument: %#v", fake.Calls)
	}
	assertLeadMetadataCall(t, fake, "w1:p1", "claude")
	// Hidden watch startup is independent of Herdr tab creation and must not
	// strand the newly launched prompt-kind Lead.
	before := fake.CallCount("agent.prompt")
	if err := service.restartLead(ctx, db, home, project, cfg, fake.SnapshotValue); err != nil {
		t.Fatal(err)
	}
	if fake.CallCount("agent.prompt") <= before {
		t.Fatal("Watch supervision suppressed the Lead launch prompt")
	}
	if fake.CallCount("tab.create") != 0 {
		t.Fatal("Lead recovery opened a visible Watch tab")
	}
}

func TestRestartLeadUsesDefaultAutoApproveArgsForCodexAndOpenCode(t *testing.T) {
	for _, kind := range []string{"codex", "opencode"} {
		t.Run(kind, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			initRepo(t, repo)
			home := filepath.Join(root, "posse")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			configText := "[lead]\nkind = \"" + kind + "\"\n"
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o600); err != nil {
				t.Fatal(err)
			}
			db, err := store.Open(home)
			if err != nil {
				t.Fatal(err)
			}
			project, err := db.CreateProject(ctx, "shop", repo, "main")
			if err == nil {
				err = db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead")
			}
			if closeErr := db.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				t.Fatal(err)
			}
			project.HerdrWorkspaceID = "w1"
			project.LeadPaneID = "w1:p1"
			project.LeadLabel = "posse:shop:lead"
			fake := herdr.NewFake()
			fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: kind, AgentStatus: "working"}}}
			fake.Results["agent.get"] = []byte(`{"agent":{"agent_status":"working","launch_pending":true}}`)
			service := testService(home, shellAfterInterruptAdapter{Fake: fake})
			cfg, err := config.Load(home, project.Name)
			if err != nil {
				t.Fatal(err)
			}
			db, err = store.Open(home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if err := service.restartLead(ctx, db, home, project, cfg, fake.SnapshotValue); err != nil {
				t.Fatal(err)
			}

			var args []string
			for _, call := range fake.Calls {
				if call.Method == "agent.start" {
					args = call.Params["args"].([]string)
					break
				}
			}
			switch kind {
			case "codex":
				// The inline Lead instructions pass the tty line limit, so the
				// launch is sourced from a script instead of typed.
				script, err := os.ReadFile(filepath.Join(home, "projects", "shop", "lead-launch.sh"))
				if len(args) != 0 || err != nil || !strings.Contains(string(script), "\tcommand codex '--dangerously-bypass-approvals-and-sandbox' '--sandbox' 'danger-full-access' ") || !strings.Contains(string(script), "'-c' 'check_for_update_on_startup=false'") || !strings.Contains(string(script), " "+shellQuote(codexOpeningPrompt)+` "$@"`) {
					t.Fatalf("restarted Codex Lead args=%#v script=%s err=%v", args, script, err)
				}
			case "opencode":
				if !equalStrings(args, []string{"--auto", "--prompt", codexOpeningPrompt}) {
					t.Fatalf("restarted OpenCode Lead argv = %#v", args)
				}
			}
		})
	}
}

func TestOpenCodeRestartExportsInlinePluginOnlyToLeadShell(t *testing.T) {
	fake := herdr.NewFake()
	service := testService(t.TempDir(), fake)
	value := `{"plugin":["file:///tmp/lead's-plugin.js"]}`
	if err := service.launchAgent(context.Background(), "w1:p1", "lead", "opencode", nil, map[string]string{"OPENCODE_CONFIG_CONTENT": value}, filepath.Join(t.TempDir(), "lead-launch.sh")); err != nil {
		t.Fatal(err)
	}
	if len(fake.Calls) != 2 || fake.Calls[0].Method != "pane.send_input" || fake.Calls[0].Params["pane_id"] != "w1:p1" || !strings.Contains(fake.Calls[0].Params["text"].(string), `lead'"'"'s-plugin`) {
		t.Fatalf("Lead shell export = %#v", fake.Calls)
	}
}

func TestLeadPaneIsShellUsesProcessInfoWhenHerdrAgentStatusIsUnknown(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "claude", AgentStatus: "unknown"}}}
	fake.Results["pane.process_info"] = json.RawMessage(`{"process_info":{"pane_id":"w1:p1","shell_pid":42,"foreground_process_group_id":42}}`)
	service := testService(t.TempDir(), fake)
	if !service.leadPaneIsShell(context.Background(), "w1:p1") {
		t.Fatal("pane process info showed the shell in the foreground, but the stale Herdr agent record was treated as active")
	}
}

func TestLeadPaneIsShellWhenHerdrStillReportsIdleAgentAfterExit(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "claude", AgentStatus: "idle"}}}
	fake.Results["pane.process_info"] = json.RawMessage(`{"process_info":{"pane_id":"w1:p1","shell_pid":42,"foreground_process_group_id":42}}`)
	service := testService(t.TempDir(), fake)
	if !service.leadPaneIsShell(context.Background(), "w1:p1") {
		t.Fatal("pane process info showed the shell in the foreground, but the idle Herdr agent record was treated as active")
	}
}

func TestLeadPaneIsNotShellWhenUnknownAgentStillOwnsForeground(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "claude", AgentStatus: "unknown"}}}
	fake.Results["pane.process_info"] = json.RawMessage(`{"process_info":{"pane_id":"w1:p1","shell_pid":42,"foreground_process_group_id":43}}`)
	service := testService(t.TempDir(), fake)
	if service.leadPaneIsShell(context.Background(), "w1:p1") {
		t.Fatal("pane process info showed a foreground process distinct from the shell, but it was treated as a shell")
	}
}

func TestStopLeadAgentContinuesAfterHerdrReportsAgentNotReady(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "pi", AgentStatus: "working"}}}
	fake.ErrorQueue["agent.send_keys"] = []error{&herdr.Error{Code: "agent_not_ready", Message: "agent is no longer active"}, nil}
	adapter := &promptExitAdapter{Fake: fake}
	service := testService(t.TempDir(), adapter)
	if err := service.stopLeadAgent(context.Background(), "w1:p1", "pi"); err != nil {
		t.Fatalf("stop Lead after agent became inactive during interrupt: %v", err)
	}
	if fake.CallCount("agent.send_keys") != 2 || fake.CallCount("agent.prompt") != 1 {
		t.Fatalf("agent exit did not continue through the harness fallback: %#v", fake.Calls)
	}
}

func TestStopLeadAgentUsesHarnessExitCommandAfterInterrupt(t *testing.T) {
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", Agent: "pi", AgentStatus: "working"}}}
	adapter := &promptExitAdapter{Fake: fake}
	service := testService(t.TempDir(), adapter)
	if err := service.stopLeadAgent(context.Background(), "w1:p1", "pi"); err != nil {
		t.Fatal(err)
	}
	if fake.CallCount("agent.send_keys") != 2 || fake.CallCount("agent.prompt") != 1 {
		t.Fatalf("agent exit did not interrupt, request a harness exit, and wait for shell: %#v", fake.Calls)
	}
	for _, call := range fake.Calls {
		if call.Method == "agent.prompt" && (call.Params["target"] != "w1:p1" || call.Params["text"] != "/quit") {
			t.Fatalf("Pi exit request = %#v", call)
		}
	}
}

type promptExitAdapter struct {
	*herdr.Fake
	exited bool
}

func (a *promptExitAdapter) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	result, err := a.Fake.Call(ctx, method, params)
	if method == "agent.prompt" {
		a.exited = true
	}
	return result, err
}

func (a *promptExitAdapter) Snapshot(ctx context.Context) (herdr.Snapshot, error) {
	snapshot, err := a.Fake.Snapshot(ctx)
	if err != nil || !a.exited {
		return snapshot, err
	}
	for index := range snapshot.Panes {
		snapshot.Panes[index].Agent = ""
		snapshot.Panes[index].AgentStatus = "unknown"
	}
	return snapshot, nil
}

type shellAfterInterruptAdapter struct{ *herdr.Fake }

func (a shellAfterInterruptAdapter) Snapshot(context.Context) (herdr.Snapshot, error) {
	snapshot := a.SnapshotValue
	for index := range snapshot.Panes {
		snapshot.Panes[index].Agent = ""
		snapshot.Panes[index].AgentStatus = "unknown"
	}
	return snapshot, nil
}

func TestUpAllContinuesAcrossProjectsAndRecordsGeneration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	alphaRoot, betaRoot := filepath.Join(root, "alpha"), filepath.Join(root, "beta")
	initRepo(t, alphaRoot)
	initRepo(t, betaRoot)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	alpha, err := db.CreateProject(ctx, "alpha", alphaRoot, "main")
	if err != nil {
		t.Fatal(err)
	}
	beta, err := db.CreateProject(ctx, "beta", betaRoot, "main")
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []store.Project{alpha, beta} {
		if err := db.SetProjectLead(ctx, project.ID, "w-"+project.Name, "w-"+project.Name+":p1", "posse:"+project.Name+":lead"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.RememberProjectServerStartedAt(ctx, alpha.ID, "old-generation"); err != nil {
		t.Fatal(err)
	}
	if err := db.RememberProjectServerStartedAt(ctx, beta.ID, "new-generation"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "projects", "alpha"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "projects", "alpha", "config.toml"), []byte("[defaults\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	adapter := herdr.NewFake()
	adapter.SnapshotValue.ServerStartedAt = "new-generation"
	adapter.SnapshotValue.Panes = []herdr.Pane{{PaneID: "w-beta:p1", WorkspaceID: "w-beta", Label: "posse:beta:lead", Agent: "claude", AgentStatus: "idle"}}
	service := testService(home, adapter)
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Setenv("HERDR_PANE_ID", "")
	t.Chdir(alphaRoot)
	if code := cli.Run([]string{"up", "--all"}); code != 0 {
		t.Fatalf("up --all stopped at the first Project error: code=%d out=%s err=%s", code, output, errorsOut)
	}
	if !strings.Contains(output.String(), "restored[1]{project,workers}:\n  beta,0") || !strings.Contains(output.String(), "failed_projects[1]") || !strings.Contains(output.String(), "alpha") || !strings.Contains(output.String(), "state: partial") {
		t.Fatalf("up --all did not isolate alpha's failure and restore beta: %s", output)
	}
	if adapter.CallCount("agent.start") != 0 {
		t.Fatalf("up --all restarted beta's running Lead: %#v", adapter.Calls)
	}
	if code := cli.Run([]string{"recover", "--all"}); code == 0 || !strings.Contains(output.String(), "command_removed") {
		t.Fatalf("recover --all was not refused with its replacement: %s", output)
	}
	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, project := range []store.Project{alpha, beta} {
		generation, err := db.ProjectServerStartedAt(ctx, project.ID)
		want := "new-generation"
		if project.ID == alpha.ID {
			want = "old-generation" // Invalid config must leave recovery pending.
		}
		if err != nil || generation != want {
			t.Fatalf("Project %s generation = %q, want %q: %v", project.Name, generation, want, err)
		}
	}
}

func TestFailedRecoveryLeavesGenerationPending(t *testing.T) {
	ctx := context.Background()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", filepath.Join(home, "missing-repository"), "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RememberProjectServerStartedAt(ctx, project.ID, "old-generation"); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue.ServerStartedAt = "new-generation"
	if _, err := testService(home, fake).recoverProject(ctx, db, home, project); err == nil {
		t.Fatal("recovery succeeded for a missing Project root")
	}
	generation, err := db.ProjectServerStartedAt(ctx, project.ID)
	if err != nil || generation != "old-generation" {
		t.Fatalf("failed recovery consumed restart generation: %q, %v", generation, err)
	}
}

func TestStartupRecoverySurvivesReconcileBeforeHook(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	taskHome := filepath.Join(home, "projects", "shop", "tasks", "t1")
	if err := os.MkdirAll(taskHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskHome, "launch.md"), []byte("# Worker protocol\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configText := "[lead]\nkind = \"claude\"\n\n[profiles.deep]\nkind = \"claude\"\n\n[skills]\nchange = [\"posse-deslop\"]\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	project, err = db.ProjectByID(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{
		Seq: 1, Type: "change", Title: "Recovery", Profile: "deep", MergeMode: "local",
		Branch: "posse/t1", BaseRef: "main", HerdrWorkspaceID: "w1", PaneID: "w1:p2", PaneLabel: "posse:shop:t1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "Worker ready"); err != nil {
		t.Fatal(err)
	}
	sandbox, err := db.AcquireSandbox(ctx, project.ID, taskID, filepath.Join(home, "projects", "shop", "pool"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(sandbox.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", sandbox.Path, "main")
	launch, err := db.NextTaskLaunch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskLaunch(ctx, taskID, sandbox.Path, "w1", "w1:p2", "posse:shop:t1", "posse-shop-t1-"+strconv.Itoa(launch)); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskObservation(ctx, taskID, store.TaskObservation{PaneID: "w1:p2", WorkspaceID: "w1", AgentSession: "", AgentSessionKind: "", AgentAbsentSince: 0, IdleSince: 0, AgentServerStartedAt: "old-generation"}); err != nil {
		t.Fatal(err)
	}
	if err := db.RememberProjectServerStartedAt(ctx, project.ID, "old-generation"); err != nil {
		t.Fatal(err)
	}
	before, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}

	lead := herdr.Pane{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "claude", AgentStatus: "working"}
	worker := herdr.Pane{PaneID: "w1:p2", WorkspaceID: "w1", Label: before.PaneLabel, CWD: sandbox.Path, Agent: "claude", AgentStatus: "working"}
	// The pre-hook reconcile sees the Worker missing, recover --all initially
	// sees it present, and the claim-time refresh sees it missing again. The
	// next snapshot reports the Lead shell after stopLeadAgent.
	leadShell := herdr.Pane{PaneID: lead.PaneID, WorkspaceID: lead.WorkspaceID, Label: lead.Label}
	snapshots := []herdr.Snapshot{
		{ServerStartedAt: "new-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1", Root: repo}}, Panes: []herdr.Pane{lead}},
		{ServerStartedAt: "new-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1", Root: repo}}, Panes: []herdr.Pane{lead, worker}},
		{ServerStartedAt: "new-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1", Root: repo}}, Panes: []herdr.Pane{lead}},
		{ServerStartedAt: "new-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1", Root: repo}}, Panes: []herdr.Pane{leadShell}},
	}
	adapter := &recoveryOrderingAdapter{Fake: herdr.NewFake(), snapshots: snapshots}
	adapter.Results["tab.create"] = json.RawMessage(`{"tab":{"tab_id":"w1:t3","workspace_id":"w1"},"root_pane":{"pane_id":"w1:p3","tab_id":"w1:t3"}}`)
	adapter.Results["agent.get"] = json.RawMessage(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	service := testService(home, adapter)

	if _, err := runtime.Run(ctx, db, adapter, project.ID, 0, 0, time.Now(), nil); err != nil {
		t.Fatalf("event reconciliation before startup hook: %v", err)
	}
	generation, err := db.ProjectServerStartedAt(ctx, project.ID)
	if err != nil || generation != "old-generation" {
		t.Fatalf("event reconciliation consumed the pending Herdr restart: generation=%q err=%v", generation, err)
	}
	observed, err := db.Task(ctx, project.ID, "t1")
	if err != nil || observed.AgentAbsentSince != 0 || observed.AgentServerStartedAt != "old-generation" {
		t.Fatalf("pre-hook reconcile changed an observation before recovery: task=%#v err=%v", observed, err)
	}
	if recovered, err := service.recoverProject(ctx, db, home, project); err != nil {
		t.Fatalf("startup recovery: %v", err)
	} else if recovered < 2 {
		t.Fatalf("startup recovery count = %d, want Worker and Lead recovery", recovered)
	}

	after, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if after.State != store.StateWorking || after.Launches != before.Launches+1 || after.AgentName == before.AgentName || after.SandboxID != before.SandboxID || after.WorktreePath != before.WorktreePath || after.Branch != before.Branch {
		t.Fatalf("startup recovery did not relaunch Worker on the same Sandbox and branch: before=%#v after=%#v", before, after)
	}
	generation, err = db.ProjectServerStartedAt(ctx, project.ID)
	if err != nil || generation != "new-generation" {
		t.Fatalf("recovered Project generation = %q, %v", generation, err)
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	recoveryNotices := 0
	for _, notice := range notices {
		if notice.Kind == "recovery" && strings.Contains(notice.Summary, "Recovery") {
			recoveryNotices++
		}
	}
	if recoveryNotices != 1 {
		t.Fatalf("recovery digest Notice count = %d, want one: %#v", recoveryNotices, notices)
	}
	if adapter.CallCount("agent.start") != 2 {
		t.Fatalf("recovery started %d agents, want one Worker and one Lead: %#v", adapter.CallCount("agent.start"), adapter.Calls)
	}
	var workerArgs []string
	for _, call := range adapter.Calls {
		if call.Method == "agent.start" && strings.Contains(call.Params["name"].(string), "-t1-") {
			workerArgs, _ = call.Params["args"].([]string)
		}
	}
	skillRoots, err := filepath.Glob(filepath.Join(home, "projects", "shop", "launch-skills", "*"))
	if err != nil {
		t.Fatal(err)
	}
	registered := false
	for index := 0; index+1 < len(workerArgs); index++ {
		if workerArgs[index] == "--plugin-dir" {
			for _, root := range skillRoots {
				if workerArgs[index+1] == root {
					if _, err := os.Stat(filepath.Join(root, "skills", "posse-deslop", "SKILL.md")); err == nil {
						registered = true
					}
				}
			}
		}
	}
	if !registered {
		t.Fatalf("Worker recovery omitted its frozen launch-skill plugin: args=%#v skillRoots=%q", workerArgs, skillRoots)
	}
}

type recoveryOrderingAdapter struct {
	*herdr.Fake
	snapshots []herdr.Snapshot
	next      int
}

func (adapter *recoveryOrderingAdapter) Snapshot(context.Context) (herdr.Snapshot, error) {
	index := adapter.next
	if index >= len(adapter.snapshots) {
		index = len(adapter.snapshots) - 1
	} else {
		adapter.next++
	}
	return adapter.snapshots[index], nil
}
