package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// restoreFixture registers Project shop with a recorded Lead pane and a
// recorded Herdr generation, under a config whose lead.kind is pi.
func restoreFixture(t *testing.T) (string, *store.DB, store.Project) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[lead]\nkind = \"pi\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.RememberProjectServerStartedAt(ctx, project.ID, "old-generation"); err != nil {
		t.Fatal(err)
	}
	project, err = db.ProjectByID(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	return home, db, project
}

// claudeLeadSnapshot is the generation-old Herdr view of a running Claude Lead.
func claudeLeadSnapshot(project store.Project) herdr.Snapshot {
	return herdr.Snapshot{ServerStartedAt: "old-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1"}}, Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "claude", AgentStatus: "working", AgentSession: []byte(`{"session_id":"claude-session-1"}`)}}}
}

// restartedSnapshot is Herdr after a restart: the Lead pane is a shell.
func restartedSnapshot(project store.Project) herdr.Snapshot {
	return herdr.Snapshot{ServerStartedAt: "new-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1"}}, Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel}}}
}

func TestHeldRestoreRefreshesHerdrAgentRows(t *testing.T) {
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	if _, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Worker", ShortName: "worker", State: store.StateSpawning, Branch: "posse/t1", PaneID: "w2:p1", PaneLabel: "posse:shop:t1", HerdrWorkspaceID: "w2"}); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{
		ServerStartedAt: "new-generation",
		Workspaces:      []herdr.Workspace{{WorkspaceID: "w1"}, {WorkspaceID: "w2"}},
		Tabs:            []herdr.Tab{{TabID: "w1:t1", WorkspaceID: "w1"}, {TabID: "w2:t1", WorkspaceID: "w2"}},
		Panes: []herdr.Pane{
			{PaneID: "w1:p1", WorkspaceID: "w1", TabID: "w1:t1", Label: project.LeadLabel},
			{PaneID: "w2:p1", WorkspaceID: "w2", TabID: "w2:t1", Label: "posse:shop:t1"},
		},
	}
	service := testService(home, fake)
	if _, err := service.prepareProjectObservation(ctx, db, project); err != nil {
		t.Fatalf("observe Project after a Herdr restart: %v", err)
	}
	if fake.CallCount("pane.report_metadata") != 0 {
		t.Fatalf("held restore wrote sidebar row metadata: %#v", fake.Calls)
	}
}

func TestHerdrRestartDoesNotRelaunchLead(t *testing.T) {
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	fake := herdr.NewFake()
	fake.SnapshotValue = claudeLeadSnapshot(project)
	service := testService(home, fake)
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.reconcileProject(ctx, db, project, cfg, false); err != nil {
		t.Fatal(err)
	}
	recorded, err := db.ProjectLeadAgent(ctx, project.ID)
	if err != nil || recorded != (store.LeadAgent{Kind: "claude", Session: "claude-session-1"}) {
		t.Fatalf("observed Lead = %#v, %v; want the running Claude Lead and its session", recorded, err)
	}
	fake.SnapshotValue = restartedSnapshot(project)
	for range 2 {
		if _, err := service.reconcileProject(ctx, db, project, cfg, false); !errors.Is(err, errRecoveryHeld) {
			t.Fatalf("reconcile after a Herdr restart = %v, want errRecoveryHeld", err)
		}
	}
	if count := fake.CallCount("agent.start"); count != 0 {
		t.Fatalf("Herdr restart relaunched %d agents automatically: %#v", count, fake.Calls)
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	restoreNotices := 0
	for _, notice := range notices {
		if notice.Kind == "restore_needed" && strings.Contains(notice.Summary, "posse up --all") {
			restoreNotices++
		}
	}
	if restoreNotices != 1 {
		t.Fatalf("restore_needed Notices = %d, want one: %#v", restoreNotices, notices)
	}
	for _, notice := range notices {
		if notice.Kind == "restore_needed" && !strings.Contains(notice.Summary, "Herdr restarted") {
			t.Fatalf("restore_needed Notice does not describe the restart: %+v", notice)
		}
	}
	if fake.CallCount("notification.show") != 1 {
		t.Fatalf("the User was not notified once through Herdr: %#v", fake.Calls)
	}
	if generation, err := db.ProjectServerStartedAt(ctx, project.ID); err != nil || generation != "old-generation" {
		t.Fatalf("held restart consumed the generation: %q, %v", generation, err)
	}
}

func TestHeldRestoreDoesNotRepeatOpenNoticeAcrossReconcileEpisodes(t *testing.T) {
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	fake := herdr.NewFake()
	fake.SnapshotValue = restartedSnapshot(project)
	service := testService(home, fake)
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	for _, generation := range []string{"generation-one", "generation-two"} {
		fake.SnapshotValue.ServerStartedAt = generation
		if _, err := service.reconcileProject(ctx, db, project, cfg, false); !errors.Is(err, errRecoveryHeld) {
			t.Fatalf("reconcile after %s = %v, want errRecoveryHeld", generation, err)
		}
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, notice := range notices {
		if notice.Kind == "restore_needed" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("open restore_needed Notices = %d, want one while the User has not acted: %#v", count, notices)
	}
}

func TestUpAllSkipsParkedProjectAndNamesItsReason(t *testing.T) {
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	if err := db.UpdateProjectStatus(ctx, project.ID, "parked"); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	service := testService(home, fake)
	output := &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, output
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"up", "--all"}); code != 0 || !strings.Contains(output.String(), "parked_projects") || !strings.Contains(output.String(), "Lead is missing and no Worker is active") {
		t.Fatalf("up --all = %d: %s", code, output)
	}
	if fake.CallCount("agent.start") != 0 {
		t.Fatalf("up --all restored parked Project: %#v", fake.Calls)
	}
	project, err := db.ProjectByID(ctx, project.ID)
	if err != nil || !project.IsParked() {
		t.Fatalf("Project after up --all = %+v, %v; want parked", project, err)
	}
}

func TestUpAllRestoresRecordedClaudeLeadOverLeadKind(t *testing.T) {
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	if err := db.ObserveProjectLeadAgent(ctx, project.ID, store.LeadAgent{Kind: "claude", Session: "claude-session-1"}); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = restartedSnapshot(project)
	fake.Results["agent.get"] = []byte(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	fake.BeforeCall = func(method string) {
		if method == "agent.start" {
			fake.SnapshotValue.Panes[0].Agent, fake.SnapshotValue.Panes[0].AgentStatus = "claude", "idle"
		}
	}
	service := testService(home, fake)
	if err := service.holdRestore(ctx, db, project, "new-generation"); !errors.Is(err, errRecoveryHeld) {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, output
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"up", "--all"}); code != 0 || !strings.Contains(output.String(), "state: restored") {
		t.Fatalf("up --all = %d: %s", code, output)
	}
	if pending, err := db.UndeliveredNotices(ctx, project.ID); err != nil || len(pending) != 0 {
		t.Fatalf("restore left its restore_needed Notice for the restored Lead: %#v, %v", pending, err)
	}
	var starts []herdr.CallRecord
	for _, call := range fake.Calls {
		if call.Method == "agent.start" {
			starts = append(starts, call)
		}
	}
	if len(starts) != 1 {
		t.Fatalf("up --all started %d Leads, want one: %#v", len(starts), fake.Calls)
	}
	args := starts[0].Params["args"].([]string)
	if starts[0].Params["kind"] != "claude" || !equalStrings(args[len(args)-2:], []string{"--resume", "claude-session-1"}) {
		t.Fatalf("restored Lead = %v %#v; want Claude resuming its recorded session while lead.kind=pi", starts[0].Params["kind"], args)
	}
	if generation, err := db.ProjectServerStartedAt(ctx, project.ID); err != nil || generation != "new-generation" {
		t.Fatalf("restore left the generation pending: %q, %v", generation, err)
	}
	// A second restore finds the Lead running and starts nothing.
	output.Reset()
	if code := cli.Run([]string{"up", "--all"}); code != 0 || fake.CallCount("agent.start") != 1 {
		t.Fatalf("repeated up --all = %d, agent.start calls %d: %s", code, fake.CallCount("agent.start"), output)
	}
}

func upAllWithForeignLeadConflict(t *testing.T, callerIsForeignLead, sameWorkspace bool) (string, *herdr.Fake) {
	t.Helper()
	ctx := context.Background()
	home, db, shop := restoreFixture(t)
	otherRoot := filepath.Join(t.TempDir(), "other")
	initRepo(t, otherRoot)
	other, err := db.CreateProject(ctx, "other", otherRoot, "main")
	if err != nil {
		t.Fatal(err)
	}
	otherWorkspace, otherPane := "w2", "w2:p1"
	if sameWorkspace {
		otherWorkspace, otherPane = "w1", "w1:p2"
	}
	if err := db.SetProjectLead(ctx, other.ID, otherWorkspace, otherPane, "posse:other:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.RememberProjectServerStartedAt(ctx, other.ID, "new-generation"); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{
		ServerStartedAt: "new-generation",
		Workspaces:      []herdr.Workspace{{WorkspaceID: "w1"}, {WorkspaceID: "w2"}},
		Panes: []herdr.Pane{
			{PaneID: shop.LeadPaneID, WorkspaceID: "w1", Label: shop.LeadLabel},
			{PaneID: otherPane, WorkspaceID: otherWorkspace, Label: "posse:other:lead", Agent: "pi", AgentStatus: "working"},
		},
	}
	fake.Results["agent.get"] = []byte(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	fake.BeforeCall = func(method string) {
		if method == "agent.start" {
			fake.SnapshotValue.Panes[0].Agent, fake.SnapshotValue.Panes[0].AgentStatus = "pi", "idle"
		}
	}
	if callerIsForeignLead {
		t.Setenv("HERDR_PANE_ID", otherPane)
		t.Setenv("HERDR_WORKSPACE_ID", otherWorkspace)
	} else {
		t.Setenv("HERDR_PANE_ID", "")
		t.Setenv("HERDR_WORKSPACE_ID", "")
	}
	output := &bytes.Buffer{}
	cli := testService(home, fake).CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"up", "--all"}); code != 0 {
		t.Fatalf("up --all = %d: %s", code, output)
	}
	return output.String(), fake
}

func TestUpAllRefusesRestoreFromAnotherProjectsLeadPane(t *testing.T) {
	output, fake := upAllWithForeignLeadConflict(t, true, false)
	if !strings.Contains(output, "Project other") || !strings.Contains(output, "new Herdr workspace") || !strings.Contains(output, "posse up") || fake.CallCount("agent.start") != 0 || fake.CallCount("pane.rename") != 0 {
		t.Fatalf("up --all restored a Project from another Lead pane: %s; calls=%#v", output, fake.Calls)
	}
}

func TestUpAllRefusesRestoreIntoWorkspaceWithAnotherProjectsLead(t *testing.T) {
	output, fake := upAllWithForeignLeadConflict(t, false, true)
	if !strings.Contains(output, "Project other") || !strings.Contains(output, "new Herdr workspace") || !strings.Contains(output, "posse up") || fake.CallCount("agent.start") != 0 || fake.CallCount("pane.rename") != 0 {
		t.Fatalf("up --all restored into a workspace with another Lead: %s; calls=%#v", output, fake.Calls)
	}
}

func TestUpAllSkipsDownProjects(t *testing.T) {
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	if err := db.MarkProjectDown(ctx, project.ID); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = restartedSnapshot(project)
	output := &bytes.Buffer{}
	cli := testService(home, fake).CLI()
	cli.Out, cli.ErrOut = output, output
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"up", "--all"}); code != 0 || !strings.Contains(output.String(), "down_projects[1]: shop") || fake.CallCount("agent.start") != 0 {
		t.Fatalf("up --all touched a down Project: code=%d %s", code, output)
	}
}

// upAllWithUpProjects runs `posse up --all` for the restorable Project shop
// beside the never-started Project cafe, with up.projects set to upProjects
// unless it is empty.
func upAllWithUpProjects(t *testing.T, upProjects string) (string, *herdr.Fake) {
	t.Helper()
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	if _, err := db.CreateProject(ctx, "cafe", filepath.Join(t.TempDir(), "cafe"), "main"); err != nil {
		t.Fatal(err)
	}
	if upProjects != "" {
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[lead]\nkind = \"pi\"\n\n[up]\nprojects = "+upProjects+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = restartedSnapshot(project)
	fake.Results["agent.get"] = []byte(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	fake.BeforeCall = func(method string) {
		if method == "agent.start" {
			fake.SnapshotValue.Panes[0].Agent, fake.SnapshotValue.Panes[0].AgentStatus = "pi", "idle"
		}
	}
	output := &bytes.Buffer{}
	cli := testService(home, fake).CLI()
	cli.Out, cli.ErrOut = output, output
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"up", "--all"}); code != 0 {
		t.Fatalf("up --all = %d: %s", code, output)
	}
	return output.String(), fake
}

func TestUpAllReportsUnadoptableRestoredWorkerAndContinues(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	alphaRoot, betaRoot := filepath.Join(root, "alpha"), filepath.Join(root, "beta")
	alphaSandbox := filepath.Join(root, "alpha-sandbox")
	initRepo(t, alphaRoot)
	initRepo(t, betaRoot)
	gitTest(t, alphaRoot, "worktree", "add", "-b", "posse/t1", alphaSandbox, "main")
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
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
	taskID, err := db.CreateTask(ctx, alpha.ID, store.Task{Seq: 1, Type: "change", Title: "Unadoptable Worker", MergeMode: "local", Branch: "posse/t1", BaseRef: "main", WorktreePath: alphaSandbox, HerdrWorkspaceID: "w-alpha", PaneID: "w-alpha:p2", PaneLabel: "posse:alpha:t1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, alpha.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	observation := task.Observation()
	observation.AgentServerStartedAt = "old-generation"
	if err := db.UpdateTaskObservation(ctx, taskID, observation); err != nil {
		t.Fatal(err)
	}
	adapter := herdr.NewFake()
	adapter.SnapshotValue = herdr.Snapshot{ServerStartedAt: "new-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w-alpha"}, {WorkspaceID: "w-beta"}}, Panes: []herdr.Pane{
		{PaneID: "w-alpha:p1", WorkspaceID: "w-alpha", Label: alpha.LeadLabel, Agent: "claude", AgentStatus: "idle"},
		{PaneID: "w-alpha:p2", WorkspaceID: "w-alpha", TabID: "w-alpha:t1", Label: task.PaneLabel, CWD: alphaSandbox, Agent: "codex", AgentStatus: "working"},
		{PaneID: "w-beta:p1", WorkspaceID: "w-beta", Label: beta.LeadLabel, Agent: "claude", AgentStatus: "idle"},
	}}
	service := testService(home, adapter)
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Chdir(alphaRoot)
	t.Setenv("HERDR_PANE_ID", "w-alpha:p1")
	if code := cli.Run([]string{"up", "--all"}); code != 0 {
		t.Fatalf("up --all failed: code=%d output=%s errors=%s", code, output, errorsOut)
	}
	if !strings.Contains(output.String(), "state: partial") || !strings.Contains(output.String(), "deferred_tasks[1]") || !strings.Contains(output.String(), "Unadoptable Worker") || !strings.Contains(output.String(), "alpha") || !strings.Contains(output.String(), "beta") {
		t.Fatalf("up --all did not report the held Worker and continue to beta: %s", output)
	}
}

func TestUpAllWithoutUpProjectsRestoresEveryProject(t *testing.T) {
	output, fake := upAllWithUpProjects(t, "")
	if fake.CallCount("agent.start") != 1 || !strings.Contains(output, "restored[1]") || strings.Contains(output, "skipped_projects") {
		t.Fatalf("up --all without up.projects did not restore every Project: agent.start=%d %s", fake.CallCount("agent.start"), output)
	}
}

func TestUpAllSkipsProjectsMissingFromUpProjects(t *testing.T) {
	output, fake := upAllWithUpProjects(t, `["cafe"]`)
	if fake.CallCount("agent.start") != 0 || !strings.Contains(output, "skipped_projects[1]: shop") {
		t.Fatalf("up --all restored a Project missing from up.projects: agent.start=%d %s", fake.CallCount("agent.start"), output)
	}
}

func TestUpRefusalNamesTheRunningLeadAgent(t *testing.T) {
	home, _, project := restoreFixture(t)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	t.Chdir(project.Root)
	fake := herdr.NewFake()
	// Herdr's registry still names the kind Posse started; detection shows
	// the agent actually running in the Lead pane.
	fake.SnapshotValue = herdr.Snapshot{ServerStartedAt: "old-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1"}}, Panes: []herdr.Pane{
		{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "claude", AgentStatus: "working"},
		{PaneID: "w1:p2", WorkspaceID: "w1", AgentStatus: "idle"},
	}, Agents: []herdr.Agent{{Name: "posse-shop-lead-1", PaneID: "w1:p1", Kind: "pi"}}}
	output := &bytes.Buffer{}
	cli := testService(home, fake).CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"up", "--claude"}); code != 1 || !strings.Contains(output.String(), "already has a claude Lead running in pane w1:p1") {
		t.Fatalf("up refusal did not name the running Claude Lead: code=%d %s", code, output)
	}
}

func TestLeadResumeKeepsCodexOpeningPromptLast(t *testing.T) {
	launch := leadLaunch{Args: []string{"--sandbox", "danger-full-access", codexOpeningPrompt}, OpeningPromptArg: true}
	got := launch.withResume(config.Kind{ResumeArgs: []string{"resume", "{session}"}}, "thread-1").Args
	if !equalStrings(got, []string{"--sandbox", "danger-full-access", "resume", "thread-1", codexOpeningPrompt}) {
		t.Fatalf("Codex resume argv = %#v", got)
	}
	if got := launch.withResume(config.Kind{ResumeArgs: []string{"resume", "{session}"}}, "").Args; !equalStrings(got, launch.Args) {
		t.Fatalf("no session changed argv: %#v", got)
	}
}

// adoptionFixture is a held Project shop with working Worker t1, and a Herdr
// snapshot of the new generation in which the Lead and t1 run an agent.
func adoptionFixture(t *testing.T) (string, *store.DB, store.Project, *herdr.Fake) {
	t.Helper()
	ctx := context.Background()
	home, db, project := restoreFixture(t)
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", ShortName: "worker", Title: "Worker", MergeMode: "local", PaneID: "w1:p2", PaneLabel: "posse:shop:t1", WorktreePath: project.Root})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{ServerStartedAt: "new-generation", Workspaces: []herdr.Workspace{{WorkspaceID: "w1"}}, Panes: []herdr.Pane{
		{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "claude", AgentStatus: "idle"},
		{PaneID: "w1:p2", WorkspaceID: "w1", Label: "posse:shop:t1", Agent: "claude", AgentStatus: "working"},
	}}
	fake.Results["pane.read"] = []byte(`{"read":{"text":"working"}}`)
	if err := testService(home, fake).holdRestore(ctx, db, project, "new-generation"); !errors.Is(err, errRecoveryHeld) {
		t.Fatal(err)
	}
	return home, db, project, fake
}

func TestClaudeLeadReceiverAlertDoesNotBlockGenerationAdoption(t *testing.T) {
	stubLeadReceiver(t, false, 0)
	ctx := context.Background()
	home, db, project, fake := adoptionFixture(t)
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := testService(home, fake).reconcileProject(ctx, db, project, cfg, false); err != nil {
		t.Fatalf("reconcile with a missing Claude receiver = %v, want adoption", err)
	}
	if generation, err := db.ProjectServerStartedAt(ctx, project.ID); err != nil || generation != "new-generation" {
		t.Fatalf("generation = %q, %v; want new-generation adopted", generation, err)
	}
}

func TestNativeHerdrWorkerResumeRaisesRelaunchNotice(t *testing.T) {
	ctx := context.Background()
	home, db, project, fake := adoptionFixture(t)
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	observation := task.Observation()
	observation.AgentServerStartedAt = "old-generation"
	if err := db.UpdateTaskObservation(ctx, task.ID, observation); err != nil {
		t.Fatal(err)
	}
	fake.SnapshotValue.Panes[1].Agent = "codex"
	fake.SnapshotValue.Panes[1].AgentStatus = "working"
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	service := testService(home, fake)
	for range 2 {
		if _, err := service.reconcileProject(ctx, db, project, cfg, false); !errors.Is(err, errRecoveryHeld) {
			t.Fatalf("reconcile native Herdr Worker resume = %v, want restore hold", err)
		}
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil || len(notices) != 1 || !strings.Contains(notices[0].Summary, "posse relaunch t1") {
		t.Fatalf("native resume relaunch notice = %#v, %v", notices, err)
	}
	if fake.CallCount("agent.start") != 0 {
		t.Fatalf("reconcile relaunched a Worker without User authorization: %#v", fake.Calls)
	}
}

func TestHeldProjectReportsInterruptedIdleWorkerWithoutSendingQueuedMessage(t *testing.T) {
	ctx := context.Background()
	home, db, project, fake := adoptionFixture(t)
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	observation := task.Observation()
	observation.AgentStatus = "working"
	observation.AgentStatusSince = 1
	observation.AgentServerStartedAt = "old-generation"
	if err := db.UpdateTaskObservation(ctx, task.ID, observation); err != nil {
		t.Fatal(err)
	}
	fake.SnapshotValue.Panes[0].Agent = ""
	fake.SnapshotValue.Panes[1].AgentStatus = "idle"
	messageID, err := db.QueueMessage(ctx, task.ID, "Do not send until restore", false)
	if err != nil {
		t.Fatal(err)
	}
	service := testService(home, fake)
	_, blocked, err := service.prepareProjectWatchObservation(ctx, db, project)
	if !errors.Is(err, errRecoveryHeld) || !errors.Is(blocked, errRecoveryHeld) {
		t.Fatalf("held Project observation = blocked %v, err %v", blocked, err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.State != store.StateStalled {
		t.Fatalf("held idle Worker = %#v, %v; want stalled", updated, err)
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := 0
	for _, notice := range notices {
		if notice.TaskID == task.ID && notice.Kind == "worker_interrupted" {
			interrupted++
		}
	}
	if interrupted != 1 {
		t.Fatalf("held Project worker_interrupted Notices = %d, want one", interrupted)
	}
	message, err := db.MessageByID(ctx, messageID)
	if err != nil || message.Status != "queued" {
		t.Fatalf("held Project instruction = %#v, %v; want queued", message, err)
	}
}

func TestWatchAdoptsGenerationWhenEveryPaneIsLive(t *testing.T) {
	ctx := context.Background()
	home, db, project, fake := adoptionFixture(t)
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	observation := task.Observation()
	observation.AgentStatus = "working"
	observation.AgentServerStartedAt = "old-generation"
	if err := db.UpdateTaskObservation(ctx, task.ID, observation); err != nil {
		t.Fatal(err)
	}
	fake.SnapshotValue.Panes[1].AgentStatus = "idle"
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.RecordHarnessEvent(ctx, "claude", "Stop", "turn_end", "", "", "", task.PaneID, `{}`); err != nil {
		t.Fatal(err)
	}
	if _, err := testService(home, fake).reconcileProject(ctx, db, project, cfg, false); err != nil {
		t.Fatalf("reconcile with every pane live in the new generation = %v, want adoption", err)
	}
	if generation, err := db.ProjectServerStartedAt(ctx, project.ID); err != nil || generation != "new-generation" {
		t.Fatalf("generation = %q, %v; want new-generation adopted", generation, err)
	}
	pending, err := db.UndeliveredNotices(ctx, project.ID)
	if err != nil || len(pending) != 0 {
		t.Fatalf("native turn end produced pending Notices = %#v, %v", pending, err)
	}
	updated, err := db.Task(ctx, project.ID, "t1")
	if err != nil || updated.AgentStatus != "idle" || updated.State != store.StateWorking {
		t.Fatalf("native turn end lost during adoption: %#v, %v", updated, err)
	}
	if count := fake.CallCount("agent.start") + fake.CallCount("agent.stop"); count != 0 {
		t.Fatalf("adoption started or stopped %d agents: %#v", count, fake.Calls)
	}
}

func TestWatchKeepsHoldWhenAPaneIsMissing(t *testing.T) {
	for name, hold := range map[string]func(*testing.T, *store.DB, store.Project, *herdr.Fake){
		"lead": func(_ *testing.T, _ *store.DB, _ store.Project, fake *herdr.Fake) {
			fake.SnapshotValue.Panes[0].Agent = ""
		},
		"worker": func(_ *testing.T, _ *store.DB, _ store.Project, fake *herdr.Fake) {
			fake.SnapshotValue.Panes[1].Agent = ""
		},
		"worker status unknown": func(_ *testing.T, _ *store.DB, _ store.Project, fake *herdr.Fake) {
			fake.SnapshotValue.Panes[1].AgentStatus = "unknown"
		},
		"worker status empty": func(_ *testing.T, _ *store.DB, _ store.Project, fake *herdr.Fake) {
			fake.SnapshotValue.Panes[1].AgentStatus = ""
		},
		// A failed relaunch can leave an agent that never started working.
		"worker retry pending": func(t *testing.T, db *store.DB, project store.Project, _ *herdr.Fake) {
			ctx := context.Background()
			task, err := db.Task(ctx, project.ID, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if claimed, err := db.ClaimTaskRecovery(ctx, task.ID, "new-generation", 0, 1, 3, 0, 0); err != nil || !claimed {
				t.Fatalf("claim recovery = %v, %v", claimed, err)
			}
			if err := db.FinishTaskRecovery(ctx, task, 1, 3, false, "prompt timed out", 0); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			home, db, project, fake := adoptionFixture(t)
			hold(t, db, project, fake)
			cfg, err := config.Load(home, project.Name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := testService(home, fake).reconcileProject(ctx, db, project, cfg, false); !errors.Is(err, errRecoveryHeld) {
				t.Fatalf("reconcile with %s = %v, want errRecoveryHeld", name, err)
			}
			if generation, err := db.ProjectServerStartedAt(ctx, project.ID); err != nil || generation != "old-generation" {
				t.Fatalf("generation = %q, %v; want the hold kept on old-generation", generation, err)
			}
		})
	}
}

func TestUpAllKeepsLiveLeadAndAdoptsGeneration(t *testing.T) {
	ctx := context.Background()
	home, db, project, fake := adoptionFixture(t)
	output := &bytes.Buffer{}
	cli := testService(home, fake).CLI()
	cli.Out, cli.ErrOut = output, output
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"up", "--all"}); code != 0 || !strings.Contains(output.String(), "state: restored") {
		t.Fatalf("up --all = %d: %s", code, output)
	}
	if count := fake.CallCount("agent.start") + fake.CallCount("agent.stop"); count != 0 {
		t.Fatalf("up --all restarted live agents (%d calls): %#v", count, fake.Calls)
	}
	if generation, err := db.ProjectServerStartedAt(ctx, project.ID); err != nil || generation != "new-generation" {
		t.Fatalf("generation = %q, %v; want new-generation adopted", generation, err)
	}
}
