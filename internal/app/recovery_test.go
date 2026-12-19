package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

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
		if call.Method == "agent.prompt" && call.Params["target"] == "w1:p1" && strings.Contains(call.Params["text"].(string), "posse up --instructions") {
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

type shellAfterInterruptAdapter struct{ *herdr.Fake }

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
	if !strings.Contains(output.String(), "restored[1]{project}:\n  beta") || !strings.Contains(output.String(), "failed_projects[1]") || !strings.Contains(output.String(), "alpha") || !strings.Contains(output.String(), "state: partial") {
		t.Fatalf("up --all did not isolate alpha's failure and restore beta: %s", output)
	}
	if adapter.CallCount("agent.start") != 0 {
		t.Fatalf("up --all restarted beta's running Lead: %#v", adapter.Calls)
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
