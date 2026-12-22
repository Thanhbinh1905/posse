package app

import (
	"bytes"
	"context"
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
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[lead]\nharness = \"pi\"\n"), 0o600); err != nil {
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

func TestObserveLeadAgentClearsSessionOwnedByAnotherHarness(t *testing.T) {
	ctx := context.Background()
	_, db, project := restoreFixture(t)
	if err := db.SetProjectLeadAgent(ctx, project.ID, store.LeadAgent{Kind: "claude", Session: "codex-session"}); err != nil {
		t.Fatal(err)
	}
	snapshot := herdr.Snapshot{Panes: []herdr.Pane{{
		PaneID: project.LeadPaneID, WorkspaceID: project.HerdrWorkspaceID, Agent: "claude", AgentStatus: "working",
		AgentSession: []byte(`{"agent":"codex","kind":"id","source":"herdr:codex","value":"codex-session"}`),
	}}}
	if err := observeLeadAgent(ctx, db, project, snapshot); err != nil {
		t.Fatal(err)
	}
	recorded, err := db.ProjectLeadAgent(ctx, project.ID)
	if err != nil || recorded != (store.LeadAgent{Kind: "claude"}) {
		t.Fatalf("observed Lead = %+v, %v; want Claude with no session", recorded, err)
	}
}

func writeClaudeLeadTranscript(t *testing.T, session string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-project.with_symbol")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeLeadSessionLookup(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	writeClaudeLeadTranscript(t, "valid-session")
	for _, test := range []struct {
		session string
		want    bool
	}{{"valid-session", true}, {"missing-session", false}, {filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-project.with_symbol", "valid-session.jsonl"), true}} {
		if got := claudeLeadSessionExists(test.session); got != test.want {
			t.Errorf("session %q exists = %t, want %t", test.session, got, test.want)
		}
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
	writeClaudeLeadTranscript(t, "claude-session-1")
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
	output := &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, output
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"up", "--all"}); code != 0 || !strings.Contains(output.String(), "state: restored") {
		t.Fatalf("up --all = %d: %s", code, output)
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
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[lead]\nharness = \"pi\"\n\n[up]\nprojects = "+upProjects+"\n"), 0o600); err != nil {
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

func TestUpAllWithoutUpProjectsRestoresEveryProject(t *testing.T) {
	output, fake := upAllWithUpProjects(t, "")
	if fake.CallCount("agent.start") != 1 || !strings.Contains(output, "restored[1]") || strings.Contains(output, "skipped_projects") {
		t.Fatalf("up --all without up.projects did not restore every Project: agent.start=%d %s", fake.CallCount("agent.start"), output)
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
	got := launch.withResume("codex", config.Kind{ResumeArgs: []string{"resume", "{session}"}}, "thread-1").Args
	if !equalStrings(got, []string{"--sandbox", "danger-full-access", "resume", "thread-1", codexOpeningPrompt}) {
		t.Fatalf("Codex resume argv = %#v", got)
	}
	if got := launch.withResume("codex", config.Kind{ResumeArgs: []string{"resume", "{session}"}}, "").Args; !equalStrings(got, launch.Args) {
		t.Fatalf("no session changed argv: %#v", got)
	}
}
