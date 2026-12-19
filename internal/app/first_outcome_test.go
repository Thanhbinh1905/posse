package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type firstOutcomeFixture struct {
	root, home, repo, brief string
	service                 *Service
	fake                    *herdr.Fake
	db                      *store.DB
	project                 store.Project
}

func newFirstOutcomeFixture(t *testing.T) firstOutcomeFixture {
	t.Helper()
	root := t.TempDir()
	home, repo := filepath.Join(root, "posse"), filepath.Join(root, "repo")
	initRepo(t, repo)
	setupFollowupAgentPath(t, "pi")
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("POSSE_HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(root, "pi"))
	if err := os.MkdirAll(filepath.Join(root, "pi"), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	project, err = db.ProjectByID(context.Background(), project.ID)
	if err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{
		Workspaces: []herdr.Workspace{{WorkspaceID: "w1", Label: "Lead:shop"}},
		Panes:      []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "pi", AgentStatus: "idle", Focused: true}},
		Agents:     []herdr.Agent{{PaneID: "w1:p1", Kind: "pi"}},
	}
	fake.Results["server.agent_manifests"] = json.RawMessage(`{"agents":[{"kind":"pi","available":true}]}`)
	fake.Results["agent.get"] = json.RawMessage(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	fake.RunOut["plugin list --json"] = []byte(`{"plugins":[]}`)
	fake.RunOut["integration status"] = []byte("pi: installed\n")
	fake.RunOut["plugin log list --plugin posse.herdr"] = []byte(`{}`)
	brief := filepath.Join(root, "brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: First outcome\ndone_when: verified\n---\nMake a change.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	return firstOutcomeFixture{root: root, home: home, repo: repo, brief: brief, service: testService(home, fake), fake: fake, db: db, project: project}
}

func outcomeCLI(t *testing.T, service *Service, wantCode int, args ...string) string {
	t.Helper()
	code, output := runCLI(t, service, args...)
	if code != wantCode {
		t.Fatalf("%v exit=%d want=%d:\n%s", args, code, wantCode, output)
	}
	return output
}

func TestFirstOutcomeUpKindSelection(t *testing.T) {
	for _, tc := range []struct {
		name, manifests, flag, kind, source string
		code                                int
	}{
		{name: "sole", manifests: `{"agents":[{"kind":"pi","available":true}]}`, kind: "pi", source: "only available kind"},
		{name: "PATH fallback", manifests: `{}`, kind: "pi", source: "only available kind"},
		{name: "several", manifests: `{"agents":[{"kind":"pi"},{"kind":"codex"}]}`, code: 1},
		{name: "flag wins", manifests: `{"agents":[{"kind":"pi"},{"kind":"codex"}]}`, flag: "--pi", kind: "pi", source: "flag"},
		{name: "none", manifests: `{"agents":[]}`, code: 1},
		{name: "configured wins", manifests: `{"agents":[{"kind":"pi"},{"kind":"codex"}]}`, kind: "pi", source: "lead.kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFirstOutcomeFixture(t)
			if tc.name == "none" {
				setupFollowupAgentPath(t)
			} else if tc.name != "sole" && tc.name != "PATH fallback" {
				setupFollowupAgentPath(t, "pi", "codex")
			}
			if tc.name == "configured wins" {
				outcomeCLI(t, f.service, 0, "config", "set", "lead.kind", "pi")
			}
			before, _ := os.ReadFile(filepath.Join(f.home, "config.toml"))
			f.fake.Results["server.agent_manifests"] = json.RawMessage(tc.manifests)
			f.fake.SnapshotValue.Panes[0].Agent = ""
			f.fake.SnapshotValue.Agents = nil
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", "w1:p1")
			t.Setenv("HERDR_WORKSPACE_ID", "w1")
			args := []string{"up", "--yes", "--json"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			output := outcomeCLI(t, f.service, tc.code, args...)
			if tc.code != 0 {
				if !strings.Contains(output, "lead_kind_required") {
					t.Fatal(output)
				}
				if tc.name == "several" && (!strings.Contains(output, "pi") || !strings.Contains(output, "codex")) {
					t.Fatal(output)
				}
				if f.service.pendingLead != nil {
					t.Fatal("ambiguous up scheduled a Lead")
				}
			} else {
				if !strings.Contains(output, tc.source) || f.service.pendingLead == nil || f.service.pendingLead.Kind != tc.kind {
					t.Fatalf("selection: %s %#v", output, f.service.pendingLead)
				}
				for _, code := range []string{"autonomy_ask", "machine_setup"} {
					if !strings.Contains(output, code) {
						t.Fatalf("up missing %s: %s", code, output)
					}
				}
				instructions, err := os.ReadFile(filepath.Join(f.home, "projects", "shop", "lead.md"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(instructions), "autonomy_ask") {
					t.Fatalf("startup readiness absent: %s", instructions)
				}
			}
			after, _ := os.ReadFile(filepath.Join(f.home, "config.toml"))
			if !bytes.Equal(before, after) {
				t.Fatalf("up persisted its selection: %s", after)
			}
		})
	}
}

func TestFirstOutcomeConfiguredCursorUsesMappedCLI(t *testing.T) {
	f := newFirstOutcomeFixture(t)
	setupFollowupAgentPath(t, "cursor-agent")
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("[kinds.cursor]\nnotice_delivery='prompt'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	f.fake.Results["server.agent_manifests"] = json.RawMessage(`{}`)
	f.fake.SnapshotValue.Panes[0].Agent = ""
	f.fake.SnapshotValue.Agents = nil
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	output := outcomeCLI(t, f.service, 0, "up", "--yes", "--json")
	if f.service.pendingLead == nil || f.service.pendingLead.Kind != "cursor" || !strings.Contains(output, "only available kind") {
		t.Fatalf("selection: %s %#v", output, f.service.pendingLead)
	}
}

func TestFirstOutcomeUpRefusesNoMistakesConfigWithItsReplacement(t *testing.T) {
	f := newFirstOutcomeFixture(t)
	projectConfig := filepath.Join(f.home, "projects", f.project.Name, "config.toml")
	if err := os.MkdirAll(filepath.Dir(projectConfig), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectConfig, []byte("[defaults]\ndelivery='no-mistakes'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	output := outcomeCLI(t, f.service, 1, "up", "--pi", "--json")
	for _, want := range []string{"config_migration_required", projectConfig + ": defaults.delivery: no-mistakes was removed; use pr", "posse config set defaults.delivery pr --project " + f.project.Name} {
		if !strings.Contains(output, want) {
			t.Fatalf("up omitted %q: %s", want, output)
		}
	}
}

func TestFirstOutcomeDispatchAndStartWarnOnBriefSkillsTheRoleDoesNotLoad(t *testing.T) {
	f := newFirstOutcomeFixture(t)
	outcomeCLI(t, f.service, 0, "config", "set", "defaults.delivery", "local", "--project", "shop")
	outcomeCLI(t, f.service, 0, "config", "set", "skills.change", `["posse-deslop"]`)
	if err := os.WriteFile(f.brief, []byte("---\ntype: change\ntitle: First outcome\ndone_when: verified\n---\nFollow the `posse-research` skill, then `posse-deslop`, `posse-better-each-day` and `posse-launch-skills`. Repeat: posse-research.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.fake.BeforeCall = func(method string) {
		if method == "agent.start" && len(f.fake.SnapshotValue.Panes) == 1 {
			f.fake.SnapshotValue.Panes = append(f.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "fake:child:p1", WorkspaceID: "fake:child", Label: "posse:shop:t1", Agent: "pi", AgentStatus: "working"})
		}
	}
	const warning = "Brief names skill posse-research, which the change role does not load"
	for _, command := range []string{"start"} {
		output := outcomeCLI(t, f.service, 0, command, "--brief", f.brief, "--name", "skill-warning")
		if strings.Count(output, warning) != 1 {
			t.Fatalf("%s output lacks one warning %q:\n%s", command, warning, output)
		}
		for _, loaded := range []string{"skill posse-deslop", "skill posse-better-each-day", "skill posse-launch-skills"} {
			if strings.Contains(output, loaded) {
				t.Fatalf("%s warned about %s:\n%s", command, loaded, output)
			}
		}
	}
}

func TestRelaunchPreservesUnpublishedCommit(t *testing.T) {
	f := newFirstOutcomeFixture(t)
	outcomeCLI(t, f.service, 0, "config", "set", "defaults.delivery", "local", "--project", "shop")
	f.fake.BeforeCall = func(method string) {
		if method == "agent.start" && len(f.fake.SnapshotValue.Panes) == 1 {
			f.fake.SnapshotValue.Panes = append(f.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "fake:child:p1", WorkspaceID: "fake:child", Label: "posse:shop:t1", Agent: "pi", AgentStatus: "working"})
		}
	}
	outcomeCLI(t, f.service, 0, "start", "--brief", f.brief, "--name", "author-progress")
	task, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	progress := filepath.Join(task.WorktreePath, "progress.txt")
	if err := os.WriteFile(progress, []byte("committed progress\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, task.WorktreePath, "add", "progress.txt")
	gitTest(t, task.WorktreePath, "commit", "-m", "save unpublished progress")
	head, err := gitOutput(context.Background(), task.WorktreePath, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	outcomeCLI(t, f.service, 0, "relaunch", "t1")

	relaunched, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || legacyState(relaunched) != stateWorking || relaunched.WorktreePath != task.WorktreePath {
		t.Fatalf("relaunch did not keep the Task checkout: %#v, %v", relaunched, err)
	}
	if got, err := gitOutput(context.Background(), task.WorktreePath, "rev-parse", "HEAD"); err != nil || got != head {
		t.Fatalf("relaunch changed committed progress head: got=%s want=%s err=%v", got, head, err)
	}
}

func TestFirstOutcomeImplicitStartRelaunchAndRecovery(t *testing.T) {
	f := newFirstOutcomeFixture(t)
	// This fixture has no origin, so Change delivery must be local.
	outcomeCLI(t, f.service, 0, "config", "set", "defaults.delivery", "local", "--project", "shop")
	f.fake.BeforeCall = func(method string) {
		if method == "agent.start" && len(f.fake.SnapshotValue.Panes) == 1 {
			f.fake.SnapshotValue.Panes = append(f.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "fake:child:p1", WorkspaceID: "fake:child", Label: "posse:shop:t1", Agent: "pi", AgentStatus: "working"})
		}
	}
	output := outcomeCLI(t, f.service, 0, "start", "--brief", f.brief, "--name", "first-outcome")
	if !strings.Contains(output, "implicit:pi") {
		t.Fatal(output)
	}
	task, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if task.Profile != "implicit:pi" || task.DispatchRule != "implicit: lead kind" || legacyState(task) != stateWorking {
		t.Fatalf("Task: %#v", task)
	}
	// Changing the Lead and adding rules must not change the already resolved Worker.
	outcomeCLI(t, f.service, 0, "config", "set", "lead.kind", "codex")
	outcomeCLI(t, f.service, 0, "config", "set", "profiles.routing.kind", "codex")
	outcomeCLI(t, f.service, 0, "config", "set", "dispatch", "[{type='change', use='routing'}]")
	output = outcomeCLI(t, f.service, 0, "relaunch", "t1")
	if !strings.Contains(output, "state: active") {
		t.Fatal(output)
	}
	// Recover a missing Worker pane using the same persisted implicit kind.
	f.fake.SnapshotValue.Panes = f.fake.SnapshotValue.Panes[:1]
	outcomeCLI(t, f.service, 0, "relaunch", "t1")
	for _, call := range f.fake.Calls {
		if call.Method == "agent.start" {
			if call.Params["kind"] != "pi" {
				t.Fatalf("relaunch changed implicit kind: %#v", call)
			}
			for _, arg := range call.Params["args"].([]string) {
				if arg == "--model" || arg == "--thinking" {
					t.Fatalf("implicit Profile supplied model/effort: %#v", call)
				}
			}
		}
	}
	updated, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Profile != task.Profile || updated.DispatchRule != task.DispatchRule || updated.WorktreePath != task.WorktreePath {
		t.Fatalf("resolution changed: %#v", updated)
	}
	outcomeCLI(t, f.service, 0, "config", "set", "profiles.named.kind", "codex")
	outcomeCLI(t, f.service, 0, "relaunch", "t1", "--profile", "named")
	updated, err = f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil || updated.Profile != "named" {
		t.Fatalf("explicit switch: %#v %v", updated, err)
	}
}

func TestFirstOutcomeReadinessRecomputed(t *testing.T) {
	previousTTL := forgeProbeCacheTTL
	forgeProbeCacheTTL = 10 * time.Second // Readiness consumes only fresh, already-resolved auth state.
	t.Cleanup(func() { forgeProbeCacheTTL = previousTTL })
	f := newFirstOutcomeFixture(t)
	bin := strings.Split(os.Getenv("PATH"), string(os.PathListSeparator))[0]
	for _, cli := range []string{"gh", "glab"} {
		script := "#!/bin/sh\n[ -e '" + filepath.Join(f.root, cli+"-ready") + "' ] && exit 0\nprintf 'repo not initialized\\n'\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, cli), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	// Skip root fetches in this auth-only fixture, so it never contacts a forge.
	if err := f.db.RecordCheckoutAttempt(context.Background(), f.project.ID, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.repo, "remote", "add", "origin", "https://github.com/example/project.git")
	check := func(want, absent []string) {
		t.Helper()
		for _, args := range [][]string{{"--json"}, {"up", "--instructions", "--json"}} {
			output := outcomeCLI(t, f.service, 0, args...)
			var result struct {
				Readiness []readinessGap `json:"readiness"`
			}
			if err := json.Unmarshal([]byte(output), &result); err != nil {
				t.Fatal(err)
			}
			codes := map[string]bool{}
			for _, gap := range result.Readiness {
				codes[gap.Code] = true
				if gap.Consequence == "" || gap.Fix == "" {
					t.Fatalf("incomplete gap: %#v", gap)
				}
			}
			for _, code := range want {
				if !codes[code] {
					t.Fatalf("%v missing %s: %s", args, code, output)
				}
			}
			for _, code := range absent {
				if codes[code] {
					t.Fatalf("%v retained %s: %s", args, code, output)
				}
			}
		}
	}
	check([]string{"forge_auth", "autonomy_ask", "machine_setup"}, nil)
	if err := os.WriteFile(filepath.Join(f.root, "gh-ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	outcomeCLI(t, f.service, 0, "config", "set", "defaults.merge_method", "merge", "--project", "shop")
	outcomeCLI(t, f.service, 0, "config", "set", "autonomy.yolo", "true", "--project", "shop", "--user-approved", "Grant standing fixture Autonomy")
	cfg, err := config.Load(f.home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cachedForgeProbe(context.Background(), f.repo, "github.com", cfg, "github"); err != nil {
		t.Fatal(err)
	}
	check([]string{"machine_setup"}, []string{"forge_auth", "autonomy_ask"})
	outcomeCLI(t, f.service, 0, "config", "set", "repositories.shop.forge", "gitlab", "--project", "shop")
	gitTest(t, f.repo, "remote", "set-url", "origin", "https://gitlab.example.com/group/project.git")
	output := outcomeCLI(t, f.service, 0, "--json")
	if !strings.Contains(output, "gitlab.example.com") || !strings.Contains(output, "unknown") {
		t.Fatal(output)
	}
	if err := os.WriteFile(filepath.Join(f.root, "glab-ready"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(f.home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cachedForgeProbe(context.Background(), f.repo, "gitlab.example.com", cfg, "gitlab"); err != nil {
		t.Fatal(err)
	}
	check([]string{"machine_setup"}, []string{"forge_auth"})
	// Applying machine setup is a User-shell action; fake its read-only Herdr responses.
	f.fake.RunOut["plugin link "+filepath.Join(f.home, "plugin", "herdr-plugin.toml")] = []byte(`{}`)
	outcomeCLI(t, f.service, 0, "update", "--integrations", "--binary", "/usr/bin/true")
	f.fake.RunOut["plugin list --json"] = []byte(`{"plugins":[{"id":"posse.herdr","path":"` + filepath.Join(f.home, "plugin", "herdr-plugin.toml") + `"}]}`)
	// Setup created the config with the recommended skills; the forge probe
	// cache is keyed by config, so resolve auth again for the new config.
	cfg, err = config.Load(f.home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cachedForgeProbe(context.Background(), f.repo, "gitlab.example.com", cfg, "gitlab"); err != nil {
		t.Fatal(err)
	}
	output = outcomeCLI(t, f.service, 0, "--json")
	if strings.Contains(output, `"readiness"`) {
		t.Fatalf("fully ready status retained readiness: %s", output)
	}
}

func TestFirstOutcomeInstructionsAndOptionalSetupAgree(t *testing.T) {
	f := newFirstOutcomeFixture(t)
	output := outcomeCLI(t, f.service, 0, "up", "--instructions")
	for _, rule := range []string{"Default workflow guidance", "lightest workflow", "one Change Brief and dispatch it directly", "Research Tasks, specifications, tickets and separate review Tasks are optional", "consequential questions", "Investigate repository facts before asking the User", "runtime obligations", "explicit User approval", "--user-approved", "one-off permission never becomes standing Autonomy", "deliverable", "verification", "permitted effects", "return conditions", "setup and personalization optional", "at most once", "language they write in", "lowkey", "posse config set preferences <lead|worker> --file <file>", "Workers cannot write preferences"} {
		if !strings.Contains(output, rule) {
			t.Fatalf("Lead missing %q: %s", rule, output)
		}
	}
	for _, personalProfile := range []string{"pi-luna", "pi-sol", "claude-sonnet", "claude-opus", "codex-sol"} {
		if strings.Contains(output, personalProfile) {
			t.Fatalf("Lead instructions hard-coded personal Profile %q: %s", personalProfile, output)
		}
	}
	cfg, err := config.Load(f.home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	composed, err := composeLeadInstructions(f.home, f.project, cfg, "pi", nil)
	if err != nil {
		t.Fatal(err)
	}
	text := composed.Text
	for _, personalProfile := range []string{"pi-luna", "pi-sol", "claude-sonnet", "claude-opus", "codex-sol"} {
		if strings.Contains(text, personalProfile) {
			t.Fatalf("Lead system prompt hard-coded personal Profile %q: %s", personalProfile, text)
		}
	}
	for _, rule := range []string{"Runtime obligations", leadLanguageRule(cfg)} {
		if !strings.Contains(text, rule) {
			t.Fatalf("system prompt omitted rule: %s", rule)
		}
	}
	for _, language := range []string{"en", "vi"} {
		outcomeCLI(t, f.service, 0, "config", "set", "identity.lead.language", language)
		output = outcomeCLI(t, f.service, 0, "up", "--instructions")
		if !strings.Contains(output, "explicitly configured language: "+language) {
			t.Fatal(output)
		}
	}
	outcomeCLI(t, f.service, 0, "config", "unset", "identity.lead.language")
	if output = outcomeCLI(t, f.service, 0, "up", "--instructions"); !strings.Contains(output, "language they write in") {
		t.Fatal(output)
	}
}
