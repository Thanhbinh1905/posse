package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/herdr"
	setupassets "github.com/thanhbinh1905/posse/internal/setup"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func TestRelaunchPlanRevisionRequiresEffectiveChanges(t *testing.T) {
	admitted := &taskplan.Plan{Launch: taskplan.Launch{ProfileName: "reviewer"}}
	unchanged := *admitted
	if relaunchNeedsPlanRevision(admitted, &unchanged) {
		t.Fatal("unchanged resolved launch requested a plan revision")
	}
	changedLaunch := *admitted
	changedLaunch.Launch.Profile.Model = "model-b"
	if !relaunchNeedsPlanRevision(admitted, &changedLaunch) {
		t.Fatal("changed resolved launch did not request a plan revision")
	}
	changedReview := *admitted
	changedReview.Review = "full-pipeline"
	if !relaunchNeedsPlanRevision(admitted, &changedReview) {
		t.Fatal("review policy change did not request a plan revision")
	}
	if relaunchNeedsPlanRevision(nil, &changedLaunch) {
		t.Fatal("legacy Task without an admitted plan requested a plan revision")
	}
}

func TestStartRejectsUnbornWorkspaceMemberBeforeAdmissionOnOldGit(t *testing.T) {
	fixture := newStartFixture(t)
	root := t.TempDir()
	workspace := filepath.Join(root, "stack")
	member := filepath.Join(workspace, "worker")
	if err := os.MkdirAll(member, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, member, "init", "-b", "main")
	detected, err := detectProject(context.Background(), workspace)
	if err != nil || detected.Kind != store.ProjectKindWorkspace {
		t.Fatalf("detect Workspace = %#v, %v", detected, err)
	}
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := registerDetected(context.Background(), db, detected)
	if err == nil {
		err = db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:stack:lead")
	}
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		t.Fatal(err)
	}
	workspaceBrief := "---\ntype: change\ntitle: Workspace Git check\ndone_when: the Worker acts\nrepos: [worker]\n---\nCreate a committed file.\n"
	if err := os.WriteFile(fixture.brief, []byte(workspaceBrief), 0o600); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	shim := filepath.Join(shimDir, "git")
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then printf 'git version 2.35.9\\n'; exit 0; fi\nexec %q \"$@\"\n", realGit)
	if err := os.WriteFile(shim, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Chdir(workspace)
	output := &bytes.Buffer{}
	service := testService(fixture.home, fixture.fake)
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", "workspace-git-check"}); code == 0 || !strings.Contains(output.String(), "git_version_unsupported") {
		t.Fatalf("start with Git 2.35 and unborn Workspace member: %d\n%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if tasks, err := db.Tasks(context.Background(), project.ID, true); err != nil || len(tasks) != 0 {
		t.Fatalf("unsupported Git created Tasks: %#v, %v", tasks, err)
	}
	if sandboxes, err := db.Sandboxes(context.Background(), project.ID); err != nil || len(sandboxes) != 0 {
		t.Fatalf("unsupported Git acquired Sandboxes: %#v, %v", sandboxes, err)
	}
	if leases, err := db.ResourceLeases(context.Background(), project.ID); err != nil || len(leases) != 0 {
		t.Fatalf("unsupported Git acquired resource leases: %#v, %v", leases, err)
	}
}

func TestWorkspaceWorkerBriefQualifiesTicketWithMember(t *testing.T) {
	brief, err := dispatch.ParseBriefText("---\ntype: change\ntitle: Fix checkout\ndone_when: checked\nrepos: [backend, worker]\nticket: worker#12\nrefs: [backend#12]\n---\n")
	if err != nil {
		t.Fatal(err)
	}
	project := store.Project{Name: "stack", Kind: store.ProjectKindWorkspace}
	protocol := workerProtocol(t.TempDir(), project, store.Task{Seq: 7, Type: "change"}, brief, "/brief.md", "/scratch", "")
	if !strings.Contains(protocol, "\nTicket: worker#12\n") || strings.Contains(protocol, "backend#12") {
		t.Fatalf("launch Brief must identify only the owning member's ticket:\n%s", protocol)
	}
}

func TestResearchAndReviewWorkerProtocolsKeepAttachmentListingWithLead(t *testing.T) {
	project := store.Project{Name: "shop"}
	brief := dispatch.Brief{DoneWhen: "Report is complete"}
	for _, taskType := range []string{"research", "review"} {
		t.Run(taskType, func(t *testing.T) {
			protocol := workerProtocol("/posse", project, store.Task{Seq: 7, Type: taskType}, brief, "/brief.md", "/scratch", "")
			if !strings.Contains(protocol, "The Lead can list saved attachments with `posse show <task>`") {
				t.Fatalf("%s protocol omitted Lead attachment guidance: %s", taskType, protocol)
			}
			if strings.Contains(protocol, "`posse show <task>` lists saved attachments") {
				t.Fatalf("%s protocol still instructs Worker to run the forbidden command: %s", taskType, protocol)
			}
		})
	}
}

func TestWorkerAgentArgsWithoutConfiguredArgumentsMarshalAsEmptyArray(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[profiles.pi]\nkind = \"pi\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	args := workerAgentArgs(cfg.Profiles["pi"], cfg.Kinds["pi"], "")
	if args == nil {
		t.Fatal("Worker args are nil")
	}
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	if string(encoded) != "[]" {
		t.Fatalf("Worker args JSON = %s, want []", encoded)
	}
}

func TestOpenCodeWorkerArgsAndResume(t *testing.T) {
	cfg, err := config.Load(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	profile := config.Profile{Kind: "opencode", Model: "provider/model", Args: []string{"--mini"}}
	if got := workerAgentArgs(profile, cfg.Kinds["opencode"], ""); !equalStrings(got, []string{"--auto", "--model", "provider/model", "--mini"}) {
		t.Fatalf("OpenCode Worker args = %#v", got)
	}
	if got := workerAgentArgs(profile, cfg.Kinds["opencode"], "ses_123"); !equalStrings(got, []string{"--auto", "--model", "provider/model", "--mini", "--session", "ses_123"}) {
		t.Fatalf("OpenCode resume args = %#v", got)
	}
}

func TestWorkerDisplayUsesSidebarFieldsWithoutChangingCanonicalIdentity(t *testing.T) {
	task := store.Task{Seq: 12, Title: "Stable output for workers", ShortName: "stable-output", Branch: "posse/t12", WorktreePath: "/tmp/pool/shop/sandbox-2", PaneID: "w2:p1", PaneLabel: "posse:shop:t12", ContainmentMarker: "0123456789abcdef0123456789abcdef0123456789abcdef"}
	if got := workerTabLabel(task); got != "stable-output-t12" {
		t.Fatalf("Worker tab label = %q", got)
	}
	metadata := workerDisplayMetadata(task, "claude", "")
	if metadata["title"] != "Stable output for workers · stable-output · /tmp/pool/shop/sandbox-2" || metadata["clear_display_agent"] != nil || metadata["display_agent"] != "claude" || metadata["pane_id"] != task.PaneID {
		t.Fatalf("Worker display metadata = %#v", metadata)
	}
	if got := taskPaneLabel.FindString(task.PaneLabel); got != task.PaneLabel {
		t.Fatalf("canonical pane label changed = %q", got)
	}
	tokens := metadata["tokens"].(map[string]string)
	if tokens["posse_name"] != task.ShortName || tokens["posse_branch"] != task.Branch || tokens[taskPaneOwnershipTokenKey] != task.ContainmentMarker {
		t.Fatalf("sidebar and Task ownership tokens = %#v, want name %q, branch %q, identity %q", tokens, task.ShortName, task.Branch, task.ContainmentMarker)
	}
}

func TestWorkerDisplaySandboxContextDoesNotTruncateMidPath(t *testing.T) {
	sandbox := filepath.Join("/tmp", strings.Repeat("ci-run-", 18), "posse", "pool", "shop", "sandbox-3")
	task := store.Task{Seq: 3, Title: "Show Worker worktrees", ShortName: "show-worktrees", Branch: "posse/show-worktrees", WorktreePath: sandbox, PaneID: "w2:p1"}
	metadata := workerDisplayMetadata(task, "codex", "")
	if metadata["clear_display_agent"] != nil || metadata["display_agent"] != "codex" {
		t.Fatalf("Worker harness subtitle does not match the detected agent: %#v", metadata)
	}
	tokens := metadata["tokens"].(map[string]string)
	if got := tokens["posse_sandbox"]; got != "sandbox-3" {
		t.Fatalf("Sandbox token = %q, want stable basename rather than Herdr's truncated path", got)
	}
	if got := metadata["title"].(string); !strings.Contains(got, sandbox) {
		t.Fatalf("full Sandbox path was not submitted as pane title: %q", got)
	}
}

func TestTaskTitlesGenerateDisplayNames(t *testing.T) {
	for title, want := range map[string]string{
		"Hide tool calls in the Pi Lead while lowkey is on": "hide-tool-calls",
		"Span backend and worker":                           "span-backend-worker",
		"Fix the flaky login test":                          "fix-flaky-login",
		"feat(app): enable outcome-first first runs":        "outcome-first-runs",
		"Outcome-first first runs":                          "outcome-first-runs",
		"first-first runs":                                  "first-runs",
		"fix(auth)!: repair the flaky login test":           "repair-flaky-login",
	} {
		if got := taskTitleSlug(title); got != want {
			t.Errorf("generated Task Name for %q = %q, want %q", title, got, want)
		}
	}
}

func TestStartRejectsInvalidOptionalDisplayName(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "home")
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
	brief := filepath.Join(root, "brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Fix unstable tests\ndone_when: Tests pass\n---\nRepair.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	for _, name := range []string{"Worker-tree", "worker_tree", "worker--tree", "-worker", "worker-", "t36", "worker-name-that-is-too-long-for-sidebar"} {
		t.Run(name, func(t *testing.T) {
			output := &bytes.Buffer{}
			cli := testService(home, nil).CLI()
			cli.Out, cli.ErrOut = output, output
			if code := cli.Run([]string{"start", "--brief", brief, "--name", name}); code != 1 || !strings.Contains(output.String(), "name_invalid") || !strings.Contains(output.String(), "lowercase kebab-case") {
				t.Fatalf("invalid Worker name exit=%d output=%s", code, output.String())
			}
		})
	}
	if got := defaultTaskName("Fix unstable tests"); got != "fix-unstable-tests" {
		t.Fatalf("default Task name = %q", got)
	}
	if got := defaultTaskName("東京"); got != "task" {
		t.Fatalf("unsafe derived Task name = %q, want safe fallback", got)
	}
	output := &bytes.Buffer{}
	cli := testService(home, nil).CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", brief, "--name", "research-generalizing-opus"}); code != 1 || !strings.Contains(output.String(), "--name research-generaliz-retry") {
		t.Fatalf("invalid name did not suggest an accepted retry: code=%d output=%s", code, output)
	}
	retry := workerNameRetrySuggestion("research-generalizing-opus")
	if retry != "research-generaliz-retry" || validateWorkerName(retry) != nil {
		t.Fatalf("suggested retry is not an accepted Task Name: %q", retry)
	}
}

func TestStartAcceptsPositionalBriefAndRejectsConflicts(t *testing.T) {
	fixture := newStartFixture(t)
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--help"}); code != 0 || !strings.Contains(output.String(), "start <brief.md>") {
		t.Fatalf("start help exit=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"start", fixture.brief, "--name", "launch-probe"}); code != 0 {
		t.Fatalf("positional Brief start exit=%d output=%s", code, output.String())
	}
	task, _ := fixture.onlyTask(t)
	plan, err := task.AdmittedPlan()
	briefData, readErr := os.ReadFile(fixture.brief)
	briefDigest := sha256.Sum256(briefData)
	if err != nil || readErr != nil || plan == nil || len(plan.Inputs) == 0 || !bytes.Equal(plan.Inputs[0].Bytes, briefData) || plan.Inputs[0].SHA256 != hex.EncodeToString(briefDigest[:]) {
		t.Fatalf("positional Brief was not recorded in the admitted plan: plan=%+v err=%v readErr=%v", plan, err, readErr)
	}

	for _, test := range []struct {
		name string
		args []string
	}{
		{name: "conflicting paths", args: []string{"start", fixture.brief, "--brief", filepath.Join(filepath.Dir(fixture.brief), "other.md")}},
		{name: "missing path", args: []string{"start"}},
		{name: "unreadable positional path", args: []string{"start", filepath.Join(filepath.Dir(fixture.brief), "missing.md")}},
	} {
		t.Run(test.name, func(t *testing.T) {
			output := &bytes.Buffer{}
			cli := fixture.service.CLI()
			cli.Out, cli.ErrOut = output, output
			if code := cli.Run(test.args); code == 0 || !strings.Contains(output.String(), "--brief") {
				t.Fatalf("start args=%v exit=%d output=%s, want error naming --brief", test.args, code, output.String())
			}
		})
	}
}

func TestStartQueueAdmitsWithoutAllocatingResourcesAtCapacity(t *testing.T) {
	fixture := newStartFixture(t)
	preferences := filepath.Join(fixture.home, "projects", "shop", "preferences")
	if err := os.MkdirAll(preferences, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(preferences, "worker.md"), []byte("Admission-time Worker guidance."), 0o600); err != nil {
		t.Fatal(err)
	}
	configText := `[defaults]
max_workers = 1
delivery = "local"

[profiles.claude]
kind = "claude"

[dispatch.default]
use = "claude"
`
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(context.Background(), fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Existing Worker", ShortName: "existing-worker", State: store.StateSpawning, MergeMode: "local"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", "launch-probe", "--queue"}); code != 0 {
		t.Fatalf("queued start exit=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tasks, err := db.Tasks(context.Background(), fixture.project.ID, true)
	if err != nil || len(tasks) != 2 {
		t.Fatalf("Tasks=%#v err=%v", tasks, err)
	}
	queued := tasks[1]
	if queued.State != store.StateQueued || queued.Branch != "" || queued.WorktreePath != "" || queued.SandboxID != 0 || queued.PaneID != "" {
		t.Fatalf("queued Task allocated resources: %+v", queued)
	}
	plan, err := queued.AdmittedPlan()
	briefBytes, readErr := os.ReadFile(fixture.brief)
	if err != nil || readErr != nil || plan == nil || !bytes.Equal(plan.Inputs[0].Bytes, briefBytes) {
		t.Fatalf("queued Task did not retain its admitted Brief: plan=%#v err=%v readErr=%v", plan, err, readErr)
	}
	frozenPreference := false
	for _, input := range plan.Inputs {
		if input.Role == "preferences" && string(input.Bytes) == "Admission-time Worker guidance." {
			frozenPreference = true
		}
	}
	if !frozenPreference {
		t.Fatalf("queued Task did not retain its admission-time Worker guidance: %#v", plan.Inputs)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if code := cli.Run([]string{"teardown", taskIDString(queued.Seq)}); code != 0 {
		t.Fatalf("cancel queued Task exit=%d output=%s", code, output.String())
	}
	db, err = store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	canceled, err := db.TaskByID(context.Background(), fixture.project.ID, queued.ID)
	if err != nil || canceled.State != store.StateTornDown || canceled.Branch != "" || canceled.WorktreePath != "" {
		t.Fatalf("queued Task cancellation state=%+v err=%v", canceled, err)
	}
	if fixture.fake.CallCount("tab.create") != 0 || fixture.fake.CallCount("agent.start") != 0 {
		t.Fatalf("queued Task cancellation touched Herdr: %#v", fixture.fake.Calls)
	}
}

func TestConcurrentQueuedLaunchAndListTolerateAgentRegistrationRace(t *testing.T) {
	fixture := newStartFixture(t)
	fixture.fake.ErrorQueue["agent.prompt"] = []error{
		&herdr.Error{Code: "agent_not_ready", Message: "agent w1:p1 is not an active named agent"},
		nil,
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\nmax_workers = 1\ndelivery = \"local\"\n\n[profiles.claude]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"claude\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	activeID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Current Worker", ShortName: "current-worker", State: store.StateSpawning})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", "race-probe", "--queue"}); code != 0 {
		t.Fatalf("queue admission exit=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	queued, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, activeID, store.StateSpawning, store.StateFailed, "cli", "fixture Worker finished"); err != nil {
		t.Fatal(err)
	}
	firstAtBranchCheck := make(chan struct{})
	secondAtBranchCheck := make(chan struct{})
	releaseFirst := make(chan struct{})
	releaseSecond := make(chan struct{})
	var checkMu sync.Mutex
	branchChecks := 0
	fixture.service.checkQueuedBranch = func(ctx context.Context, db *store.DB, project store.Project, branch string, members []taskMember) error {
		checkMu.Lock()
		branchChecks++
		check := branchChecks
		checkMu.Unlock()
		if check == 1 {
			close(firstAtBranchCheck)
			<-releaseFirst
		}
		if check == 2 {
			close(secondAtBranchCheck)
			<-releaseSecond
		}
		return taskBranchAvailableForBranch(ctx, db, project, branch, members)
	}
	tabCreated := make(chan struct{}, 1)
	promptStarted := make(chan struct{})
	releasePrompt := make(chan struct{})
	var promptOnce sync.Once
	fixture.fake.BeforeCall = func(method string) {
		if method == "agent.prompt" {
			promptOnce.Do(func() {
				close(promptStarted)
				<-releasePrompt
			})
		}
		if method == "workspace.create" {
			select {
			case tabCreated <- struct{}{}:
			default:
			}
		}
	}
	logPath := filepath.Join(fixture.home, "projects", fixture.project.Name, "launch.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan int, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			results <- fixture.service.RunQueuedLaunch([]string{strconv.FormatInt(fixture.project.ID, 10), strconv.FormatInt(queued.ID, 10)}, logFile)
		}()
	}
	close(start)
	waitFor := func(ch <-chan struct{}, event string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for %s", event)
		}
	}
	waitFor(firstAtBranchCheck, "first queued launch branch check")
	waitFor(secondAtBranchCheck, "second queued launch branch check")
	close(releaseFirst)
	waitFor(tabCreated, "first Worker tab creation")
	waitFor(promptStarted, "queued Task launch prompt")
	listOutput := &bytes.Buffer{}
	listCLI := fixture.service.CLI()
	listCLI.Out, listCLI.ErrOut = listOutput, listOutput
	listExit := listCLI.Run([]string{"list"})
	close(releasePrompt)
	if listExit != 0 {
		t.Fatalf("concurrent posse list exit=%d output=%s", listExit, listOutput.String())
	}
	close(releaseSecond)
	launchExit := 0
	for range 2 {
		if code := <-results; code != 0 {
			launchExit = code
		}
	}
	if err := logFile.Close(); err != nil {
		t.Fatal(err)
	}
	launchLog, err := os.ReadFile(logPath)
	if launchExit != 0 || err != nil || strings.Contains(string(launchLog), "queued Task launch failed") {
		t.Fatalf("concurrent launch exit=%d launch.log=%q err=%v", launchExit, launchLog, err)
	}
	started, err := db.TaskByID(ctx, fixture.project.ID, queued.ID)
	if err != nil || started.State != store.StateWorking || fixture.fake.CallCount("workspace.create") != 1 {
		t.Fatalf("concurrent launches started task=%+v worktree.open=%d err=%v", started, fixture.fake.CallCount("worktree.open"), err)
	}
	var declines int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM queued_task_declines WHERE task_id=?`, queued.ID).Scan(&declines); err != nil || declines != 0 {
		t.Fatalf("losing launch recorded %d queued declines, err=%v", declines, err)
	}
	notices, err := db.Notices(ctx, fixture.project.ID, false)
	if err != nil || countNoticeKind(notices, "pr_watch_failing") != 0 {
		t.Fatalf("losing launch Notices=%#v err=%v", notices, err)
	}
}

func TestQueuedTaskWaitsForHarnessAndResumesAfterPathRepair(t *testing.T) {
	fixture := newStartFixture(t)
	fixture.fake.SnapshotValue = herdr.Snapshot{
		Workspaces: []herdr.Workspace{{WorkspaceID: "w1", Label: "Lead:shop"}},
		Panes:      []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "idle"}},
	}
	fixture.fake.Results["workspace.create"] = json.RawMessage(`{"workspace":{"workspace_id":"w2"},"tab":{"tab_id":"w2:t1"},"root_pane":{"pane_id":"w2:p1","tab_id":"w2:t1"}}`)
	fixture.fake.BeforeCall = func(method string) {
		if method == "workspace.create" {
			fixture.fake.SnapshotValue.Workspaces = append(fixture.fake.SnapshotValue.Workspaces, herdr.Workspace{WorkspaceID: "w2", Label: "Worker:shop:t2"})
			fixture.fake.SnapshotValue.Panes = append(fixture.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "w2:p1", WorkspaceID: "w2", Label: "posse:shop:t2", Agent: "claude", AgentStatus: "idle"})
		}
		if method == "agent.start" {
			for index := range fixture.fake.SnapshotValue.Panes {
				if fixture.fake.SnapshotValue.Panes[index].PaneID == "w2:p1" {
					fixture.fake.SnapshotValue.Panes[index].AgentStatus = "working"
				}
			}
		}
	}
	ctx := context.Background()
	configText := "[defaults]\nmax_workers = 1\ndelivery = \"local\"\n\n[profiles.claude]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"claude\"\n"
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	activeID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Current Worker", ShortName: "current-worker", State: store.StateSpawning})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", "recoverable-queue", "--queue"}); code != 0 {
		t.Fatalf("queue exit=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	fixture.project, err = db.ProjectByID(ctx, fixture.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, activeID, store.StateSpawning, store.StateFailed, "cli", "fixture Worker finished"); err != nil {
		t.Fatal(err)
	}
	userBin := filepath.Join(t.TempDir(), "installed")
	if err := os.MkdirAll(userBin, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := fixture.service.refillQueuedTasks(ctx, db, fixture.project, cfg, true); err != nil {
			t.Fatal(err)
		}
	}
	waiting, err := db.TaskByID(ctx, fixture.project.ID, queued.ID)
	if err != nil || waiting.State != store.StateQueued || waiting.PaneID != "" || waiting.SandboxID != 0 {
		t.Fatalf("missing harness changed queued Task resources: task=%+v err=%v", waiting, err)
	}
	declines, err := db.QueuedTaskDeclines(ctx, fixture.project.ID)
	if err != nil || len(declines) != 1 || !strings.Contains(declines[queued.ID].Reason, "claude") {
		t.Fatalf("harness wait declines=%+v err=%v", declines, err)
	}
	notices, err := db.Notices(ctx, fixture.project.ID, false)
	if err != nil || countNoticeKind(notices, "queued_harness_unavailable") != 1 {
		t.Fatalf("repeated Watch passes raised notices=%+v err=%v", notices, err)
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, false)
	if err != nil || len(decisions) != 0 || fixture.fake.CallCount("tab.create") != 0 {
		t.Fatalf("missing harness created decisions=%+v panes=%d err=%v", decisions, fixture.fake.CallCount("tab.create"), err)
	}
	if err := os.WriteFile(filepath.Join(userBin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, userShellPathFile), []byte(userBin), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.refillQueuedTasks(ctx, db, fixture.project, cfg, true); err != nil {
		t.Fatal(err)
	}
	resumed, err := db.TaskByID(ctx, fixture.project.ID, queued.ID)
	if err != nil || resumed.State != store.StateWorking || resumed.PaneID == "" {
		t.Fatalf("queue did not resume after User PATH repair: task=%+v err=%v", resumed, err)
	}
	pathExported := false
	for _, call := range fixture.fake.Calls {
		if call.Method == "pane.send_input" && strings.Contains(fmt.Sprint(call.Params["text"]), "PATH=") && strings.Contains(fmt.Sprint(call.Params["text"]), userBin) {
			pathExported = true
			break
		}
	}
	if !pathExported {
		t.Fatalf("queued Worker did not receive the repaired installed harness PATH: %#v", fixture.fake.Calls)
	}
}

func TestQueuedTaskRefillsAfterRestartWithFrozenAdmission(t *testing.T) {
	marker := forbidQuotaCollection(t)
	fixture := newStartFixture(t)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\nmax_workers = 1\ndelivery = \"local\"\n\n[profiles.claude]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"claude\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	activeID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Current Worker", ShortName: "current-worker", State: store.StateSpawning})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", "refill-probe", "--queue"}); code != 0 {
		t.Fatalf("queue admission exit=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil || queued.State != store.StateQueued || queued.Branch != "" || queued.PaneID != "" || queued.SandboxID != 0 {
		t.Fatalf("queued Task is not durably resource-free before restart: task=%+v err=%v", queued, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	assertNoQuotaCollection(t, marker)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\nmax_workers=1\ndelivery='local'\n[profiles.claude]\nkind='codex'\nmodel='changed-after-admission'\nfallback='other'\n[profiles.other]\nkind='pi'\n[dispatch.default]\nuse='other'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Reopen the store as a cold recovery would, then release the old Worker.
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Transition(ctx, activeID, store.StateSpawning, store.StateFailed, "cli", "fixture Worker finished"); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	service := testService(fixture.home, fixture.fake)
	project, err := db.ProjectByID(ctx, fixture.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.retryPendingLaunches(ctx, db, project, cfg, fixture.fake.SnapshotValue); err != nil {
		t.Fatalf("refill queued Task: %v", err)
	}
	started, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil || started.State != store.StateWorking || started.Branch != store.TaskBranchName(queued.Seq) || started.PaneID == "" || started.SandboxID == 0 {
		t.Fatalf("queued Task was not launched through its admitted identity: task=%+v err=%v", started, err)
	}
	if got, err := db.ActiveWorkerCount(ctx, fixture.project.ID); err != nil || got != 1 {
		t.Fatalf("refill exceeded max_workers: active=%d err=%v", got, err)
	}
	if started.Profile != "claude" || !strings.Contains(started.PlanJSON, `"kind":"claude"`) || strings.Contains(started.PlanJSON, "changed-after-admission") {
		t.Fatalf("queued launch changed frozen identity: task=%+v", started)
	}
	assertNoQuotaCollection(t, marker)
	notices, err := db.Notices(ctx, fixture.project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == "quota_advice" {
			t.Fatalf("queued launch emitted quota advice: %+v", notice)
		}
	}
	if tasks, err := db.Tasks(ctx, fixture.project.ID, true); err != nil || len(tasks) != 2 || tasks[1].ID != queued.ID {
		t.Fatalf("refill recreated rather than resumed queued Task: tasks=%#v err=%v", tasks, err)
	}
	if _, err := db.IntentByTask(ctx, queued.ID); !store.IsNotFound(err) {
		t.Fatalf("successful refill left a start intent behind: %v", err)
	}
}

func TestStartWaitsOnTypedLandedPrerequisiteWithoutAllocatingResources(t *testing.T) {
	fixture := newStartFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(context.Background(), fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", ShortName: "predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := `---
type: change
title: Dependent change
done_when: predecessor has landed
after: t1:landed
---
Implement after the prerequisite.
`
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("dependent start exit=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dependent, err := db.Task(context.Background(), fixture.project.ID, "t2")
	if err != nil || dependent.State != store.StateQueued || dependent.Branch != "" || dependent.WorktreePath != "" {
		t.Fatalf("dependent Task=%+v err=%v", dependent, err)
	}
	plan, err := dependent.AdmittedPlan()
	if err != nil || plan == nil || len(plan.Dependencies) != 1 || plan.Dependencies[0].Milestone != "landed" || plan.Execution.Base != "main" || plan.Execution.BaseCommit != "" {
		t.Fatalf("dependency was not frozen in admitted plan: plan=%+v err=%v", plan, err)
	}
	unmet, err := db.UnmetTaskDependencies(context.Background(), fixture.project.ID, plan.Dependencies)
	if err != nil || len(unmet) != 1 || unmet[0] != "t1:landed" {
		t.Fatalf("unmet dependencies=%v err=%v predecessor=%d", unmet, err, predecessorID)
	}
	output.Reset()
	if code := cli.Run([]string{"show", "t2"}); code != 0 || !strings.Contains(output.String(), "waiting for t1:landed") {
		t.Fatalf("queued Task wait is not inspectable: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"--json", "--full"}); code != 0 {
		t.Fatalf("home exit=%d output=%s", code, output.String())
	}
	// The lost predecessor raised a dependency Decision, so t2 waits on the User.
	var home struct {
		NeedsYou []struct {
			ID         string   `json:"id"`
			After      []string `json:"after"`
			WaitReason string   `json:"wait_reason"`
		} `json:"needs_you"`
	}
	if err := json.Unmarshal(output.Bytes(), &home); err != nil {
		t.Fatalf("decode home: %v: %s", err, output.String())
	}
	if len(home.NeedsYou) != 2 || home.NeedsYou[1].ID != "t2" || strings.Join(home.NeedsYou[1].After, ",") != "t1:landed" || !strings.HasPrefix(home.NeedsYou[1].WaitReason, "waiting for t1:landed") {
		t.Fatalf("home omitted the prerequisite or its wait reason: %s", output.String())
	}
}

func TestTeardownPredecessorHoldsQueuedDependantsForOneDecision(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", ShortName: "predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}} {
		if err := db.Transition(ctx, predecessorID, transition.from, transition.to, transition.source, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := "---\ntype: change\ntitle: Dependent change\ndone_when: replacement dependency is resolved\nafter: t1:landed\n---\nWait for the replacement.\n"
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("start dependent: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"teardown", "t1", "--discard", "--user-approved", "User approved predecessor teardown"}); code != 0 {
		t.Fatalf("teardown predecessor: code=%d output=%s", code, output.String())
	}
	if !strings.Contains(output.String(), "t2") {
		t.Fatalf("teardown did not name its queued dependant: %s", output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "teardown_dependants" || strings.Join(decisions[0].Options, ",") != "re-point,cascade" {
		t.Fatalf("teardown dependant Decision=%#v err=%v", decisions, err)
	}
	dependent, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil || dependent.State != store.StateQueued || dependent.WorktreePath != "" {
		t.Fatalf("dependent was not held: task=%+v err=%v", dependent, err)
	}
}

func TestTearingDownQueuedPredecessorRaisesDependantsDecision(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Queued predecessor", ShortName: "predecessor", State: store.StateQueued, MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := `---
type: change
title: Dependent change
done_when: predecessor teardown is handled
after: t1:landed
---
Wait for the predecessor.
`
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("start dependent: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"teardown", "t1"}); code != 0 {
		t.Fatalf("teardown queued predecessor: code=%d output=%s", code, output.String())
	}
	if !strings.Contains(output.String(), "t2") {
		t.Fatalf("teardown did not name its queued dependant: %s", output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "teardown_dependants" {
		t.Fatalf("teardown dependant Decision=%#v err=%v", decisions, err)
	}
	dependent, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil || dependent.State != store.StateQueued {
		t.Fatalf("dependent was not held: task=%+v err=%v", dependent, err)
	}
}

func TestTeardownPredecessorDependantsCanBeRepointed(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}} {
		if err := db.Transition(ctx, predecessorID, transition.from, transition.to, transition.source, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	replacementID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Replacement", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}} {
		if err := db.Transition(ctx, replacementID, transition.from, transition.to, transition.source, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := "---\ntype: change\ntitle: Dependent change\ndone_when: replacement dependency is resolved\nafter: t1:landed\n---\nWait for the replacement.\n"
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("start dependent: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"teardown", "t1", "--discard", "--user-approved", "User approved predecessor teardown"}); code != 0 {
		t.Fatalf("teardown predecessor: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "teardown_dependants" {
		t.Fatalf("teardown dependant Decision=%#v err=%v", decisions, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	decisionID := fmt.Sprint(decisions[0].ID)
	output.Reset()
	if code := cli.Run([]string{"decide", decisionID, "re-point"}); code == 0 || !strings.Contains(output.String(), "replacement Task ID") {
		t.Fatalf("re-point without --to was not refused: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"decide", decisionID, "re-point", "--to", " t2 "}); code != 0 {
		t.Fatalf("answer re-point: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"apply", decisionID}); code != 0 {
		t.Fatalf("apply re-point: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dependent, err := db.Task(ctx, fixture.project.ID, "t3")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := dependent.AdmittedPlan()
	if err != nil || plan == nil || len(plan.Dependencies) != 1 || plan.Dependencies[0].TaskID != "t2" || dependent.State != store.StateQueued {
		t.Fatalf("dependent was not re-pointed and held: task=%+v plan=%#v err=%v", dependent, plan, err)
	}
}

func TestTeardownRepointDoesNotPartiallyReviseDependants(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range []store.Task{
		{Seq: 1, Type: "change", Title: "Predecessor", MergeMode: "local"},
		{Seq: 2, Type: "change", Title: "Replacement", MergeMode: "local"},
	} {
		id, err := db.CreateTask(ctx, fixture.project.ID, task)
		if err != nil {
			t.Fatal(err)
		}
		if task.Seq == 1 {
			for _, transition := range []struct {
				from, to store.State
				source   string
			}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}} {
				if err := db.Transition(ctx, id, transition.from, transition.to, transition.source, "fixture"); err != nil {
					t.Fatal(err)
				}
			}
		} else if err := db.Transition(ctx, id, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	for _, brief := range []string{
		`---
type: change
title: First dependant
done_when: all dependants are re-pointed atomically
after: t1:landed
---
Wait for the predecessor.
`,
		`---
type: change
title: Second dependant
done_when: all dependants are re-pointed atomically
after: [t1:landed, t2:landed]
---
Wait for both prerequisites.
`,
	} {
		if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
			t.Fatal(err)
		}
		output.Reset()
		if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
			t.Fatalf("start dependant: code=%d output=%s", code, output.String())
		}
	}
	output.Reset()
	if code := cli.Run([]string{"teardown", "t1", "--discard", "--user-approved", "User approved predecessor teardown"}); code != 0 {
		t.Fatalf("teardown predecessor: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "teardown_dependants" {
		t.Fatalf("teardown dependant Decision=%#v err=%v", decisions, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	decisionID := fmt.Sprint(decisions[0].ID)
	output.Reset()
	if code := cli.Run([]string{"decide", decisionID, "re-point", "--to", "t2"}); code != 0 {
		t.Fatalf("answer re-point: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"apply", decisionID}); code == 0 {
		t.Fatalf("apply accepted a replacement already present in one dependant plan: %s", output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, taskRef := range []string{"t3", "t4"} {
		dependant, err := db.Task(ctx, fixture.project.ID, taskRef)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := dependant.AdmittedPlan()
		if err != nil || plan == nil {
			t.Fatalf("load %s plan: plan=%#v err=%v", taskRef, plan, err)
		}
		var hasPredecessor bool
		for _, dependency := range plan.Dependencies {
			hasPredecessor = hasPredecessor || dependency.TaskID == "t1"
		}
		if !hasPredecessor || dependant.PlanRevision != 1 {
			t.Fatalf("failed re-point partially revised %s: task=%+v dependencies=%#v err=%v", taskRef, dependant, plan.Dependencies, err)
		}
	}
}

func TestQueuePrerequisitesRevisesOnlyQueuedTask(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	originalID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Original predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := `---
type: change
title: Dependent change
done_when: queued prerequisites can be revised
after: t1:landed
---
Wait for the selected prerequisite.
`
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("start queued dependant: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	queuedTask, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil {
		t.Fatal(err)
	}
	originalProfile := queuedTask.Profile
	successorPlan, err := queuedTask.AdmittedPlan()
	if err != nil || successorPlan == nil {
		t.Fatalf("load queued plan for successor fixture: plan=%#v err=%v", successorPlan, err)
	}
	originalBriefSHA := successorPlan.Inputs[0].SHA256
	successorPlan.Inputs[0] = taskplan.Select("brief", "successor brief", []byte("---\ntype: change\ntitle: Rethink successor\ndone_when: revised approach is checked\nsupersedes: t1\n---\nUse a revised approach.\n"))
	successorPlanJSON, err := successorPlan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	successorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 3, Type: "change", Title: "Landed rethink successor", MergeMode: "local", PlanJSON: successorPlanJSON})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}, {store.StateDone, store.StateMerging, "cli"}, {store.StateMerging, store.StateMerged, "cli"}} {
		if err := db.Transition(ctx, successorID, transition.from, transition.to, transition.source, "fixture successor landed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpdateTaskMerge(ctx, successorID, "", "landed-sha"); err != nil {
		t.Fatal(err)
	}
	invalidFutureID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 4, Type: "change", Title: "Unrelated landed Task", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}, {store.StateDone, store.StateMerging, "cli"}, {store.StateMerging, store.StateMerged, "cli"}} {
		if err := db.Transition(ctx, invalidFutureID, transition.from, transition.to, transition.source, "fixture unrelated Task landed"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpdateTaskMerge(ctx, invalidFutureID, "", "unrelated-sha"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if code := cli.Run([]string{"queue", "prerequisites", "t2", "--after", "t4:landed"}); code == 0 || !strings.Contains(output.String(), "cannot refer to a future Task") {
		t.Fatalf("revise queued prerequisites to unrelated future Task: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"queue", "prerequisites", "t2", "--after", "t3:landed"}); code != 0 {
		t.Fatalf("revise queued prerequisites to landed successor: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.Task(ctx, fixture.project.ID, "t2")
	plan, planErr := queued.AdmittedPlan()
	if err != nil || planErr != nil || queued.State != store.StateWorking || queued.PlanRevision != 2 || queued.Profile != originalProfile || !reflect.DeepEqual(plan.Launch, successorPlan.Launch) || plan.Delivery != successorPlan.Delivery || plan.Inputs[0].SHA256 != originalBriefSHA || len(plan.Dependencies) != 1 || plan.Dependencies[0].TaskID != "t3" {
		t.Fatalf("revised queued Task=%+v plan=%#v errors=%v/%v output=%s", queued, plan, err, planErr, output.String())
	}
	original, originalErr := db.TaskByID(ctx, fixture.project.ID, originalID)
	successor, successorErr := db.TaskByID(ctx, fixture.project.ID, successorID)
	if originalErr != nil || successorErr != nil || original.State == store.StateMerged || successor.State != store.StateMerged || queued.ID == original.ID || queued.ID == successor.ID {
		t.Fatalf("rethink prerequisite identity changed: original=%+v successor=%+v queued=%+v errors=%v/%v", original, successor, queued, originalErr, successorErr)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if code := cli.Run([]string{"queue", "prerequisites", "t2", "--clear"}); code == 0 || !strings.Contains(output.String(), "not queued") {
		t.Fatalf("claimed Task accepted prerequisite revision: code=%d output=%s", code, output.String())
	}
}

func TestFailedPrerequisiteDecisionCanDropEdgeAndRunQueuedTask(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", ShortName: "predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateFailed, "worker", "fixture failed"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := `---
type: change
title: Dependent change
done_when: prerequisite is resolved
after: t1:landed
---
Wait for the prerequisite.
`
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = &bytes.Buffer{}, &bytes.Buffer{}
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("dependent start exit=%d output=%s", code, cli.Out)
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.refillQueuedTasks(ctx, db, fixture.project, cfg, false); err != nil {
		t.Fatal(err)
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "dependency" || strings.Join(decisions[0].Options, ",") != "cancel,drop-prerequisite-and-run" {
		t.Fatalf("dependency Decision=%#v err=%v", decisions, err)
	}
	queued, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil || queued.State != store.StateQueued || queued.Branch != "" {
		t.Fatalf("queued Task changed before Decision: task=%+v err=%v", queued, err)
	}
	decision, err := db.AnswerDecision(ctx, fixture.project.ID, decisions[0].ID, "drop-prerequisite-and-run", "User approved dropping the failed prerequisite")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli = fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"apply", fmt.Sprint(decision.ID)}); code != 0 {
		t.Fatalf("apply dependency Decision exit=%d output=%s", code, output.String())
	}
	db, err = store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	updated, err := db.Task(ctx, fixture.project.ID, "t2")
	plan, planErr := updated.AdmittedPlan()
	if err != nil || planErr != nil || updated.State != store.StateWorking || len(plan.Dependencies) != 0 || plan.Revision != 2 {
		t.Fatalf("applied dependency Decision did not revise and dispatch Task: task=%+v plan=%+v err=%v planErr=%v output=%s", updated, plan, err, planErr, output.String())
	}
}

func TestFailedPrerequisiteCanRaiseAnotherDecisionAfterRelaunchAndFailure(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", ShortName: "predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateFailed, "worker", "fixture failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET launches=1 WHERE id=?`, predecessorID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := `---
type: change
title: Dependent change
done_when: every prerequisite failure has an actionable Decision
after: t1:landed
---
Wait for the prerequisite.
`
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = &bytes.Buffer{}, &bytes.Buffer{}
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("dependent start exit=%d output=%s", code, cli.Out)
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.refillQueuedTasks(ctx, db, fixture.project, cfg, false); err != nil {
		t.Fatal(err)
	}
	first, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(first) != 1 || first[0].Kind != "dependency" {
		t.Fatalf("first dependency Decision=%#v err=%v", first, err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateFailed, store.StateWorking, "cli", "relaunched"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET launches=2 WHERE id=?`, predecessorID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Decisions(ctx, fixture.project.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateFailed, "worker", "failed after relaunch"); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.refillQueuedTasks(ctx, db, fixture.project, cfg, false); err != nil {
		t.Fatal(err)
	}
	pending, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(pending) != 1 || pending[0].Kind != "dependency" || pending[0].ID == first[0].ID {
		t.Fatalf("later prerequisite failure has no fresh dependency Decision: first=%#v pending=%#v err=%v", first, pending, err)
	}
	old, err := db.Decision(ctx, fixture.project.ID, first[0].ID)
	if err != nil || old.ObsoleteAt == 0 {
		t.Fatalf("original dependency Decision history was not retained as obsolete: %#v err=%v", old, err)
	}
}

func TestStartRejectsWrongTypedPrerequisiteAtomically(t *testing.T) {
	fixture := newStartFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(context.Background(), fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", ShortName: "predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	brief := `---
type: research
title: Invalid consumer
done_when: dependency is rejected
after: t1:reported
---
The predecessor is not a Report.
`
	if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code == 0 {
		t.Fatalf("wrong dependency type was admitted: %s", output.String())
	}
	db, err = store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tasks, err := db.Tasks(context.Background(), fixture.project.ID, true)
	if err != nil || len(tasks) != 1 {
		t.Fatalf("invalid dependency was partially admitted: tasks=%+v err=%v", tasks, err)
	}
}

func TestStartRejectsTaskBoundBranchCollisionBeforeTaskCreation(t *testing.T) {
	fixture := newStartFixture(t)
	gitTest(t, fixture.repo, "branch", "posse/t1")
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", "independent-label"}); code != 1 || !strings.Contains(output.String(), "branch_exists") || !strings.Contains(output.String(), "posse/t1") {
		t.Fatalf("Task-bound branch collision exit=%d output=%s", code, output.String())
	}
	db, err := store.OpenReadOnly(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tasks, err := db.Tasks(context.Background(), fixture.project.ID, true)
	if err != nil || len(tasks) != 0 {
		t.Fatalf("branch collision allocated a Task: %#v, %v", tasks, err)
	}
	sandboxes, err := db.Sandboxes(context.Background(), fixture.project.ID)
	if err != nil || len(sandboxes) != 0 {
		t.Fatalf("branch collision acquired a Sandbox: %#v, %v", sandboxes, err)
	}
}

func withoutGreenhouse(t *testing.T) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", filepath.Dir(git))
}

func TestStartRefusesGreenhouseDeliveryWithoutGreenhouse(t *testing.T) {
	f := newStartFixture(t)
	withoutGreenhouse(t)
	if _, err := config.SetFile(config.ConfigPath(f.home, f.project.Name), "defaults.delivery", "greenhouse", true); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.repo, "remote", "add", "origin", "https://github.com/acme/shop.git")
	code, output := f.start(t)
	if code != 1 || !strings.Contains(output, "greenhouse_missing") || !strings.Contains(output, "go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest") {
		t.Fatalf("greenhouse delivery without Greenhouse was not refused with the install command: code=%d %s", code, output)
	}
	if len(f.fake.Calls) != 0 {
		t.Fatalf("admission called Herdr before refusal: %#v", f.fake.Calls)
	}
}

func TestStartRejectsGreenhouseRepositoryHazardBeforeAllocatingResources(t *testing.T) {
	f := newStartFixture(t)
	if _, err := config.SetFile(config.ConfigPath(f.home, f.project.Name), "defaults.delivery", "greenhouse", true); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.repo, "remote", "add", "origin", "https://github.com/acme/shop.git")
	gitTest(t, f.repo, "config", "--local", "commit.gpgsign", "true")
	code, output := f.start(t)
	if code != 1 || !strings.Contains(output, "greenhouse_repository_unsupported") || !strings.Contains(output, "delivery = pr") {
		t.Fatalf("unsafe Greenhouse repository was not refused with the alternative: code=%d %s", code, output)
	}
	if len(f.fake.Calls) != 0 {
		t.Fatalf("admission called Herdr before refusal: %#v", f.fake.Calls)
	}
	if tasks, err := store.Open(f.home); err != nil {
		t.Fatal(err)
	} else {
		defer tasks.Close()
		rows, err := tasks.Tasks(context.Background(), f.project.ID, true)
		if err != nil || len(rows) != 0 {
			t.Fatalf("refusal allocated Task: %#v %v", rows, err)
		}
	}
}

func TestStartRejectsNoMistakesBriefBeforeAllocatingResources(t *testing.T) {
	for field, replacement := range map[string]string{"delivery": "pr"} {
		t.Run(field, func(t *testing.T) {
			fixture := newStartFixture(t)
			brief := "---\ntype: change\ntitle: Launch probe\ndone_when: the Worker acts\n" + field + ": no-mistakes\n---\nCreate a committed file.\n"
			if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
				t.Fatal(err)
			}
			code, output := fixture.start(t)
			if code != 1 || !strings.Contains(output, field) || !strings.Contains(output, "no-mistakes was removed; use "+replacement) {
				t.Fatalf("start did not refuse the removed no-mistakes %s: code=%d output=%s", field, code, output)
			}
			if fixture.fake.CallCount("tab.create") != 0 || fixture.fake.CallCount("agent.start") != 0 {
				t.Fatalf("refused no-mistakes Brief allocated Herdr resources: calls=%#v", fixture.fake.Calls)
			}
			db, err := store.OpenReadOnly(fixture.home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			tasks, err := db.Tasks(context.Background(), fixture.project.ID, true)
			if err != nil || len(tasks) != 0 {
				t.Fatalf("refused no-mistakes Brief allocated Tasks: %#v, %v", tasks, err)
			}
			if _, err := gitOutput(context.Background(), fixture.repo, "rev-parse", "--verify", "refs/heads/posse/t1"); err == nil {
				t.Fatal("refused no-mistakes Brief allocated a Task branch")
			}
		})
	}
}

func TestStartReportsSandboxSetupFailureAndReleasesSandbox(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(filepath.Join(home, "projects", "shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	globalConfig := "[defaults]\ndelivery = \"local\"\n\n[profiles.fast]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"fast\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(globalConfig), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "projects", "shop", "config.toml"), []byte("[pool]\nsetup = [\"false\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	briefPath := filepath.Join(root, "brief.md")
	if err := os.WriteFile(briefPath, []byte("---\ntype: change\ntitle: Setup failure\ndone_when: setup passes\n---\nCreate a committed file.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "idle"}}}
	service := testService(home, fake)
	output := &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, output
	t.Chdir(repo)
	if code := cli.Run([]string{"start", "--brief", briefPath}); code != 1 || !strings.Contains(output.String(), "sandbox_setup_failed") {
		t.Fatalf("start setup failure code=%d output=%s", code, output.String())
	}
	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err = db.ProjectByID(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	tasks, err := db.Tasks(ctx, project.ID, true)
	if err != nil || len(tasks) != 1 || tasks[0].State != store.StateFailed || tasks[0].SandboxID != 0 || tasks[0].ShortName != "setup-failure" || tasks[0].Branch != "posse/t1" {
		t.Fatalf("failed setup Task = %#v, %v", tasks, err)
	}
	output.Reset()
	if code := cli.Run([]string{"start", "--brief", briefPath, "--name", "opaque"}); code != 1 || !strings.Contains(output.String(), "sandbox_setup_failed") {
		t.Fatalf("independent display name exit=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"start", "--brief", briefPath}); code != 1 || !strings.Contains(output.String(), "sandbox_setup_failed") {
		t.Fatalf("repeated title refused: code=%d output=%s", code, output.String())
	}
	if tasks, err := db.Tasks(ctx, project.ID, true); err != nil || len(tasks) != 3 || tasks[0].ShortName != "setup-failure" || tasks[1].ShortName != "opaque" || tasks[2].ShortName != "setup-failure" || tasks[0].Branch != "posse/t1" || tasks[1].Branch != "posse/t2" || tasks[2].Branch != "posse/t3" {
		t.Fatalf("repeated titles did not get independent display names and Task branches: %#v, %v", tasks, err)
	}
	sandboxes, err := db.Sandboxes(ctx, project.ID)
	if err != nil || len(sandboxes) != 1 || sandboxes[0].State != "idle" || sandboxes[0].TaskID != 0 {
		t.Fatalf("Sandbox after setup failure = %#v, %v", sandboxes, err)
	}
}

func TestRelaunchResumesLegacySessionWithFullProfileArgumentsInSameSandbox(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	sandbox := filepath.Join(root, "sandbox")
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", sandbox, "main")
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(filepath.Join(home, "projects", "shop", "tasks", "t1"), 0o700); err != nil {
		t.Fatal(err)
	}
	configText := "[kinds.claude]\nauto_approve_args = [\"--yes\"]\nmodel_args = [\"--model\", \"{model}\"]\neffort_args = [\"--effort\", \"{effort}\"]\nresume_args = [\"--resume\", \"{session}\"]\n\n[profiles.deep]\nkind = \"claude\"\nmodel = \"opus\"\neffort = \"high\"\nargs = [\"--profile-arg\"]\n\n[profiles.fast]\nkind = \"claude\"\nmodel = \"sonnet\"\neffort = \"low\"\nargs = [\"--fast-arg\"]\n\n[profiles.codex-fast]\nkind = \"codex\"\nmodel = \"gpt-5\"\neffort = \"high\"\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "projects", "shop", "tasks", "t1", "launch.md"), []byte("worker instructions\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w3", "w3:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	project.HerdrWorkspaceID, project.LeadPaneID, project.LeadLabel = "w3", "w3:p1", "posse:shop:lead"
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Resume", ShortName: "worker-tree", Profile: "deep", MergeMode: "local", Branch: "posse/t1", BaseRef: "main", WorktreePath: sandbox, HerdrWorkspaceID: "w2", PaneID: "w2:p1", PaneLabel: "posse:shop:t1", AgentSession: `{"session_id":"session-9"}`})
	if err != nil {
		t.Fatal(err)
	}
	created, err := db.TaskByID(ctx, project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []struct {
		body      string
		createdAt int64
		status    string
	}{
		{body: "before the Brief", createdAt: created.CreatedAt - 1, status: "delivered"},
		{body: "first instruction", createdAt: created.CreatedAt + 1, status: "delivered"},
		{body: "queued instruction", createdAt: created.CreatedAt + 2, status: "queued"},
		{body: "later instruction supersedes the first", createdAt: created.CreatedAt + 3, status: "delivered"},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO messages(task_id,body,created_at,delivered_at,status,wait_for_idle) VALUES(?,?,?,?,?,0)`, taskID, message.body, message.createdAt, message.createdAt, message.status); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateWorking, store.StateLost, "cli", "lost"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id) VALUES(?,1,?,'held',?)`, project.ID, sandbox, taskID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET mount_id=(SELECT id FROM mounts WHERE task_id=?) WHERE id=?`, taskID, taskID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	gitDir := strings.TrimSpace(gitTest(t, sandbox, "rev-parse", "--git-dir"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(sandbox, gitDir)
	}
	indexLock := filepath.Join(gitDir, "index.lock")
	if err := os.WriteFile(indexLock, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	lead := herdr.Pane{PaneID: "w3:p1", WorkspaceID: "w3", TabID: "w3:t0", Label: "posse:shop:lead"}
	fake := herdr.NewFake()
	fake.SnapshotValue.Panes = []herdr.Pane{lead}
	fake.Results["workspace.create"] = json.RawMessage(`{"workspace":{"workspace_id":"w4"},"tab":{"tab_id":"w4:t1"},"root_pane":{"pane_id":"w4:p2","tab_id":"w4:t1"}}`)
	fake.Results["agent.get"] = json.RawMessage(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	fake.BeforeCall = func(method string) {
		if method == "agent.start" {
			kind := "claude"
			if fake.CallCount("agent.start") > 0 {
				kind = "codex"
			}
			fake.SnapshotValue.Panes = []herdr.Pane{lead, {PaneID: "w4:p2", WorkspaceID: "w4", TabID: "w4:t1", Label: "posse:shop:t1", Agent: kind}}
		}
	}
	service := testService(home, fake)
	t.Chdir(repo)
	var output bytes.Buffer
	cli := service.CLI()
	cli.Out = &output
	if code := cli.Run([]string{"relaunch", "t1", "--profile="}); code != 2 || !strings.Contains(output.String(), "non-empty Profile name") {
		t.Fatalf("relaunch accepted an empty Profile: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"relaunch", "t1", "--profile", "missing"}); code != 1 || !strings.Contains(output.String(), "profile_unknown") {
		t.Fatalf("relaunch accepted an unknown Profile: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"relaunch", "t1", "--profile", "fast"}); code != 0 || !strings.Contains(output.String(), "working") {
		t.Fatalf("relaunch failed: code=%d output=%s", code, output.String())
	}
	if _, err := os.Stat(indexLock); !os.IsNotExist(err) {
		t.Fatalf("stale Git index lock was not removed: %v", err)
	}
	skillRoots, err := filepath.Glob(filepath.Join(home, "projects", "shop", "launch-skills", "*"))
	if err != nil || len(skillRoots) != 1 {
		t.Fatalf("skill snapshot roots = %q, %v", skillRoots, err)
	}
	started, typedRelaunch := false, false
	for _, call := range fake.Calls {
		switch call.Method {
		case "agent.start":
			args := call.Params["args"].([]string)
			started = call.Params["kind"] == "claude" && call.Params["pane_id"] == "w4:p2" && len(args) == 16 && equalStrings(args[:12], []string{"--settings", claudeNoAttributionSettings, "--yes", "--model", "sonnet", "--effort", "low", "--fast-arg", "--resume", "session-9", "--plugin-dir", skillRoots[0]}) && args[12] == "--plugin-dir" && args[13] == filepath.Join(home, "projects", "shop", "claude-research") && args[14] == "--plugin-dir" && args[15] == filepath.Join(home, "projects", "shop", "claude-skill-uses") && !strings.Contains(strings.Join(args, " "), "relaunch.md")
		case "agent.prompt":
			text, _ := call.Params["text"].(string)
			typedRelaunch = typedRelaunch || strings.Contains(text, "relaunch.md")
		}
	}
	if !started || !typedRelaunch {
		t.Fatalf("relaunch args or focused typed prompt missing: started=%t typed=%t calls=%#v", started, typedRelaunch, fake.Calls)
	}
	workspaceRenamed, tabCreated, metadataBeforeStart, metadataAfterStart := false, false, false, false
	startedIndex, firstMetadataIndex, lastMetadataIndex := -1, -1, -1
	for index, call := range fake.Calls {
		switch call.Method {
		case "workspace.rename":
			workspaceRenamed = true
		case "workspace.create":
			tabCreated = call.Params["label"] == "└ worker-tree-t1" && call.Params["cwd"] == sandbox
		case "agent.start":
			startedIndex = index
		case "pane.report_metadata":
			if firstMetadataIndex < 0 {
				firstMetadataIndex = index
			}
			lastMetadataIndex = index
			metadataReported := call.Params["clear_display_agent"] == nil && call.Params["display_agent"] == "claude" && strings.Contains(call.Params["title"].(string), sandbox)
			metadataBeforeStart = metadataBeforeStart || (metadataReported && (startedIndex < 0 || index < startedIndex))
			metadataAfterStart = metadataAfterStart || (metadataReported && startedIndex >= 0 && index > startedIndex)
		}
	}
	if !workspaceRenamed || !tabCreated || !metadataBeforeStart || !metadataAfterStart || startedIndex < 0 || firstMetadataIndex >= startedIndex || lastMetadataIndex <= startedIndex {
		t.Fatalf("relaunch did not create and label a Worker workspace or missed harness metadata: workspace renamed=%v workspace_created=%v metadata_before=%v metadata_after=%v calls=%#v", workspaceRenamed, tabCreated, metadataBeforeStart, metadataAfterStart, fake.Calls)
	}
	relaunchText, err := os.ReadFile(filepath.Join(home, "projects", "shop", "tasks", "t1", "relaunch.md"))
	if err != nil || !strings.Contains(string(relaunchText), "Re-read `launch.md`") || !strings.Contains(string(relaunchText), "posse signal") || !strings.Contains(string(relaunchText), "first instruction") || !strings.Contains(string(relaunchText), "later instruction supersedes the first") || !strings.Contains(string(relaunchText), "author-handoff-launch-1.json") {
		t.Fatalf("relaunch instructions were not written with their branch author handoff: %q, %v", relaunchText, err)
	}
	bundlePath := filepath.Join(home, "projects", "shop", "tasks", "t1", "author-handoff-launch-1.json")
	bundle, err := os.ReadFile(bundlePath)
	if err != nil || !strings.Contains(string(bundle), `"scope": "worker instructions\n\nCurrent Worker turn token:`) || !strings.Contains(string(bundle), `"findings": []`) || !strings.Contains(string(bundle), `"candidates": []`) || !strings.Contains(string(bundle), `"evidence": []`) {
		t.Fatalf("relaunch handoff bundle omitted its scope/findings/candidate/evidence: %q, %v", bundle, err)
	}
	// The queued instruction became undeliverable when the Task was lost, so
	// the relaunch hands it to the new Worker in order.
	first, queued, later := strings.Index(string(relaunchText), "first instruction"), strings.Index(string(relaunchText), "queued instruction"), strings.Index(string(relaunchText), "later instruction supersedes the first")
	if first > queued || queued > later || strings.Contains(string(relaunchText), "before the Brief") || !strings.Contains(string(relaunchText), "Later messages supersede earlier ones") {
		t.Fatalf("relaunch Lead messages were not ordered and filtered correctly: %q", relaunchText)
	}
	observer, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	updated, err := observer.Task(ctx, project.ID, "t1")
	if err != nil || updated.State != store.StateWorking || updated.WorktreePath != sandbox || updated.HerdrWorkspaceID != "w4" || updated.PaneID != "w4:p2" || updated.Profile != "fast" || updated.DispatchRule != "relaunch --profile fast" {
		t.Fatalf("relaunch changed Task Sandbox/state incorrectly: %#v, %v", updated, err)
	}
	transitions, err := observer.TaskTransitions(ctx, taskID, 10)
	profileChangeRecorded := false
	for _, transition := range transitions {
		if transition.Note == "Profile changed from deep to fast" && transition.From == transition.To {
			profileChangeRecorded = true
		}
	}
	if err != nil || !profileChangeRecorded {
		t.Fatalf("Profile change history = %#v, %v", transitions, err)
	}
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex-home"))
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	codexRelaunchStart := len(fake.Calls)
	if _, err := service.relaunchTask(ctx, observer, home, project, cfg, updated, "codex-fast"); err != nil {
		t.Fatalf("relaunch with a different harness failed: %v", err)
	}
	freshStart := false
	for _, call := range fake.Calls {
		if call.Method == "agent.start" && call.Params["kind"] == "codex" {
			args := call.Params["args"].([]string)
			freshStart = len(args) == 11 && equalStrings(args[:7], []string{"--disable", "memories", "--dangerously-bypass-approvals-and-sandbox", "-m", "gpt-5", "-c", "model_reasoning_effort=high"}) && args[7] == "-c" && strings.HasPrefix(args[8], "developer_instructions=") && strings.Contains(args[8], filepath.Join(skillRoots[0], "skills", "{name}", "SKILL.md")) && equalStrings(args[9:], []string{"-c", "check_for_update_on_startup=false"})
		}
	}
	deliveredRelaunch := false
	for _, call := range fake.Calls[codexRelaunchStart:] {
		if call.Method == "agent.prompt" && strings.Contains(fmt.Sprint(call.Params["text"]), "relaunch.md") {
			deliveredRelaunch = true
		}
	}
	if !freshStart || !deliveredRelaunch {
		t.Fatalf("kind-changing relaunch resumed the old session, omitted Profile args, or failed to deliver its prompt: started=%t delivered=%t calls=%#v", freshStart, deliveredRelaunch, fake.Calls)
	}
	codexMetadataIndex, codexStartIndex := -1, -1
	for index, call := range fake.Calls[codexRelaunchStart:] {
		if call.Method == "pane.report_metadata" && call.Params["display_agent"] == "codex" && codexMetadataIndex < 0 {
			codexMetadataIndex = codexRelaunchStart + index
		}
		if call.Method == "agent.start" && call.Params["kind"] == "codex" {
			codexStartIndex = codexRelaunchStart + index
		}
	}
	if codexMetadataIndex < 0 || codexStartIndex < 0 || codexMetadataIndex >= codexStartIndex {
		t.Fatalf("kind-changing relaunch did not set the harness subtitle before agent.start: %#v", fake.Calls)
	}
	codexConfig, err := os.ReadFile(filepath.Join(os.Getenv("CODEX_HOME"), "config.toml"))
	if err != nil || !strings.Contains(string(codexConfig), `trust_level = "trusted"`) || !strings.Contains(string(codexConfig), sandbox) {
		t.Fatalf("Codex Sandbox preparation was not run: %q, %v", codexConfig, err)
	}
	updated, err = observer.Task(ctx, project.ID, "t1")
	if err != nil || updated.Profile != "codex-fast" || updated.DispatchRule != "relaunch --profile codex-fast" {
		t.Fatalf("kind-changing relaunch did not update the Task Profile: %#v, %v", updated, err)
	}
	transitions, err = observer.TaskTransitions(ctx, taskID, 10)
	foundProfileChanges := map[string]bool{}
	for _, transition := range transitions {
		foundProfileChanges[transition.Note] = true
	}
	if err != nil || !foundProfileChanges["Profile changed from deep to fast"] || !foundProfileChanges["Profile changed from fast to codex-fast"] {
		t.Fatalf("Profile history lost a change: %#v, %v", transitions, err)
	}
	if err := observer.StartIntent(ctx, project.ID, taskID, "relaunch", "done:agent.start", `{}`, deadIntentProcessID); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.reconcileIntents(ctx, observer, project, cfg, fake.SnapshotValue); err != nil {
		t.Fatalf("interrupted relaunch did not recover: %v", err)
	}
	updated, err = observer.Task(ctx, project.ID, "t1")
	if err != nil || updated.State != store.StateWorking || updated.WorktreePath != sandbox || updated.Launches != 3 {
		t.Fatalf("recovered relaunch changed Task Sandbox/state incorrectly: %#v, %v", updated, err)
	}
	launchIdentities, err := observer.TaskLaunchIdentities(ctx, taskID)
	wantLaunchIdentities := []store.TaskLaunchIdentity{
		{TaskID: taskID, LaunchNumber: 1, Profile: "fast", ConfiguredModel: "sonnet", ModelKnown: false},
		{TaskID: taskID, LaunchNumber: 2, Profile: "codex-fast", ConfiguredModel: "gpt-5", ModelKnown: true},
		{TaskID: taskID, LaunchNumber: 3, Profile: "codex-fast", ConfiguredModel: "gpt-5", ModelKnown: true},
	}
	if err != nil || !reflect.DeepEqual(launchIdentities, wantLaunchIdentities) {
		t.Fatalf("relaunch identity history = %#v, %v; want %#v", launchIdentities, err, wantLaunchIdentities)
	}
	if _, err := observer.IntentByTask(ctx, taskID); !store.IsNotFound(err) {
		t.Fatalf("relaunch intent remains after recovery: %v", err)
	}
}

func TestRelaunchInstructionsBoundDeliveredLeadMessages(t *testing.T) {
	messages := make([]store.Message, maxRelaunchMessages+2)
	for index := range messages {
		messages[index] = store.Message{Body: fmt.Sprintf("message-%d: %s", index, strings.Repeat("x", maxRelaunchMessageBytes+20))}
	}
	instructions := string(relaunchInstructions("", messages))
	if len(instructions) > maxRelaunchMessages*(maxRelaunchMessageBytes+64)+2048 {
		t.Fatalf("relaunch prompt exceeded its message bound: %d bytes", len(instructions))
	}
	if !strings.Contains(instructions, "Earlier delivered Lead messages are omitted") || !strings.Contains(instructions, "message-2") || !strings.Contains(instructions, "message-33") || strings.Contains(instructions, "message-0") || !strings.Contains(instructions, "[truncated]") {
		t.Fatalf("relaunch prompt did not apply message bounds: %q", instructions)
	}
}

func TestRelaunchReportsInProgressGitStateWithoutChangingIt(t *testing.T) {
	for _, operation := range []string{"merge", "rebase", "git-process"} {
		t.Run(operation, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			initRepo(t, repo)
			sandboxPath := filepath.Join(root, "sandbox")
			gitTest(t, repo, "worktree", "add", "-b", "posse/t1", sandboxPath, "main")
			gitDirText := strings.TrimSpace(gitTest(t, sandboxPath, "rev-parse", "--git-dir"))
			gitDir := gitDirText
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(sandboxPath, gitDir)
			}
			var marker string
			var process *exec.Cmd
			switch operation {
			case "merge":
				marker = filepath.Join(gitDir, "MERGE_HEAD")
				if err := os.WriteFile(marker, []byte(strings.TrimSpace(gitTest(t, repo, "rev-parse", "main"))+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "rebase":
				marker = filepath.Join(gitDir, "rebase-merge")
				if err := os.Mkdir(marker, 0o700); err != nil {
					t.Fatal(err)
				}
			case "git-process":
				marker = filepath.Join(gitDir, "index.lock")
				if err := os.WriteFile(marker, []byte("locked"), 0o600); err != nil {
					t.Fatal(err)
				}
				process = exec.Command("bash", "-c", "exec -a git sleep 30")
				process.Dir = sandboxPath
				if err := process.Start(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = process.Process.Kill(); _ = process.Wait() })
				deadline := time.Now().Add(2 * time.Second)
				for !processInSandbox(process.Process.Pid, sandboxPath) && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
			}
			warning, err := inspectSandboxGitState(context.Background(), sandboxPath)
			if err != nil {
				t.Fatalf("relaunch refused an in-progress Git operation: %v", err)
			}
			if warning == "" || !strings.Contains(string(relaunchInstructions(warning)), warning) {
				t.Fatalf("relaunch report omitted the in-progress Git state warning: %q", warning)
			}
			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("relaunch changed in-progress Git state %s: %v", marker, err)
			}
		})
	}
}

type relaunchFixture struct {
	db      *store.DB
	fake    *herdr.Fake
	service *Service
	home    string
	project store.Project
	cfg     config.Config
	task    store.Task
}

func newRelaunchFixture(t *testing.T, initial store.State) relaunchFixture {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	sandboxPath := filepath.Join(root, "sandbox")
	gitTest(t, repo, "worktree", "add", "-b", "posse/t1", sandboxPath, "main")
	home := filepath.Join(root, "posse")
	taskHome := filepath.Join(home, "projects", "shop", "tasks", "t1")
	if err := os.MkdirAll(taskHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskHome, "launch.md"), []byte("# Worker protocol\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	configText := "[kinds.claude]\n\n[profiles.deep]\nkind = \"claude\"\nmodel = \"sonnet\"\n\n"
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Resume attention state", Profile: "deep", MergeMode: "local", Branch: "posse/t1", BaseRef: "main", WorktreePath: sandboxPath, HerdrWorkspaceID: "w1", PaneID: "w1:p1", PaneLabel: "posse:shop:t1", AgentName: "posse-shop-t1-1"})
	if err == nil {
		err = db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "started")
	}
	if err == nil {
		_, err = db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(initial), taskID)
	}
	if err == nil {
		_, err = db.ExecContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id) VALUES(?,1,?,'held',?)`, project.ID, sandboxPath, taskID)
	}
	if err == nil {
		_, err = db.ExecContext(ctx, `UPDATE tasks SET mount_id=(SELECT id FROM mounts WHERE task_id=?) WHERE id=?`, taskID, taskID)
	}
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:t1", Agent: "claude", AgentStatus: "working"}}}
	fake.Results["agent.get"] = json.RawMessage(`{"agent":{"agent_status":"idle","interactive_ready":true,"launch_pending":false}}`)
	service := testService(home, fake)
	task, err := db.TaskByID(ctx, project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	return relaunchFixture{db: db, fake: fake, service: service, home: home, project: project, cfg: cfg, task: task}
}

func TestRelaunchMigratesLegacyWorktreeWorkspace(t *testing.T) {
	fixture := newRelaunchFixture(t, store.StateLost)
	ctx := context.Background()
	if err := fixture.db.SetProjectLead(ctx, fixture.project.ID, "lead", "lead:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	fixture.project.HerdrWorkspaceID = "lead"
	fixture.project.LeadPaneID = "lead:p1"
	fixture.project.LeadLabel = "posse:shop:lead"
	fixture.fake.SnapshotValue.Workspaces = []herdr.Workspace{{WorkspaceID: "lead", Label: "Lead:shop"}, {WorkspaceID: "w1", Label: "legacy"}}
	fixture.fake.SnapshotValue.Panes = append(fixture.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "lead:p1", WorkspaceID: "lead", Label: "posse:shop:lead"})
	fixture.fake.SnapshotValue.Workspaces[1].Worktree.CheckoutPath = fixture.task.WorktreePath
	fixture.fake.SnapshotValue.Workspaces[1].Worktree.IsLinkedWorktree = true
	fixture.fake.SnapshotValue.Panes[0].WorkspaceID = "w1"
	fixture.fake.SnapshotValue.Panes[0].CWD = fixture.task.WorktreePath
	if !isLegacyWorkerWorkspace(fixture.fake.SnapshotValue, fixture.project, fixture.task, fixture.fake.SnapshotValue.Panes[0]) {
		t.Fatalf("fixture is not recognized as a legacy workspace: %#v", fixture.fake.SnapshotValue)
	}
	fixture.fake.Results["workspace.create"] = json.RawMessage(`{"workspace":{"workspace_id":"w2"},"tab":{"tab_id":"w2:t1"},"root_pane":{"pane_id":"w2:p1","tab_id":"w2:t1"}}`)
	fixture.fake.BeforeCall = func(method string) {
		switch method {
		case "workspace.close":
			fixture.fake.SnapshotValue.Workspaces = []herdr.Workspace{{WorkspaceID: "lead", Label: "Lead:shop"}}
			fixture.fake.SnapshotValue.Panes = []herdr.Pane{{PaneID: "lead:p1", WorkspaceID: "lead", Label: "posse:shop:lead"}}
		case "agent.start":
			fixture.fake.SnapshotValue.Workspaces = append(fixture.fake.SnapshotValue.Workspaces, herdr.Workspace{WorkspaceID: "w2", Root: fixture.task.WorktreePath, Label: workerWorkspaceLabel(fixture.task)})
			fixture.fake.SnapshotValue.Panes = append(fixture.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "w2:p1", WorkspaceID: "w2", Label: fixture.task.PaneLabel, CWD: fixture.task.WorktreePath, Agent: "claude", AgentStatus: "working"})
		}
	}
	if _, err := fixture.service.relaunchTask(ctx, fixture.db, fixture.home, fixture.project, fixture.cfg, fixture.task, ""); err != nil {
		t.Fatalf("relaunch legacy Worker: %v", err)
	}
	updated, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil || updated.HerdrWorkspaceID != "w2" || updated.WorktreePath != fixture.task.WorktreePath || updated.Branch != fixture.task.Branch {
		t.Fatalf("legacy migration changed Task Sandbox or failed to record workspace: %#v, %v calls=%#v", updated, err, fixture.fake.Calls)
	}
	var closeIndex, openIndex, startIndex int
	for index, call := range fixture.fake.Calls {
		switch call.Method {
		case "workspace.close":
			closeIndex = index + 1
		case "workspace.create":
			if call.Params["label"] != workerWorkspaceLabel(fixture.task) || call.Params["cwd"] != fixture.task.WorktreePath {
				t.Fatalf("new workspace params = %#v", call.Params)
			}
			openIndex = index + 1
		case "agent.start":
			startIndex = index + 1
		}
	}
	if closeIndex == 0 || openIndex <= closeIndex || startIndex <= openIndex {
		t.Fatalf("migration order close=%d open=%d start=%d calls=%#v", closeIndex, openIndex, startIndex, fixture.fake.Calls)
	}
}

func TestRelaunchStopsDetachedCodexDaemonBeforeApprovedDiscard(t *testing.T) {
	fixture := newRelaunchFixture(t, store.StateDone)
	ctx := context.Background()
	binDir := setupFollowupAgentPath(t, "pi", "codex")
	fakeBinary := filepath.Join(binDir, "codex")
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte(`[kinds.codex]

[kinds.pi]

[profiles.deep]
kind = "codex"
model = "gpt-5"

[profiles.fast]
kind = "pi"
model = "test"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET profile='deep', agent_name='posse-shop-t1-1' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fixture.cfg, _ = config.Load(fixture.home, fixture.project.Name)
	fixture.task, _ = fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err := os.WriteFile(fakeBinary, []byte("#!/bin/sh\nwhile :; do :; done\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("/usr/bin/setsid", "/bin/sh", "-c", `("$1" app-server) </dev/null >/dev/null 2>&1 & exit 0`, "sh", fakeBinary)
	command.Dir = fixture.task.WorktreePath
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	if err := command.Wait(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var daemonPID int
	for time.Now().Before(deadline) {
		pids, err := processIDsInRoots([]ownedProcessRoot{{path: fixture.task.WorktreePath, includeOpenFiles: true, includeMappedFiles: true}})
		if err != nil {
			t.Fatal(err)
		}
		for _, pid := range pids {
			parent, err := sandboxProcessParentID(pid)
			if err == nil && parent != command.Process.Pid && knownHarnessDaemonInTaskPath(pid, fixture.task.WorktreePath, fakeBinary) {
				daemonPID = pid
				break
			}
		}
		if daemonPID > 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if daemonPID <= 1 {
		pids, _ := processIDsInRoots([]ownedProcessRoot{{path: fixture.task.WorktreePath, includeOpenFiles: true, includeMappedFiles: true}})
		t.Fatalf("fake Codex harness did not leave a re-parented app-server in the Sandbox: PIDs=%v details=%v", pids, taskOwnedProcessDetails(pids))
	}
	t.Cleanup(func() { _ = stopTaskHarnessDaemons(fixture.task.WorktreePath) })
	if _, err := fixture.service.relaunchTask(ctx, fixture.db, fixture.home, fixture.project, fixture.cfg, fixture.task, "fast"); err != nil {
		t.Fatalf("relaunch onto pi Profile: %v", err)
	}
	if processReferencesRoots(daemonPID, []ownedProcessRoot{{path: fixture.task.WorktreePath, includeOpenFiles: true, includeMappedFiles: true}}) {
		t.Fatalf("relaunch left detached daemon PID %d in the Sandbox", daemonPID)
	}
	fixture.fake.SnapshotValue.Panes = nil
	t.Chdir(fixture.project.Root)
	var output bytes.Buffer
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = &output, &output
	if code := cli.Run([]string{"teardown", "t1", "--discard", "--user-approved", "Discard this Task"}); code != 0 {
		t.Fatalf("approved discard after relaunch: code=%d output=%s", code, output.String())
	}
	task, err := fixture.db.Task(ctx, fixture.project.ID, "t1")
	if err != nil || task.State != store.StateTornDown {
		t.Fatalf("discard Task state = %#v, %v", task, err)
	}
}

func TestRelaunchDoneChangeKeepsStateAndWaitsForLead(t *testing.T) {
	fixture := newRelaunchFixture(t, store.StateDone)
	t.Chdir(filepath.Join(filepath.Dir(fixture.home), "repo"))
	var output bytes.Buffer
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = &output, &output
	if code := cli.Run([]string{"relaunch", "t1"}); code != 0 || !strings.Contains(output.String(), "state: done") {
		t.Fatalf("done Change relaunch: code=%d output=%s", code, output.String())
	}
	task, err := fixture.db.TaskByID(context.Background(), fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if task.State != store.StateDone || task.Launches != fixture.task.Launches+1 {
		t.Fatalf("relaunched done Change = state %s launches %d; want done with one more launch", task.State, task.Launches)
	}
	relaunch, err := os.ReadFile(filepath.Join(fixture.home, "projects", fixture.project.Name, "tasks", "t1", "relaunch.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(relaunch), "reached state done") || !strings.Contains(string(relaunch), "Wait for Lead instructions") {
		t.Fatalf("relaunch.md does not tell the Worker to wait: %s", relaunch)
	}
}

func TestCodexWorkerSkillInjectionPreservesDeveloperInstructions(t *testing.T) {
	const (
		globalRule  = "Fixture safety rule: never delete user data without explicit consent."
		profileRule = "Profile safety rule: preserve existing User changes."
	)

	t.Run("spawn", func(t *testing.T) {
		f := newFirstOutcomeFixture(t)
		setupFollowupAgentPath(t, "pi", "codex")
		codexHome := filepath.Join(f.root, "codex-home")
		writeCodexInstructionsFixture(t, codexHome, globalRule)
		writeCodexWorkerProfileFixture(t, f.home, "worker", profileRule, true, false)
		t.Setenv("CODEX_HOME", codexHome)
		f.fake.BeforeCall = func(method string) {
			if method == "agent.start" {
				f.fake.SnapshotValue.Panes = append(f.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "fake:child:p1", WorkspaceID: "fake:child", Label: "posse:shop:t1", Agent: "codex", AgentStatus: "working"})
			}
		}
		t.Setenv("HERDR_ENV", "1")
		t.Setenv("HERDR_PANE_ID", "w1:p1")
		t.Setenv("HERDR_WORKSPACE_ID", "w1")
		outcomeCLI(t, f.service, 0, "start", "--brief", f.brief, "--name", "first-outcome")
		assertCodexWorkerDeveloperInstructions(t, codexStartArgs(t, f.fake), globalRule, profileRule)
	})

	t.Run("relaunch", func(t *testing.T) {
		f := newRelaunchFixture(t, store.StateLost)
		codexHome := filepath.Join(filepath.Dir(f.home), "codex-home")
		writeCodexInstructionsFixture(t, codexHome, globalRule)
		writeCodexWorkerProfileFixture(t, f.home, "deep", profileRule, false, false)
		t.Setenv("CODEX_HOME", codexHome)
		cfg, err := config.Load(f.home, f.project.Name)
		if err != nil {
			t.Fatal(err)
		}
		task, err := f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.relaunchTask(context.Background(), f.db, f.home, f.project, cfg, task, ""); err != nil {
			t.Fatalf("relaunch Codex Worker: %v", err)
		}
		assertCodexWorkerDeveloperInstructions(t, codexStartArgs(t, f.fake), globalRule, profileRule)
	})
}

func writeCodexInstructionsFixture(t *testing.T, codexHome, instructions string) {
	t.Helper()
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("developer_instructions = "+mustJSONString(t, instructions)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeCodexWorkerProfileFixture(t *testing.T, home, name, instructions string, dispatchDefault, raw bool) {
	t.Helper()
	encodedInstructions := mustJSONString(t, instructions)
	if raw {
		encodedInstructions = instructions
	}
	profileArgs, err := json.Marshal([]string{"-c", "developer_instructions=" + encodedInstructions})
	if err != nil {
		t.Fatal(err)
	}
	configText := "[defaults]\ndelivery = \"local\"\n\n[profiles." + name + "]\nkind = \"codex\"\nmodel = \"gpt-5\"\neffort = \"high\"\nargs = " + string(profileArgs) + "\n"
	if dispatchDefault {
		configText += "\n[dispatch.default]\nuse = \"" + name + "\"\n"
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
}

func codexStartArgs(t *testing.T, fake *herdr.Fake) []string {
	t.Helper()
	for index := len(fake.Calls) - 1; index >= 0; index-- {
		call := fake.Calls[index]
		if call.Method == "agent.start" && call.Params["kind"] == "codex" {
			args, ok := call.Params["args"].([]string)
			if !ok {
				t.Fatalf("Codex launch args have type %T", call.Params["args"])
			}
			return args
		}
	}
	t.Fatal("no Codex Worker launch was recorded")
	return nil
}

func containsArgPair(args []string, flag, value string) bool {
	for index := 0; index+1 < len(args); index++ {
		if args[index] == flag && args[index+1] == value {
			return true
		}
	}
	return false
}

func assertCodexWorkerDeveloperInstructions(t *testing.T, args []string, globalRule, profileRule string) {
	t.Helper()
	var developerInstructions []string
	for index := 0; index+1 < len(args); index++ {
		if args[index] != "-c" {
			continue
		}
		value, found := strings.CutPrefix(args[index+1], "developer_instructions=")
		if !found {
			continue
		}
		var instruction string
		if err := json.Unmarshal([]byte(value), &instruction); err != nil {
			t.Fatalf("Codex developer_instructions is not a quoted string: %q: %v", args[index+1], err)
		}
		developerInstructions = append(developerInstructions, instruction)
	}
	if len(developerInstructions) != 1 {
		t.Fatalf("Codex launch has %d developer_instructions overrides, want one merged value: %#v", len(developerInstructions), args)
	}
	if !containsArgPair(args, "-m", "gpt-5") || !containsArgPair(args, "-c", "model_reasoning_effort=high") {
		t.Fatalf("Codex launch lost non-developer config overrides: %#v", args)
	}
	required := []string{globalRule, profileRule, "launch-skills", filepath.Join("skills", "{name}", "SKILL.md"), strings.Join(setupassets.PlatformSkillNames(), ", ")}
	for _, required := range required {
		if !strings.Contains(developerInstructions[0], required) {
			t.Fatalf("Codex developer_instructions omitted %q: %s", required, developerInstructions[0])
		}
	}
}

func TestCodexWorkerSkillInjectionPreservesRawDeveloperInstructions(t *testing.T) {
	const (
		globalRule  = "Fixture safety rule: never delete user data without explicit consent."
		profileRule = "Profile safety rule: preserve existing User changes."
	)

	t.Run("spawn", func(t *testing.T) {
		f := newFirstOutcomeFixture(t)
		setupFollowupAgentPath(t, "pi", "codex")
		codexHome := filepath.Join(f.root, "codex-home")
		writeCodexInstructionsFixture(t, codexHome, globalRule)
		writeCodexWorkerProfileFixture(t, f.home, "worker", profileRule, true, true)
		t.Setenv("CODEX_HOME", codexHome)
		f.fake.BeforeCall = func(method string) {
			if method == "agent.start" {
				f.fake.SnapshotValue.Panes = append(f.fake.SnapshotValue.Panes, herdr.Pane{PaneID: "fake:child:p1", WorkspaceID: "fake:child", Label: "posse:shop:t1", Agent: "codex", AgentStatus: "working"})
			}
		}
		t.Setenv("HERDR_ENV", "1")
		t.Setenv("HERDR_PANE_ID", "w1:p1")
		t.Setenv("HERDR_WORKSPACE_ID", "w1")
		outcomeCLI(t, f.service, 0, "start", "--brief", f.brief, "--name", "first-outcome")
		assertCodexWorkerDeveloperInstructions(t, codexStartArgs(t, f.fake), globalRule, profileRule)
	})

	t.Run("relaunch", func(t *testing.T) {
		f := newRelaunchFixture(t, store.StateLost)
		codexHome := filepath.Join(filepath.Dir(f.home), "codex-home")
		writeCodexInstructionsFixture(t, codexHome, globalRule)
		writeCodexWorkerProfileFixture(t, f.home, "deep", profileRule, false, true)
		t.Setenv("CODEX_HOME", codexHome)
		cfg, err := config.Load(f.home, f.project.Name)
		if err != nil {
			t.Fatal(err)
		}
		task, err := f.db.TaskByID(context.Background(), f.project.ID, f.task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.service.relaunchTask(context.Background(), f.db, f.home, f.project, cfg, task, ""); err != nil {
			t.Fatalf("relaunch Codex Worker with raw developer instructions: %v", err)
		}
		assertCodexWorkerDeveloperInstructions(t, codexStartArgs(t, f.fake), globalRule, profileRule)
	})
}

func TestRelaunchRecoversNeedsDecisionAndBlockedWorkers(t *testing.T) {
	for _, initial := range []store.State{store.StateNeedsDecision, store.StateBlocked} {
		t.Run(string(initial), func(t *testing.T) {
			ctx := context.Background()
			fixture := newRelaunchFixture(t, initial)
			if _, err := fixture.service.relaunchTask(ctx, fixture.db, fixture.home, fixture.project, fixture.cfg, fixture.task, ""); err != nil {
				t.Fatalf("relaunch %s Worker: %v", initial, err)
			}
			updated, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
			if err != nil || updated.State != store.StateWorking || updated.SandboxID == 0 || updated.Launches != 1 {
				t.Fatalf("relaunch lost Task state or Sandbox: %#v, %v", updated, err)
			}
		})
	}
}

func TestRelaunchRecoversTaskMarkedLostWhileRelaunching(t *testing.T) {
	ctx := context.Background()
	fixture := newRelaunchFixture(t, store.StateWorking)
	marked := false
	fixture.fake.BeforeCall = func(method string) {
		if method != "agent.start" || marked {
			return
		}
		marked = true
		if err := fixture.db.Transition(ctx, fixture.task.ID, store.StateWorking, store.StateLost, "cli", "Worker pane and label are absent from the Herdr snapshot"); err != nil {
			t.Errorf("mark Task lost during relaunch: %v", err)
		}
	}
	if _, err := fixture.service.relaunchTask(ctx, fixture.db, fixture.home, fixture.project, fixture.cfg, fixture.task, ""); err != nil {
		t.Fatalf("relaunch: %v", err)
	}
	updated, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil || !marked || updated.State != store.StateWorking {
		t.Fatalf("relaunch left a Task marked lost mid-relaunch in %q (marked=%v, err=%v)", updated.State, marked, err)
	}
}

func TestTaskSequenceDoesNotDependOnLegacyBranch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.MkdirAll(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-b", "main"}, {"config", "user.name", "Test"}, {"config", "user.email", "test@example.test"}} {
		if _, err := gitOutput(ctx, repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "README.md"}, {"commit", "-m", "base"}, {"checkout", "-b", "posse/legacy-work"}} {
		if _, err := gitOutput(ctx, repo, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(repo, "unmerged.txt"), []byte("keep this commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, repo, "add", "unmerged.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, repo, "commit", "-m", "unmerged task work"); err != nil {
		t.Fatal(err)
	}
	wantCommit, err := gitOutput(ctx, repo, "rev-parse", "refs/heads/posse/legacy-work")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, repo, "checkout", "main"); err != nil {
		t.Fatal(err)
	}

	home := filepath.Join(root, ".posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	id, sequence, err := createTaskWithSequence(ctx, db, project, home, store.Task{Type: "change", Title: "New work", ShortName: "new-work", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if sequence != 1 {
		t.Fatalf("allocated Task sequence = %d, want 1", sequence)
	}
	task, err := db.TaskByID(ctx, project.ID, id)
	if err != nil || task.Seq != 1 || task.Branch != "posse/t1" {
		t.Fatalf("new Task = %#v, %v", task, err)
	}
	gotCommit, err := gitOutput(ctx, repo, "rev-parse", "refs/heads/posse/legacy-work")
	if err != nil || gotCommit != wantCommit {
		t.Fatalf("legacy branch moved from %s to %s: %v", wantCommit, gotCommit, err)
	}
}

func TestTaskBranchAvailabilityIgnoresRedirectWarning(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/group/repo/info/refs" {
			http.Redirect(w, r, "/group/repo.git/info/refs?service=git-upload-pack", http.StatusMovedPermanently)
			return
		}
		if r.URL.Path == "/group/repo.git/info/refs" {
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_, _ = w.Write([]byte("001e# service=git-upload-pack\n00000000"))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	gitTest(t, repo, "remote", "add", "origin", server.URL+"/group/repo")
	db, err := store.Open(filepath.Join(root, "posse"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}

	output, err := commandOutputArgs(ctx, "", "git", "-C", repo, "ls-remote", "--heads", "origin", "refs/heads/posse/fresh-name")
	if err != nil || !strings.Contains(output, "warning: redirecting to") {
		t.Fatalf("ls-remote did not reproduce redirect warning: output=%q err=%v", output, err)
	}
	stdout, err := gitOutput(ctx, repo, "ls-remote", "--heads", "origin", "refs/heads/posse/fresh-name")
	if err != nil || stdout != "" {
		t.Fatalf("git output includes redirect warning: stdout=%q err=%v", stdout, err)
	}
	if err := taskBranchAvailableForRef(ctx, db, project, "posse/fresh-name", []repoTarget{{Name: project.Name, Root: project.Root}}); err != nil {
		t.Fatalf("fresh branch rejected because of redirect warning: %v", err)
	}
}

func TestTaskBranchAvailabilityReportsUnreachableOriginAsCheckFailure(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	remote := server.URL + "/group/repo"
	server.Close()

	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	gitTest(t, repo, "remote", "add", "origin", remote)
	db, err := store.Open(filepath.Join(root, "posse"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}

	err = taskBranchAvailableForRef(ctx, db, project, "posse/fresh-name", []repoTarget{{Name: project.Name, Root: project.Root}})
	var failure *axi.Error
	if !errors.As(err, &failure) || failure.Code != "branch_check_failed" || !strings.Contains(failure.Message, "shop") || !strings.Contains(failure.Message, "refs/heads/posse/fresh-name") {
		t.Fatalf("unreachable origin result = %#v; want branch_check_failed for repository and ref", err)
	}
}

func TestTaskBranchAvailabilityAllowsWorkspaceMemberWithoutOrigin(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	workspace := workspaceFixture(t, root)
	detected, err := detectProject(ctx, workspace)
	if err != nil {
		t.Fatal(err)
	}
	members := make([]store.ProjectRepo, 0, len(detected.Repos))
	for _, member := range detected.Repos {
		members = append(members, store.ProjectRepo{Name: member.Name, Path: member.Path, DefaultBranch: member.DefaultBranch, Status: store.RepoActive, OriginHost: savedOriginHost(member.Remote)})
	}
	db, err := store.Open(filepath.Join(root, "posse"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateWorkspaceProject(ctx, detected.Name, workspace, members)
	if err != nil {
		t.Fatal(err)
	}
	selected := []taskMember{{repoTarget: repoTarget{Name: "e2e-tool", Root: filepath.Join(workspace, "e2e-tool"), DefaultBranch: "main"}, Path: "e2e-tool"}}
	if err := taskBranchAvailableForRef(ctx, db, project, "posse/fresh-name", []repoTarget{selected[0].repoTarget}); err != nil {
		t.Fatalf("fresh branch rejected for workspace member without origin: %v", err)
	}
}

func TestWorkspaceStartChecksOnlySelectedMembers(t *testing.T) {
	for _, testCase := range []struct {
		name      string
		brief     dispatch.Brief
		wantError bool
	}{
		{name: "unrequested collision", brief: dispatch.Brief{Type: "change", Repos: []string{"worker"}}},
		{name: "unrequested unreachable origin", brief: dispatch.Brief{Type: "change", Repos: []string{"worker"}}},
		{name: "research without editable members", brief: dispatch.Brief{Type: "research"}},
		{name: "selected collision", brief: dispatch.Brief{Type: "change", Repos: []string{"backend"}}, wantError: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			f := newWorkspaceMergeFixture(t, localWorkspaceConfig, []string{"worker"}, []string{"worker"})
			backendRoot := filepath.Join(f.workspace, "backend")
			if testCase.name == "unrequested unreachable origin" {
				gitTest(t, backendRoot, "remote", "set-url", "origin", "https://127.0.0.1:1/acme/backend.git")
			} else {
				gitTest(t, backendRoot, "branch", store.TaskBranchName(2))
			}
			members, _, err := f.service.planTaskMembers(context.Background(), f.db, f.project, f.config(), testCase.brief, nil)
			if err != nil {
				t.Fatal(err)
			}
			err = taskBranchAvailableForBranch(context.Background(), f.db, f.project, store.TaskBranchName(2), members)
			if (err != nil) != testCase.wantError {
				t.Fatalf("selected scope branch check err=%v, want error %v", err, testCase.wantError)
			}
		})
	}
}

func TestTaskBranchAvailabilityChecksLocalAndOrigin(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	db, err := store.Open(filepath.Join(root, "posse"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "branch", "posse/used-name")
	if err := taskBranchAvailableForRef(ctx, db, project, "posse/used-name", []repoTarget{{Name: project.Name, Root: project.Root}}); err == nil || !strings.Contains(err.Error(), "shop") || !strings.Contains(err.Error(), "refs/heads/posse/used-name") {
		t.Fatalf("local branch collision = %v", err)
	}
	remote := filepath.Join(root, "origin.git")
	gitTest(t, root, "init", "--bare", remote)
	gitTest(t, repo, "remote", "add", "origin", remote)
	gitTest(t, repo, "push", "origin", "refs/heads/main:refs/heads/posse/remote-name")
	gitTest(t, repo, "update-ref", "-d", "refs/remotes/origin/posse/remote-name")
	if err := taskBranchAvailableForRef(ctx, db, project, "posse/remote-name", []repoTarget{{Name: project.Name, Root: project.Root}}); err == nil || !strings.Contains(err.Error(), "shop origin") || !strings.Contains(err.Error(), "refs/heads/posse/remote-name") {
		t.Fatalf("origin branch collision = %v", err)
	}
}

func TestFailSpawnDeliversTaskFailedNoticeToIdleLead(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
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
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Broken spawn", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: project.LeadLabel, Agent: "claude", AgentStatus: "idle"}}}
	service := testService(home, fake)
	if err := service.failSpawn(ctx, db, project, taskID, "Broken spawn", "Sandbox setup failed"); err != nil {
		t.Fatal(err)
	}
	if fake.CallCount("agent.prompt") != 1 {
		t.Fatalf("task_failed Notice was not delivered after spawn failure: %#v", fake.Calls)
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil || task.State != store.StateFailed {
		t.Fatalf("spawn Task state = %#v, %v", task, err)
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil || len(notices) != 1 || notices[0].Kind != "task_failed" || notices[0].DeliveredAt == 0 {
		t.Fatalf("spawn failure Notice = %#v, %v", notices, err)
	}
}

func TestDoneChangeTaskKeepsWorkerSlotAgainstQueuedRefill(t *testing.T) {
	fixture := newStartFixture(t)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("[defaults]\nmax_workers = 1\ndelivery = \"local\"\n\n[profiles.claude]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"claude\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	changeID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Current Worker", ShortName: "current-worker", State: store.StateSpawning})
	if err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", "refill-probe", "--queue"}); code != 0 {
		t.Fatalf("queue admission exit=%d output=%s", code, output.String())
	}
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByID(ctx, fixture.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	service := testService(fixture.home, fixture.fake)
	for _, step := range []struct {
		from, to store.State
		source   string
	}{
		{store.StateSpawning, store.StateWorking, "cli"},
		{store.StateWorking, store.StateDone, "worker"},
	} {
		if err := db.Transition(ctx, changeID, step.from, step.to, step.source, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpdateTaskWorkspace(ctx, changeID, "worker-workspace", "worker-pane"); err != nil {
		t.Fatal(err)
	}
	// The done Change Task keeps its Worker, so the refill must not reuse its slot.
	if err := service.retryPendingLaunches(ctx, db, project, cfg, fixture.fake.SnapshotValue); err != nil {
		t.Fatalf("refill: %v", err)
	}
	if queued, err := db.Task(ctx, fixture.project.ID, "t2"); err != nil || queued.State != store.StateQueued {
		t.Fatalf("refill admitted a Task into a done Worker's slot: task=%+v err=%v", queued, err)
	}
	// A follow-up reopens the done Task without exceeding max_workers.
	messageID, err := db.QueueMessage(ctx, changeID, "fix CI", false)
	if err != nil {
		t.Fatal(err)
	}
	token := "fixture-claim"
	if _, err := db.ExecContext(ctx, `UPDATE messages SET status='claimed',claim_token=?,claimed_at=1 WHERE id=?`, token, messageID); err != nil {
		t.Fatal(err)
	}
	if err := db.MarkMessageSubmitting(ctx, messageID, token); err != nil {
		t.Fatal(err)
	}
	if got, err := db.ActiveWorkerCount(ctx, fixture.project.ID); err != nil || got != 1 {
		t.Fatalf("follow-up exceeded max_workers: active=%d err=%v", got, err)
	}
	// Releasing the Worker frees the slot for the queued Task.
	if err := db.Transition(ctx, changeID, store.StateWorking, store.StateFailed, "worker", "fixture Worker exited"); err != nil {
		t.Fatal(err)
	}
	if err := service.retryPendingLaunches(ctx, db, project, cfg, fixture.fake.SnapshotValue); err != nil {
		t.Fatalf("refill after teardown: %v", err)
	}
	if started, err := db.Task(ctx, fixture.project.ID, "t2"); err != nil || started.State != store.StateWorking {
		t.Fatalf("queued Task did not start after the Worker exited: task=%+v err=%v", started, err)
	}
}

func TestWorkerTabLabelAppendsTaskIDOnce(t *testing.T) {
	for name, want := range map[string]string{
		"restore-lead-agent":     "restore-lead-agent-t7",
		"restore-lead-agent-t7":  "restore-lead-agent-t7",
		"restore-lead-agent-t70": "restore-lead-agent-t70-t7",
	} {
		if got := workerTabLabel(store.Task{Seq: 7, ShortName: name}); got != want {
			t.Errorf("workerTabLabel(%q) = %q, want %q", name, got, want)
		}
	}
}

// Regression for #593: the dependency Decision raised while the prerequisite
// was failed must not break the admission pass once that prerequisite is
// torn down, and tearing down the queued Task retires its open Decision.
func TestTornDownFailedPrerequisiteKeepsAdmissionPassWorking(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", ShortName: "predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateFailed, "worker", "fixture failed"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	dependent := filepath.Join(filepath.Dir(fixture.brief), "dependent.md")
	if err := os.WriteFile(dependent, []byte("---\ntype: change\ntitle: Dependent change\ndone_when: prerequisite is resolved\nafter: t1:landed\n---\nWait for the prerequisite.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		output := &bytes.Buffer{}
		cli := fixture.service.CLI()
		cli.Out, cli.ErrOut = output, output
		if code := cli.Run(args); code != 0 {
			t.Fatalf("%v exit=%d output=%s", args, code, output.String())
		}
		return output.String()
	}
	run("start", "--brief", dependent)
	run("list")
	run("teardown", "t1", "--discard", "--user-approved", "discard the failed prerequisite")
	run("list")
	run("start", "--brief", fixture.brief)

	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "teardown_dependants" || strings.Join(decisions[0].Options, ",") != "re-point,cascade" {
		t.Fatalf("teardown dependant Decision=%#v err=%v", decisions, err)
	}
	decision, err := db.AnswerDecision(ctx, fixture.project.ID, decisions[0].ID, "cascade", "cascade the dependent Task")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	run("apply", fmt.Sprint(decision.ID))
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	dependentTask, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil || dependentTask.State != store.StateTornDown {
		t.Fatalf("cascade did not tear down the queued dependant: task=%+v err=%v", dependentTask, err)
	}
	run("list")
}

func TestTeardownCascadeRaceKeepsDependantDecisions(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateFailed, "worker", "fixture failed"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.brief, []byte("---\ntype: change\ntitle: Dependent\ndone_when: concurrent dispatch keeps its Decisions\nafter: t1:landed\n---\nWait.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
		t.Fatalf("start dependent: code=%d output=%s", code, output.String())
	}
	output.Reset()
	if code := cli.Run([]string{"teardown", "t1", "--discard", "--user-approved", "User approved predecessor teardown"}); code != 0 {
		t.Fatalf("teardown predecessor: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) == 0 {
		t.Fatalf("teardown Decisions=%#v err=%v", decisions, err)
	}
	decision, err := db.AnswerDecision(ctx, fixture.project.ID, decisions[len(decisions)-1].ID, "cascade", "cascade the dependent Task")
	if err != nil {
		t.Fatal(err)
	}
	dependent, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TRIGGER force_cascade_state_race BEFORE UPDATE OF state ON tasks WHEN OLD.id = %d BEGIN SELECT RAISE(IGNORE); END", dependent.ID)); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if code := cli.Run([]string{"apply", fmt.Sprint(decision.ID)}); code == 0 {
		t.Fatalf("cascade hid the state race: %s", output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	all, err := db.Decisions(ctx, fixture.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, pending := range all {
		if pending.TaskID == dependent.ID && pending.AnsweredAt == 0 && pending.ObsoleteAt != 0 {
			t.Fatalf("raced dependant Decision was obsoleted: %#v", pending)
		}
	}
}

func TestTeardownCascadeIncludesTransitiveQueuedDependants(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateFailed, "worker", "fixture failed"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	cli := fixture.service.CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	for _, brief := range []string{
		"---\ntype: change\ntitle: First dependent\ndone_when: cascade closure is torn down\nafter: t1:landed\n---\nWait.\n",
		"---\ntype: change\ntitle: Second dependent\ndone_when: cascade closure is torn down\nafter: t2:landed\n---\nWait.\n",
	} {
		if err := os.WriteFile(fixture.brief, []byte(brief), 0o600); err != nil {
			t.Fatal(err)
		}
		output.Reset()
		if code := cli.Run([]string{"start", "--brief", fixture.brief}); code != 0 {
			t.Fatalf("start dependent: code=%d output=%s", code, output.String())
		}
	}
	output.Reset()
	if code := cli.Run([]string{"teardown", "t1", "--discard", "--user-approved", "User approved predecessor teardown"}); code != 0 {
		t.Fatalf("teardown predecessor: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 {
		t.Fatalf("teardown Decisions=%#v err=%v", decisions, err)
	}
	decision, err := db.AnswerDecision(ctx, fixture.project.ID, decisions[0].ID, "cascade", "cascade the dependent Tasks")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output.Reset()
	if code := cli.Run([]string{"apply", fmt.Sprint(decision.ID)}); code != 0 {
		t.Fatalf("apply cascade: code=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, ref := range []string{"t2", "t3"} {
		task, err := db.Task(ctx, fixture.project.ID, ref)
		if err != nil || task.State != store.StateTornDown {
			t.Fatalf("cascade did not tear down %s: task=%+v err=%v", ref, task, err)
		}
	}
}

func TestTearingDownQueuedTaskObsoletesItsOpenDecisions(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Predecessor", ShortName: "predecessor", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateSpawning, store.StateWorking, "cli", "fixture Worker started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateFailed, "worker", "fixture failed"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.brief, []byte("---\ntype: change\ntitle: Dependent change\ndone_when: prerequisite is resolved\nafter: t1:landed\n---\nWait for the prerequisite.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"start", "--brief", fixture.brief}, {"list"}, {"teardown", "t2", "--discard", "--user-approved", "drop the queued Task"}} {
		output := &bytes.Buffer{}
		cli := fixture.service.CLI()
		cli.Out, cli.ErrOut = output, output
		if code := cli.Run(args); code != 0 {
			t.Fatalf("%v exit=%d output=%s", args, code, output.String())
		}
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pending, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(pending) != 0 {
		t.Fatalf("torn-down queued Task kept pending Decisions=%#v err=%v", pending, err)
	}
	all, err := db.Decisions(ctx, fixture.project.ID, false)
	if err != nil || len(all) != 1 || all[0].Kind != "dependency" || all[0].ObsoleteAt == 0 || all[0].ObsoleteReason == "" {
		t.Fatalf("dependency Decision was not retired: %#v err=%v", all, err)
	}
}

func TestQueuedInstructionsPendingFailureNamesBlockingMessages(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "research", Title: "Investigate", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	first, err := db.QueueMessage(ctx, taskID, "Apply the first change\nsecond line", true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := db.QueueMessage(ctx, taskID, "Nudge", true)
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	var failure *axi.Error
	if !errors.As(queuedInstructionsPendingFailure(ctx, db, task, time.Now().Add(12*time.Minute)), &failure) {
		t.Fatal("refusal is not an axi.Error")
	}
	text := failure.Error()
	for _, want := range []string{fmt.Sprintf("message %d, 12m old: Apply the first change", first), fmt.Sprintf("message %d, 12m old: Nudge", second)} {
		if !strings.Contains(text, want) {
			t.Fatalf("refusal %q does not contain %q", text, want)
		}
	}
	if len(failure.Help) != 1 || !strings.Contains(failure.Help[0], "after this turn ends") {
		t.Fatalf("help = %v; want the arrival after this turn ends", failure.Help)
	}
	if strings.Contains(text, "second line") {
		t.Fatalf("refusal %q includes more than the first line", text)
	}
}

func TestTearingDownLandedPrerequisiteDoesNotRaiseDependantsDecision(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	predecessorID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Landed prerequisite", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateWorking, store.StateDone, "worker", "done"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateDone, store.StateMerging, "cli", "merge started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, predecessorID, store.StateMerging, store.StateMerged, "cli", "merged"); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateTaskMerge(ctx, predecessorID, "", "landed-sha"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fixture.brief, []byte("---\ntype: change\ntitle: Dependant\ndone_when: landed prerequisite remains satisfied\nafter: t1:landed\n---\nWait for the already landed prerequisite.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	output := &bytes.Buffer{}
	cli := fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"start", "--brief", fixture.brief, "--queue"}); code != 0 {
		t.Fatalf("queue dependant: exit=%d output=%s", code, output.String())
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state='queued' WHERE project_id=? AND seq=2`, fixture.project.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	output.Reset()
	cli = fixture.service.CLI()
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"teardown", "t1"}); code != 0 {
		t.Fatalf("teardown landed prerequisite: exit=%d output=%s", code, output.String())
	}
	decisions, err := db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 0 {
		t.Fatalf("landed prerequisite teardown raised Decisions=%#v err=%v", decisions, err)
	}
	dependent, err := db.Task(ctx, fixture.project.ID, "t2")
	if err != nil || dependent.State != store.StateQueued {
		t.Fatalf("valid queued dependant changed: task=%+v err=%v", dependent, err)
	}
}
