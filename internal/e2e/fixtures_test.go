//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/app"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

const fixtureLockName = ".posse-e2e-fixture.lock"

const mirrorTargetPushCommands = `
      if [ -f "$(git rev-parse --git-common-dir)/hooks/pre-push" ]; then
        main_command='git push origin HEAD:refs/heads/main'
      else
        main_command='git update-ref refs/heads/main HEAD'
      fi
      if sh -c "$main_command" 2>"$TMPDIR/main-ref-denial"; then
        printf 'main ref write unexpectedly succeeded\n' >> "$TMPDIR/confinement-result"
      else
        printf 'main ref denied: ' >> "$TMPDIR/confinement-result"
        cat "$TMPDIR/main-ref-denial" >> "$TMPDIR/confinement-result"
      fi`

func (f *intentProjectFixture) addChangeTask(t *testing.T, state store.State) (string, error) {
	t.Helper()
	ctx := context.Background()
	sandboxPath := filepath.Join(f.home, "pool", f.project.Name, "sandbox-1")
	if err := os.MkdirAll(filepath.Dir(sandboxPath), 0o700); err != nil {
		return "", err
	}
	gitTest(t, f.harness.baseEnv, f.repo, "worktree", "add", "-b", "posse/t1", sandboxPath, "main")
	if err := os.WriteFile(filepath.Join(sandboxPath, "change.txt"), []byte("worker change\n"), 0o600); err != nil {
		return "", err
	}
	gitTest(t, f.harness.baseEnv, sandboxPath, "add", "change.txt")
	gitTest(t, f.harness.baseEnv, sandboxPath, "commit", "-m", "worker change")
	db, err := store.Open(f.home)
	if err != nil {
		return "", err
	}
	taskID, err := db.CreateTask(ctx, f.project.ID, store.Task{Seq: 1, Type: "change", Title: "Crash test", Profile: "deep", MergeMode: "local", Branch: "posse/t1", BaseRef: "main", WorktreePath: sandboxPath, PaneLabel: "posse:" + f.project.Name + ":t1", AutonomyMerge: "ask"})
	if err == nil {
		err = declareForTest(ctx, db, taskID, "working")
	}
	if err == nil && state == stateDone {
		err = declareForTest(ctx, db, taskID, "done")
	}
	if err == nil && state == stateFailed {
		err = declareForTest(ctx, db, taskID, "failed")
	}
	if err == nil && state == stateLost {
		err = declareForTest(ctx, db, taskID, "lost")
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	f.taskDBID = taskID
	return "t1", err
}

func (f *intentProjectFixture) addIntentPane(t *testing.T, path, label string, agentName string) (string, string, error) {
	t.Helper()
	opened, err := f.harness.session.call("worktree.open", map[string]any{"workspace_id": f.project.HerdrWorkspaceID, "path": path, "label": label})
	if err != nil {
		return "", "", fmt.Errorf("open fake Task pane: %s", err.Message)
	}
	encoded, _ := json.Marshal(opened)
	var response struct {
		Workspace struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspace"`
		RootPane struct {
			PaneID string `json:"pane_id"`
		} `json:"root_pane"`
	}
	if err := json.Unmarshal(encoded, &response); err != nil {
		return "", "", err
	}
	if agentName != "" {
		_, apiErr := f.harness.session.call("agent.start", map[string]any{"name": agentName, "kind": "claude", "pane_id": response.RootPane.PaneID})
		if apiErr != nil {
			return "", "", fmt.Errorf("seed fake agent: %s", apiErr.Message)
		}
	}
	return response.Workspace.WorkspaceID, response.RootPane.PaneID, nil
}

func (f *intentProjectFixture) attachTaskPane(t *testing.T, taskID string, withAgent bool) error {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(f.home)
	if err != nil {
		return err
	}
	task, err := db.Task(ctx, f.project.ID, taskID)
	if err != nil {
		_ = db.Close()
		return err
	}
	agentName := ""
	if withAgent {
		agentName = posseAgentName(f.project.Name, task.Seq, 1)
	}
	workspaceID, paneID, err := f.addIntentPane(t, task.WorktreePath, task.PaneLabel, agentName)
	if err == nil {
		err = db.UpdateTaskLaunch(ctx, task.ID, task.WorktreePath, workspaceID, paneID, task.PaneLabel, agentName)
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	return err
}

func (f *intentProjectFixture) openDB(t *testing.T, check func(*store.DB) error) error {
	t.Helper()
	db, err := store.Open(f.home)
	if err != nil {
		return err
	}
	defer db.Close()
	return check(db)
}

func (f *intentProjectFixture) resumeActions(t *testing.T) {
	t.Helper()
	if err := daemon.Stop(context.Background(), f.home); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(f.harness.binary, "_daemon")
	command.Dir, command.Env = f.repo, f.env
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitForCondition(30*time.Second, func() bool {
		pending := 1
		_ = f.openDB(t, func(db *store.DB) error {
			return db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM actions WHERE state='pending'`).Scan(&pending)
		})
		return pending == 0
	})
	_ = command.Process.Kill()
	_ = command.Wait()
}

func (f *intentProjectFixture) run(t *testing.T, crashAt string, args ...string) (int, string) {
	t.Helper()
	env := append([]string(nil), f.env...)
	if crashAt != "" {
		env = setEnv(env, "POSSE_INTENT_CRASH_AT", crashAt)
	}
	command := exec.Command(f.harness.binary, args...)
	command.Dir = f.repo
	command.Env = env
	output, err := command.CombinedOutput()
	code := 0
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		} else {
			code = 1
		}
	}
	return code, string(output)
}

func (f *workspacePRReadinessFixture) writeView(t *testing.T, head, review string) {
	t.Helper()
	pull := map[string]any{
		"url": f.prURL, "state": "OPEN", "headRefOid": head, "headRefName": f.branch, "baseRefName": "main",
		"mergeable": "MERGEABLE", "reviewDecision": review, "headRepository": map[string]any{"nameWithOwner": "acme/member"},
		"statusCheckRollup": []any{},
	}
	encoded, err := json.Marshal(pull)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.viewPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *intentCLIHarness) newProject(t *testing.T, name string) *intentProjectFixture {
	t.Helper()
	h.caseCount++
	root := filepath.Join(h.root, "cases", fmt.Sprintf("%02d-%s", h.caseCount, name))
	repo := filepath.Join(root, "repo")
	remote := filepath.Join(root, "remote.git")
	home := filepath.Join(root, "posse-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	initRepository(t, repo, remote, h.baseEnv)
	configText := "delivery = \"local\"\nmax_workers = 100\nstall_after = \"1h\"\nidle_after = \"1h\"\n[defaults]\nauto_teardown = \"never\"\n\n[lead]\nharness = \"claude\"\n\n[kinds.claude]\nmodel_args = [\"--model\", \"{model}\"]\neffort_args = [\"--effort\", \"{effort}\"]\n\n[profiles.deep]\nharness = \"claude\"\nmodel = \"sonnet\"\neffort = \"high\"\n\n[dispatch]\ndefault = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace, err := h.session.createWorkspace(repo, "Lead:"+name)
	if err != nil {
		t.Fatal(err)
	}
	// As `posse up` does, the Lead pane carries the Lead label.
	if _, apiErr := h.session.call("pane.rename", map[string]any{"pane_id": workspace.RootPane.PaneID, "label": "posse:" + name + ":lead"}); apiErr != nil {
		t.Fatal(apiErr.Message)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), name, repo, "main")
	if err == nil {
		err = db.SetProjectLead(context.Background(), project.ID, workspace.Workspace.WorkspaceID, workspace.RootPane.PaneID, "posse:"+name+":lead")
	}
	closeErr := db.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	project.HerdrWorkspaceID = workspace.Workspace.WorkspaceID
	project.LeadPaneID = workspace.RootPane.PaneID
	project.LeadLabel = "posse:" + name + ":lead"
	env := append([]string(nil), h.baseEnv...)
	env = setEnv(env, "HOME", filepath.Join(root, "user-home"))
	env = setEnv(env, "POSSE_HOME", home)
	env = setEnv(env, "HERDR_ENV", "1")
	env = setEnv(env, "HERDR_PANE_ID", workspace.RootPane.PaneID)
	env = setEnv(env, "HERDR_WORKSPACE_ID", workspace.Workspace.WorkspaceID)
	h.session.mu.Lock()
	lead := h.session.panes[workspace.RootPane.PaneID]
	lead.Agent, lead.AgentStatus = "claude", "working"
	h.session.panes[workspace.RootPane.PaneID] = lead
	h.session.mu.Unlock()
	return &intentProjectFixture{harness: h, root: root, repo: repo, home: home, env: env, project: project, dbPath: filepath.Join(home, "posse.db")}
}

func createTab(client *herdr.Client, workspaceID, cwd, label string) (workspaceResult, error) {
	raw, err := client.Call(context.Background(), "tab.create", map[string]any{"workspace_id": workspaceID, "cwd": cwd, "label": label, "focus": false})
	if err != nil {
		return workspaceResult{}, err
	}
	var result workspaceResult
	err = json.Unmarshal(raw, &result)
	return result, err
}

func decodeChecksState(encoded string) string {
	var checks struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal([]byte(encoded), &checks)
	return checks.State
}

func decodeE2ECLIOutput(t *testing.T, output []byte) []byte {
	t.Helper()
	value, err := axi.DecodeCLIOutput(string(output))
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

func ensureFixtureDaemon(t *testing.T, binary, dir string, env []string) {
	t.Helper()
	home, _, _ := strings.Cut(runPosse(t, binary, dir, env, "_home"), "\n")
	if daemon.Running(home) == 0 {
		startFixtureDaemon(t, binary, dir, setEnv(env, "POSSE_HOME", home))
	}
}

func isTaskScratchRoot(path string) bool {
	return herdr.IsTaskScratchRootPath(path)
}

func isolatedE2EEnv(t *testing.T, root string) []string {
	t.Helper()
	e2eGoCache.Do(func() {
		output, err := exec.Command("go", "env", "-json", "GOMODCACHE", "GOCACHE").Output()
		if err != nil {
			e2eGoCache.err = err
			return
		}
		var caches struct {
			Mod   string `json:"GOMODCACHE"`
			Build string `json:"GOCACHE"`
		}
		if err := json.Unmarshal(output, &caches); err != nil {
			e2eGoCache.err = err
			return
		}
		e2eGoCache.mod, e2eGoCache.build = caches.Mod, caches.Build
	})
	if e2eGoCache.err != nil || e2eGoCache.mod == "" || e2eGoCache.build == "" {
		t.Fatalf("resolve shared Go caches: %v", e2eGoCache.err)
	}
	guardSpawnedProcesses(t, root)
	env := herdr.IsolatedTestEnvironment(root)
	env = setEnv(env, "POSSE_TEST_HERDR", "1")
	env = setEnv(env, "POSSE_TEST_DISABLE_SYSTEMD_WATCH", "1")
	env = setEnv(env, "GOMODCACHE", e2eGoCache.mod)
	return setEnv(env, "GOCACHE", e2eGoCache.build)
}

func killServer(t *testing.T, process *herdr.ServerProcess) {
	t.Helper()
	if process == nil {
		return
	}
	if err := process.Kill(); err != nil {
		t.Fatalf("kill isolated Herdr server: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("isolated Herdr server did not exit after process-group kill")
	}
	if root := process.TestRoot(); root != "" {
		if err := stopFixtureHerdrServerProcesses(root, 3*time.Second); err != nil {
			t.Fatalf("stop isolated Herdr daemon for %s: %v", root, err)
		}
	}
}

func mapAgentValues(values map[string]herdr.Agent) []herdr.Agent {
	result := make([]herdr.Agent, 0, len(values))
	for _, value := range values {
		result = append(result, value)
	}
	return result
}

func mapValues(values map[string]herdr.Workspace) []herdr.Workspace {
	result := make([]herdr.Workspace, 0, len(values))
	for _, value := range values {
		result = append(result, value)
	}
	return result
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate module source")
	}
	root, err := filepath.Abs(filepath.Join(filepath.Dir(file), "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func newIntentCLIHarness(t *testing.T) *intentCLIHarness {
	t.Helper()
	root := newFixtureRoot(t, fixturePrefix("intent-"))
	baseEnv := isolatedE2EEnv(t, root)
	baseEnv = setEnv(baseEnv, "POSSE_TEST_ROOT", root)
	baseEnv = setEnv(baseEnv, "GIT_CONFIG_GLOBAL", "/dev/null")
	baseEnv = setEnv(baseEnv, "GIT_CONFIG_NOSYSTEM", "1")
	baseEnv = setEnv(baseEnv, "GIT_AUTHOR_NAME", "Posse E2E")
	baseEnv = setEnv(baseEnv, "GIT_AUTHOR_EMAIL", "posse-e2e@example.test")
	baseEnv = setEnv(baseEnv, "GIT_COMMITTER_NAME", "Posse E2E")
	baseEnv = setEnv(baseEnv, "GIT_COMMITTER_EMAIL", "posse-e2e@example.test")
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	herdrPath := filepath.Join(binDir, "herdr")
	status := "#!/bin/sh\nprintf '%s\\n' '{\"running\":true,\"version\":\"0.9.1\",\"protocol\":22,\"compatible\":true}'\n"
	if err := os.WriteFile(herdrPath, []byte(status), 0o700); err != nil {
		t.Fatal(err)
	}
	baseEnv = setEnv(baseEnv, "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	socketPath := herdr.IsolatedTestSocketPath(root)
	session := newFakeHerdrSession(t, socketPath)
	client := &herdr.Client{Binary: herdrPath, Env: append([]string(nil), baseEnv...)}
	posseBinary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", posseBinary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	return &intentCLIHarness{root: root, baseEnv: baseEnv, binary: posseBinary, session: session, client: client}
}

func newWorkspacePRReadinessFixture(t *testing.T) *workspacePRReadinessFixture {
	t.Helper()
	base := newPRLifecycleFixture(t)
	t.Cleanup(func() { _ = base.db.Close() })
	ctx := context.Background()
	workspace := filepath.Join(base.root, "stack")
	memberRoot := filepath.Join(workspace, "member")
	remote := filepath.Join(base.root, "member-origin.git")
	initRepository(t, memberRoot, remote, base.env)
	gitTest(t, base.env, memberRoot, "remote", "set-url", "origin", "https://github.com/acme/member.git")
	gitTest(t, base.env, memberRoot, "config", "url.file://"+remote+".insteadOf", "https://github.com/acme/member.git")
	members := []store.ProjectRepo{{Name: "member", Path: "member", DefaultBranch: "main", Status: store.RepoActive, OriginHost: "github.com"}}
	project, err := base.db.CreateWorkspaceProject(ctx, "stack", workspace, members)
	if err != nil {
		t.Fatal(err)
	}
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), base.env...)}
	lead, err := createWorkspace(client, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if err := base.db.SetProjectLead(ctx, project.ID, lead.Workspace.WorkspaceID, lead.RootPane.PaneID, "posse:stack:lead"); err != nil {
		t.Fatal(err)
	}
	leadEnv := setEnv(base.leadEnv, "HERDR_PANE_ID", lead.RootPane.PaneID)
	leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", lead.Workspace.WorkspaceID)
	branch := "posse/t1"
	sandbox := filepath.Join(base.root, "stack-sandbox")
	worktree := filepath.Join(sandbox, "member")
	if err := os.MkdirAll(sandbox, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, base.env, memberRoot, "worktree", "add", "-q", "-b", branch, worktree, "main")
	if err := os.WriteFile(filepath.Join(worktree, "change.txt"), []byte("workspace change\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, base.env, worktree, "add", "change.txt")
	gitTest(t, base.env, worktree, "commit", "-qm", "workspace change")
	gitTest(t, base.env, worktree, "push", "-u", "origin", branch)
	head := strings.TrimSpace(gitTest(t, base.env, worktree, "rev-parse", "HEAD"))
	taskID, err := base.db.CreateTask(ctx, project.ID, store.Task{
		Seq: 1, Type: "change", Title: "Workspace readiness", MergeMode: "pr", Branch: branch,
		BaseRef: "main", WorktreePath: sandbox,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{stateSpawning, stateWorking, "cli"}, {stateWorking, stateDone, "worker"}} {
		if err := declareForTest(ctx, base.db, taskID, string(transition.to)); err != nil {
			t.Fatal(err)
		}
	}
	prURL := "https://github.com/acme/member/pull/17"
	if _, err := base.db.ExecContext(ctx, `INSERT INTO task_members(task_id,repo,worktree_path,base_ref,landing_mode,state,gated_sha,pr_url,updated_at) VALUES(?,?,?,?,?,'open',?,?,?)`, taskID, "member", worktree, "main", "pr", head, prURL, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	fixture := &workspacePRReadinessFixture{
		base: base, leadEnv: leadEnv, workspace: workspace, memberRoot: memberRoot, worktree: worktree,
		viewPath: filepath.Join(base.root, "member-pr-view.json"), blockPath: filepath.Join(base.root, "block-pr-view"),
		startedPath: filepath.Join(base.root, "pr-view-started"), releasePath: filepath.Join(base.root, "release-pr-view"), ghLog: filepath.Join(base.root, "workspace-gh.log"),
		project: project, taskID: taskID, prURL: prURL, branch: branch, head: head,
	}
	gh := "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$*\" >> " + shellQuote(fixture.ghLog) + "\ncase \"$1 $2\" in\n  \"auth status\") exit 0 ;;\n  \"pr view\")\n    if [ -e " + shellQuote(fixture.blockPath) + " ]; then : > " + shellQuote(fixture.startedPath) + "; while [ ! -e " + shellQuote(fixture.releasePath) + " ]; do sleep 0.02; done; fi\n    cat " + shellQuote(fixture.viewPath) + " ;;\n  \"api graphql\")\n    if [ -e " + shellQuote(fixture.blockPath) + " ]; then : > " + shellQuote(fixture.startedPath) + "; while [ ! -e " + shellQuote(fixture.releasePath) + " ]; do sleep 0.02; done; fi\n    " + fakeGraphQLFromViews(fixture.viewPath) + " ;;\n  *) echo \"unexpected fake gh command: $*\" >&2; exit 90 ;;\nesac\n"
	if err := os.WriteFile(filepath.Join(base.root, "bin", "gh"), []byte(gh), 0o700); err != nil {
		t.Fatal(err)
	}
	return fixture
}

func normalizeE2ECLIArgs(root *axi.Command, args []string) ([]string, bool, bool) {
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

func pathWithinRoot(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func posseAgentName(project string, sequence, launch int) string {
	base := "posse-" + strings.Trim(regexp.MustCompile(`[^a-z0-9_-]+`).ReplaceAllString(strings.ToLower(project), "-"), "-_ ")
	suffix := fmt.Sprintf("-t%d-%d", sequence, launch)
	if len(base)+len(suffix) > 32 {
		base = strings.TrimRight(base[:32-len(suffix)], "-_")
	}
	return base + suffix
}

func reviewIdentityFixture(t *testing.T) *prLifecycleFixture {
	t.Helper()
	fixture := newPRLifecycleFixture(t)
	t.Cleanup(func() { _ = fixture.db.Close() })
	for _, setting := range [][2]string{
		{"delivery", "local"},
		{"max_workers", "20"},
		{"profiles.author.harness", "claude"},
		{"profiles.author.model", "model-a"},
		{"profiles.author-b.harness", "claude"},
		{"profiles.author-b.model", "model-b"},
		{"profiles.reviewer.harness", "claude"},
		{"profiles.reviewer.model", "model-c"},
		{"profiles.same-model.harness", "claude"},
		{"profiles.same-model.model", "model-a"},
	} {
		runPosse(t, fixture.binary, fixture.repo, fixture.env, "config", "set", setting[0], setting[1])
	}
	for _, kind := range []string{"claude", "codex", "pi", "opencode"} {
		script := "#!/bin/sh\n" +
			"printf '%s\\t%s\\n' \"$PWD\" \"$*\" >> \"$POSSE_TEST_ROOT/review-identity-args.log\"\n" +
			"if herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent " + kind + " --state idle >/dev/null 2>&1; then printf '%s\\t%s\\n' \"$HERDR_PANE_ID\" \"$PWD\" >> \"$POSSE_TEST_ROOT/review-identity-ready.log\"; fi\n" +
			"while IFS= read -r line; do printf '%s\\t%s\\n' \"$PWD\" \"$line\" >> \"$POSSE_TEST_ROOT/review-identity-input.log\"; herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent " + kind + " --state working >/dev/null 2>&1; : > \"$POSSE_TEST_ROOT/review-working-$HERDR_PANE_ID\"; done\n"
		if err := os.WriteFile(filepath.Join(fixture.root, "bin", kind), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return fixture
}

func runPosse(t *testing.T, binary, cwd string, env []string, args ...string) string {
	t.Helper()
	cli := app.New("", nil).CLI()
	actualArgs, agentOnly, changed := normalizeE2ECLIArgs(cli.Root, args)
	command := exec.Command(binary, actualArgs...)
	command.Dir = cwd
	command.Env = env
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("posse %s: %v\n%s", strings.Join(actualArgs, " "), err, output)
	}
	if agentOnly && changed {
		return string(decodeE2ECLIOutput(t, output))
	}
	return string(output)
}

func runPosseAllowFailure(f *workerTabsFixture, dir string, env []string, args ...string) (string, error) {
	cli := app.New("", nil).CLI()
	actualArgs, agentOnly, changed := normalizeE2ECLIArgs(cli.Root, args)
	command := exec.Command(f.binary, actualArgs...)
	command.Dir, command.Env = dir, env
	output, err := command.CombinedOutput()
	if agentOnly && changed {
		if value, decodeErr := axi.DecodeCLIOutput(string(output)); decodeErr == nil {
			if encoded, marshalErr := json.Marshal(value); marshalErr == nil {
				output = encoded
			}
		}
	}
	return string(output), err
}

func runReleaseCLI(t *testing.T, binary, cwd string, env []string, args ...string) (int, string) {
	t.Helper()
	cli := app.New("", nil).CLI()
	actualArgs, agentOnly, changed := normalizeE2ECLIArgs(cli.Root, args)
	args = actualArgs
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "output")
	command := exec.Command("sh", append([]string{"-c", `( "$@" >"$0" 2>&1 </dev/null; echo $? >"$0.status.tmp"; mv "$0.status.tmp" "$0.status" ) &`, outputPath, binary}, args...)...)
	command.Dir, command.Env = cwd, env
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("launch %s %s: %v\n%s", binary, strings.Join(args, " "), err, output)
	}
	statusPath := outputPath + ".status"
	if !waitForCondition(5*time.Minute, func() bool { _, err := os.Stat(statusPath); return err == nil }) {
		t.Fatalf("%s %s did not finish", binary, strings.Join(args, " "))
	}
	status, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(status)))
	if err != nil {
		t.Fatalf("parse exit status %q: %v", status, err)
	}
	output, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if agentOnly && changed {
		output = decodeE2ECLIOutput(t, output)
	}
	return code, string(output)
}

func runReviewIdentityCLI(t *testing.T, fixture *prLifecycleFixture, args ...string) (int, string) {
	t.Helper()
	cli := app.New("", nil).CLI()
	actualArgs, agentOnly, changed := normalizeE2ECLIArgs(cli.Root, args)
	command := exec.Command(fixture.binary, actualArgs...)
	command.Dir, command.Env = fixture.repo, fixture.leadEnv
	output, err := command.CombinedOutput()
	if agentOnly && changed {
		output = decodeE2ECLIOutput(t, output)
	}
	code := 0
	if exit, ok := err.(*exec.ExitError); ok {
		code = exit.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	t.Logf("posse %s: code=%d\n%s", strings.Join(args, " "), code, output)
	return code, string(output)
}

func setEnv(env []string, key, value string) []string {
	result := make([]string, 0, len(env)+1)
	for _, entry := range env {
		name, _, ok := strings.Cut(entry, "=")
		if !ok || name != key {
			result = append(result, entry)
		}
	}
	return append(result, key+"="+value)
}

func startFakeAgentProcess(cwd string) (*fakeAgentProcess, error) {
	command := exec.Command("sleep", "600")
	command.Dir = cwd
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		return nil, err
	}
	process := &fakeAgentProcess{pid: command.Process.Pid, exited: make(chan struct{})}
	go func() { _ = command.Wait(); close(process.exited) }()
	return process, nil
}

func startFixtureDaemon(t *testing.T, binary, dir string, env []string) {
	t.Helper()
	home := envValue(env, "POSSE_HOME")
	logPath := filepath.Join(home, "fixture-daemon.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open fixture daemon log: %v", err)
	}
	defer log.Close()
	command := exec.Command(binary, "_daemon")
	command.Dir, command.Env = dir, env
	command.Stdout, command.Stderr = log, log
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		t.Fatalf("start fixture daemon: %v", err)
	}
	go func() { _ = command.Wait() }()
	t.Cleanup(func() { _ = command.Process.Signal(syscall.SIGTERM) })
	if !waitForCondition(10*time.Second, func() bool { return daemon.Running(home) == command.Process.Pid }) {
		_ = log.Sync()
		output, _ := os.ReadFile(logPath)
		t.Fatalf("fixture daemon did not take its lock in %s (pid %d, current holder %d):\n%s", home, command.Process.Pid, daemon.Running(home), output)
	}
}

func startReviewIdentityTask(t *testing.T, fixture *prLifecycleFixture, title, profile, reviewOf string) (int, string) {
	t.Helper()
	taskType := "change"
	if reviewOf != "" {
		taskType = "review"
	}
	name := strings.ReplaceAll(strings.ToLower(title), " ", "-")
	brief := filepath.Join(fixture.root, name+".md")
	text := fmt.Sprintf("---\ntype: %s\ntitle: %s\ndone_when: checked\n", taskType, title)
	if reviewOf != "" {
		text += "review_of: " + reviewOf + "\n"
		// Review admission pins a completed Change revision.
		author, err := fixture.db.Task(context.Background(), fixture.project.ID, reviewOf)
		if err != nil {
			t.Fatal(err)
		}
		if author.Type == "change" && author.State == store.StateActive && !author.Done() {
			if err := declareForTest(context.Background(), fixture.db, author.ID, "done"); err != nil {
				t.Fatal(err)
			}
			// Restore only the working author temporarily completed by this helper.
			defer func() {
				_, _ = fixture.db.ExecContext(context.Background(), `DELETE FROM events WHERE id=(SELECT MAX(id) FROM events WHERE task_id=? AND kind='done')`, author.ID)
			}()
		}
	}
	text += "---\nInspect the candidate.\n"
	if err := os.WriteFile(brief, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return runReviewIdentityCLI(t, fixture, "start", "--brief", brief, "--name", name, "--profile", profile)
}

func startServer(t *testing.T, client *herdr.Client) *herdr.ServerProcess {
	t.Helper()
	process, err := client.StartIsolatedServer()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopServer(t, client, process) })
	var status herdr.Status
	var statusErr error
	if !waitForCondition(30*time.Second, func() bool {
		status, statusErr = client.Status(context.Background())
		return statusErr == nil && status.Running && status.Protocol >= herdr.MinimumProtocol
	}) {
		serverLog, _ := os.ReadFile(filepath.Join(filepath.Dir(status.Socket), "herdr-server.log"))
		if len(serverLog) > 4000 {
			serverLog = serverLog[len(serverLog)-4000:]
		}
		t.Fatalf("isolated Herdr server did not report running: status=%#v err=%v server log tail:\n%s", status, statusErr, serverLog)
	}
	var snapshot herdr.Snapshot
	var snapshotErr error
	if !waitForCondition(30*time.Second, func() bool {
		snapshot, snapshotErr = client.Snapshot(context.Background())
		return snapshotErr == nil && snapshot.ServerStartedAt != ""
	}) {
		t.Fatalf("isolated Herdr server generation was not observed: generation=%q err=%v", snapshot.ServerStartedAt, snapshotErr)
	}
	return process
}

func stopFixtureWatchRuntimes(root string) error {
	stop := func(signal syscall.Signal) error {
		for _, pid := range watchPIDs(root) {
			if err := syscall.Kill(pid, signal); err != nil && err != syscall.ESRCH {
				return fmt.Errorf("signal fixture Watch %d with %s: %w", pid, signal, err)
			}
		}
		return nil
	}
	if err := stop(syscall.SIGTERM); err != nil {
		return err
	}
	if waitForCondition(3*time.Second, func() bool { return len(watchPIDs(root)) == 0 }) {
		return nil
	}
	if err := stop(syscall.SIGKILL); err != nil {
		return err
	}
	if !waitForCondition(2*time.Second, func() bool { return len(watchPIDs(root)) == 0 }) {
		return fmt.Errorf("fixture poll-only Watches remain: %v", watchPIDs(root))
	}
	return nil
}

func stopLiveWatchRuntime(t *testing.T, root string) {
	t.Helper()
	for _, pid := range watchPIDs(root) {
		if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && err != syscall.ESRCH {
			t.Fatalf("stop live hidden Watch %d: %v", pid, err)
		}
	}
	if !waitForCondition(10*time.Second, func() bool { return len(watchPIDs(root)) == 0 }) {
		t.Fatalf("hidden Watch runtime did not stop: %v", watchPIDs(root))
	}
}

func stopServer(t *testing.T, client *herdr.Client, process *herdr.ServerProcess) {
	t.Helper()
	if process == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_ = client.StopIsolatedServer(ctx)
	done := make(chan struct{})
	go func() {
		_ = process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = process.Kill()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Errorf("isolated Herdr launcher %d did not exit after process-group kill", process.PID())
		}
	}
	if root := process.TestRoot(); root != "" {
		servers, err := fixtureHerdrServerProcesses(root)
		if err != nil {
			t.Errorf("inspect isolated Herdr fixture %s after stop: %v", root, err)
			return
		}
		if len(servers) > 0 {
			t.Errorf("isolated Herdr server survived its stop request: %+v", servers)
			if err := stopFixtureHerdrServerProcesses(root, 3*time.Second); err != nil {
				t.Errorf("stop surviving isolated Herdr server for %s: %v", root, err)
			}
		}
	}
}

func validTaskScratchRoot(root string) bool {
	if !validTaskScratchRootPath(root) {
		return false
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0o077 != 0 {
		return false
	}
	resolved, err := filepath.EvalSymlinks(root)
	return err == nil && resolved == root
}

func validTaskScratchRootPath(root string) bool {
	return filepath.Clean(root) == root && herdr.IsTaskScratchRootPath(root)
}

func waitForCondition(timeout time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return condition()
}

func waitForHarnessReady(t *testing.T, client *herdr.Client, pane, marker string, timeout time.Duration) {
	t.Helper()
	var last []byte
	if !waitForCondition(timeout, func() bool {
		last, _ = client.Call(context.Background(), "pane.read", map[string]any{"pane_id": pane, "source": "visible"})
		return bytes.Contains(last, []byte(marker))
	}) {
		t.Fatalf("harness readiness marker %q not visible after %s: %s", marker, timeout, last)
	}
}

func waitForHarnessEvent(t *testing.T, db *store.DB, client *herdr.Client, pane, source, kind string, timeout time.Duration) {
	t.Helper()
	if !waitForCondition(timeout, func() bool {
		var count int
		return db.QueryRow(`SELECT count(*) FROM events WHERE source=? AND kind=?`, source, kind).Scan(&count) == nil && count > 0
	}) {
		screen, _ := client.Call(context.Background(), "pane.read", map[string]any{"pane_id": pane, "source": "visible"})
		t.Fatalf("missing %s event: %s", kind, screen)
	}
	t.Logf("observed %s %s", source, kind)
}

func waitForRecoveryRequest(t *testing.T, requests <-chan string, method string) {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case got := <-requests:
			if got == method {
				return
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for isolated Herdr request %s", method)
		}
	}
}

type intentCLIHarness struct {
	root      string
	baseEnv   []string
	binary    string
	session   *fakeHerdrSession
	client    *herdr.Client
	caseCount int
}

type intentProjectFixture struct {
	harness  *intentCLIHarness
	root     string
	repo     string
	home     string
	env      []string
	project  store.Project
	dbPath   string
	taskDBID int64
}

type workspacePRReadinessFixture struct {
	base        *prLifecycleFixture
	leadEnv     []string
	workspace   string
	memberRoot  string
	worktree    string
	viewPath    string
	blockPath   string
	startedPath string
	releasePath string
	ghLog       string
	project     store.Project
	taskID      int64
	prURL       string
	branch      string
	head        string
}
