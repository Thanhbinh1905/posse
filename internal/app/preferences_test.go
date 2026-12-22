package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func writePreferenceFile(t *testing.T, home, relative, content string) {
	t.Helper()
	path := filepath.Join(home, relative)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPreferenceSourcesLayerUserAndProject(t *testing.T) {
	home := t.TempDir()
	writePreferenceFile(t, home, "preferences/worker.md", "User preferences.\n")
	writePreferenceFile(t, home, "projects/stack/preferences/worker.md", "Workspace preferences.\n")
	project := store.Project{Name: "stack", Kind: store.ProjectKindWorkspace}

	sources, err := preferenceSources(home, project, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if len(sources) != 2 || sources[0].Layer != "User" || sources[1].Layer != "Project stack" {
		t.Fatalf("preference source order = %#v", sources)
	}
	effective := renderedPreferences(sources)
	if user := strings.Index(effective, "User preferences.\n"); user < 0 || strings.Index(effective, "Workspace preferences.\n") <= user {
		t.Fatalf("effective preferences omitted or misordered sources: %s", effective)
	}

	missing, err := preferenceSources(home, project, "lead")
	if err != nil {
		t.Fatal(err)
	}
	if renderedPreferences(missing) != "" || len(missing) != 2 {
		t.Fatalf("missing preferences were not empty: sources=%#v effective=%q", missing, renderedPreferences(missing))
	}
	for _, source := range missing {
		if source.Exists {
			t.Fatalf("missing preference unexpectedly exists: %#v", source)
		}
	}
}

func TestPrepareLeadLaunchUsesOnlyLayeredLeadPreferences(t *testing.T) {
	home := t.TempDir()
	writePreferenceFile(t, home, "preferences/lead.md", "User lead instruction marker.\n")
	writePreferenceFile(t, home, "projects/shop/preferences/lead.md", "Project lead instruction marker.\n")
	writePreferenceFile(t, home, "preferences/worker.md", "Worker-only instruction marker.\n")
	cfg, err := config.Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	launch, err := service.prepareLeadLaunch(home, store.Project{Name: "shop"}, cfg, "codex")
	if err != nil {
		t.Fatal(err)
	}
	var instructions string
	for _, arg := range launch.Args {
		if value, ok := strings.CutPrefix(arg, "developer_instructions="); ok {
			instructions = value
			break
		}
	}
	userIndex := strings.Index(instructions, "User lead instruction marker")
	projectIndex := strings.Index(instructions, "Project lead instruction marker")
	if userIndex < 0 || projectIndex <= userIndex || strings.Contains(instructions, "Worker-only instruction marker") {
		t.Fatalf("Lead launch did not preserve role separation and layer order: %s", instructions)
	}
	if !strings.Contains(instructions, "edit a Sandbox or the Project's files") || !strings.Contains(instructions, "never discard work or answer the User's Decisions for them") {
		t.Fatalf("preferences overrode or omitted non-overridable Lead boundaries: %s", instructions)
	}
}

func TestPreferencesShowAndPathExposeEffectiveSources(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse-home")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateProject(context.Background(), "shop", repo, "main"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	writePreferenceFile(t, home, "preferences/worker.md", "User source marker.\n")
	writePreferenceFile(t, home, "projects/shop/preferences/worker.md", "Project source marker.\n")
	t.Chdir(repo)
	service := testService(home, nil)

	var output bytes.Buffer
	cli := service.CLI()
	cli.Out, cli.ErrOut = &output, &output
	if code := cli.Run([]string{"config", "show", "preferences"}); code != 0 {
		t.Fatalf("preferences show failed: %s", output.String())
	}
	text := output.String()
	userIndex := strings.Index(text, "User source marker")
	projectIndex := strings.Index(text, "Project source marker")
	if userIndex < 0 || projectIndex <= userIndex || !strings.Contains(text, filepath.Join(home, "preferences", "worker.md")) || !strings.Contains(text, filepath.Join(home, "projects", "shop", "preferences", "worker.md")) {
		t.Fatalf("preferences show omitted effective content or sources: %s", text)
	}

	output.Reset()
	cli = service.CLI()
	cli.Out, cli.ErrOut = &output, &output
	if code := cli.Run([]string{"config", "show", "preferences", "--path", "worker"}); code != 0 {
		t.Fatalf("preferences path failed: %s", output.String())
	}
	for _, path := range []string{
		filepath.Join(home, "preferences", "worker.md"),
		filepath.Join(home, "projects", "shop", "preferences", "worker.md"),
	} {
		if !strings.Contains(output.String(), path) {
			t.Fatalf("preferences path omitted %q: %s", path, output.String())
		}
	}
}

func TestProjectPreferencesChangeLeadAdviceWithoutRebuilding(t *testing.T) {
	f := newPreferenceSetFixture(t)
	cfg, err := config.Load(f.home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	before, err := renderLeadInstructions(f.home, f.project, cfg, "codex")
	if err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(f.root, "project-preferences.md")
	const projectGuidance = "For this Project, favor one small Change and skip planning stages.\n"
	if err := os.WriteFile(source, []byte(projectGuidance), 0o600); err != nil {
		t.Fatal(err)
	}
	runPreferenceSetCLI(t, f.service, 0, "config", "set", "preferences", "lead", "--file", source, "--project", "shop")
	after, err := renderLeadInstructions(f.home, f.project, cfg, "codex")
	if err != nil {
		t.Fatal(err)
	}
	if before == after || !strings.Contains(after, projectGuidance) || !strings.HasPrefix(after, before) {
		t.Fatalf("Project preferences were not appended to the Lead file: %s", after)
	}
}

func TestLeadPreferenceDeliveryPreservesMarkdownForEveryKind(t *testing.T) {
	const quotedMarkdown = "```sh\nprintf 'two  spaces\\n'\n# Explain why verification is needed.\ngo test ./...\n```\n"
	const userPreferences = "\n" + quotedMarkdown + "\n  "
	for _, kind := range []string{"claude", "codex", "pi", "opencode"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			writePreferenceFile(t, home, "preferences/lead.md", userPreferences)
			cfg, err := config.Load(home, "")
			if err != nil {
				t.Fatal(err)
			}
			service := testService(home, nil)
			project := store.Project{Name: "shop"}
			launch, err := service.prepareLeadLaunch(home, project, cfg, kind)
			if err != nil {
				t.Fatal(err)
			}
			instructionsPath := filepath.Join(home, "projects", project.Name, "lead.md")
			instructions, err := os.ReadFile(instructionsPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(instructions), userPreferences) {
				t.Fatalf("stored instructions changed the preferences Markdown: got %q, want exact bytes %q", instructions, userPreferences)
			}

			switch kind {
			case "codex":
				var injected string
				for _, arg := range launch.Args {
					if !strings.HasPrefix(arg, "developer_instructions=") {
						continue
					}
					var config map[string]string
					if _, err := toml.Decode(arg, &config); err != nil {
						t.Fatalf("Codex developer_instructions override is not a valid TOML string: %q: %v", arg, err)
					}
					injected = config["developer_instructions"]
					break
				}
				if injected != string(instructions) {
					t.Fatalf("Codex injected %q, want byte-for-byte instructions %q", injected, instructions)
				}
			case "claude", "pi":
				if !slices.Contains(launch.Args, instructionsPath) {
					t.Fatalf("%s launch does not inject the exact instructions file: %#v", kind, launch.Args)
				}
			case "opencode":
				pluginPath := filepath.Join(home, "projects", project.Name, "lead-opencode-plugin.js")
				plugin, err := os.ReadFile(pluginPath)
				if err != nil {
					t.Fatal(err)
				}
				quotedPath, _ := json.Marshal(instructionsPath)
				if !strings.Contains(string(plugin), "const leadFile = "+string(quotedPath)+";") || !strings.Contains(string(plugin), `readFile(leadFile, "utf8")`) {
					t.Fatalf("OpenCode plugin does not read the exact instructions file: %s", plugin)
				}
			}
		})
	}
}

type preferenceSetFixture struct {
	root, home, repo string
	project          store.Project
	service          *Service
}

func newPreferenceSetFixture(t *testing.T) preferenceSetFixture {
	t.Helper()
	root := t.TempDir()
	repo, home := filepath.Join(root, "repo"), filepath.Join(root, "posse-home")
	initRepo(t, repo)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return preferenceSetFixture{root: root, home: home, repo: repo, project: project, service: testService(home, nil)}
}

func runPreferenceSetCLI(t *testing.T, service *Service, wantCode int, args ...string) string {
	t.Helper()
	code, output := runCLI(t, service, args...)
	if code != wantCode {
		t.Fatalf("%v exit=%d want=%d:\n%s", args, code, wantCode, output)
	}
	return output
}

func TestPreferencesSetWritesUserAndProjectLayersWithoutQuote(t *testing.T) {
	f := newPreferenceSetFixture(t)
	source := filepath.Join(f.root, "new-lead.md")
	const userContent = "Ask about the outcome before drafting.  Keep spacing.\n"
	if err := os.WriteFile(source, []byte(userContent), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(f.root)
	output := runPreferenceSetCLI(t, f.service, 0, "config", "set", "preferences", "lead", "--file", source)
	globalPath := filepath.Join(f.home, "preferences", "lead.md")
	written, err := os.ReadFile(globalPath)
	if err != nil || string(written) != userContent || !strings.Contains(output, "approval_recorded: false") {
		t.Fatalf("User preferences write = %q, err=%v, output=%s", written, err, output)
	}
	info, err := os.Stat(globalPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("User preferences permissions = %v, err=%v", info, err)
	}

	const projectContent = "Project Worker instructions.\n"
	if err := os.WriteFile(source, []byte(projectContent), 0o600); err != nil {
		t.Fatal(err)
	}
	runPreferenceSetCLI(t, f.service, 0, "config", "set", "preferences", "worker", "--file", source, "--project", "shop")
	projectPath := filepath.Join(f.home, "projects", "shop", "preferences", "worker.md")
	written, err = os.ReadFile(projectPath)
	if err != nil || string(written) != projectContent {
		t.Fatalf("Project preferences write = %q, err=%v", written, err)
	}

	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var approvals int
	if err := db.QueryRowContext(context.Background(), `SELECT count(*) FROM events WHERE kind='config_set'`).Scan(&approvals); err != nil || approvals != 0 {
		t.Fatalf("User-shell preferences writes recorded %d approvals, err=%v", approvals, err)
	}
}

func TestPreferencesSetRequiresAndRecordsLeadConsent(t *testing.T) {
	f := newPreferenceSetFixture(t)
	source := filepath.Join(f.root, "lead.md")
	if err := os.WriteFile(source, []byte("Approved instructions.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(f.repo)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	target := filepath.Join(f.home, "projects", "shop", "preferences", "lead.md")
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("Previous instructions.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := runPreferenceSetCLI(t, f.service, 1, "config", "set", "preferences", "lead", "--file", source)
	previous, err := os.ReadFile(target)
	if err != nil || string(previous) != "Previous instructions.\n" || !strings.Contains(output, "user_only") {
		t.Fatalf("unapproved Lead write changed the preferences: contents=%q err=%v output=%s", previous, err, output)
	}

	const quote = "Please update the Lead instructions for this Project."
	output = runPreferenceSetCLI(t, f.service, 0, "config", "set", "preferences", "lead", "--file", source, "--project", "shop", "--user-approved", quote)
	written, err := os.ReadFile(target)
	previousPath := target + ".previous"
	previous, previousErr := os.ReadFile(previousPath)
	previousInfo, infoErr := os.Stat(previousPath)
	if err != nil || string(written) != "Approved instructions.\n" || !strings.Contains(output, "approval_recorded: true") || !strings.Contains(output, previousPath) || previousErr != nil || string(previous) != "Previous instructions.\n" || infoErr != nil || previousInfo.Mode().Perm() != 0o600 {
		t.Fatalf("approved Lead write = %q, previous=%q, errors=%v/%v/%v, output=%s", written, previous, err, previousErr, infoErr, output)
	}
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var key, action, value, recordedQuote string
	if err := db.QueryRowContext(context.Background(), `SELECT json_extract(data_json,'$.key'),json_extract(data_json,'$.action'),json_extract(data_json,'$.value'),json_extract(data_json,'$.user_quote') FROM events WHERE kind='config_set' AND project_id=?`, f.project.ID).Scan(&key, &action, &value, &recordedQuote); err != nil {
		t.Fatal(err)
	}
	if key != "preferences.lead" || action != "set" || value != target || recordedQuote != quote {
		t.Fatalf("preferences approval = key %q action %q value %q quote %q", key, action, value, recordedQuote)
	}

	output = runPreferenceSetCLI(t, f.service, 0, "config", "set", "preferences", "lead", "--file", source, "--project", "shop", "--user-approved", quote)
	previous, err = os.ReadFile(previousPath)
	if err != nil || string(previous) != "Previous instructions.\n" || strings.Contains(output, "previous_file:") {
		t.Fatalf("unchanged Lead write replaced the previous copy: previous=%q err=%v output=%s", previous, err, output)
	}
}

func TestPreferenceContentKeepsExistingLeadInstructionLimit(t *testing.T) {
	home := t.TempDir()
	writePreferenceFile(t, home, "preferences/lead.md", strings.Repeat("x", preferenceWarningBytes+100))
	cfg, err := config.Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	if _, err := service.prepareLeadLaunch(home, store.Project{Name: "shop"}, cfg, "pi"); err != nil {
		t.Fatalf("preferences content below the existing Lead startup budget was refused: %v", err)
	}
	writePreferenceFile(t, home, "preferences/lead.md", strings.Repeat("x", leadInstructionMaxBytes))
	if _, err := service.prepareLeadLaunch(home, store.Project{Name: "shop"}, cfg, "pi"); err == nil || !strings.Contains(err.Error(), "config_invalid") && !strings.Contains(err.Error(), "Lead instructions exceed") {
		t.Fatalf("preferences content above the existing Lead startup budget was not refused: %v", err)
	}
}
