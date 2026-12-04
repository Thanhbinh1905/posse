package app

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func TestUnsupportedBriefsRefuseBeforePreparationOrResourceAllocation(t *testing.T) {
	for _, field := range []string{"executor: lead\n", "execution: in-place\n", "paths: [src]\n", "repos: [api]\n", "base: {api: main}\n", "target: [main]\n"} {
		t.Run(strings.TrimSpace(field), func(t *testing.T) {
			f := newStartFixture(t)
			text := "---\ntype: change\ntitle: Launch probe\ndone_when: checked\n" + field + "---\nInspect.\n"
			if err := os.WriteFile(f.brief, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
			code, output := f.start(t)
			if code != 1 || !strings.Contains(output, "brief_invalid") {
				t.Fatalf("unsupported Brief was not refused: code=%d %s", code, output)
			}
			if strings.TrimSpace(field) == "execution: in-place" && !strings.Contains(output, "in-place execution was removed") {
				t.Fatalf("removed execution error is unclear: %s", output)
			}
			if strings.TrimSpace(field) == "paths: [src]" && !strings.Contains(output, "paths was removed") {
				t.Fatalf("removed paths error is unclear: %s", output)
			}
			if len(f.fake.Calls) != 0 {
				t.Fatalf("admission called Herdr before refusal: %#v", f.fake.Calls)
			}
			db, err := store.Open(f.home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			tasks, err := db.Tasks(context.Background(), f.project.ID, true)
			if err != nil || len(tasks) != 0 {
				t.Fatalf("refusal allocated Task: %#v %v", tasks, err)
			}
			sandboxes, err := db.Sandboxes(context.Background(), f.project.ID)
			if err != nil || len(sandboxes) != 0 {
				t.Fatalf("refusal allocated Sandbox: %#v %v", sandboxes, err)
			}
			intents, err := db.Intents(context.Background(), f.project.ID)
			if err != nil || len(intents) != 0 {
				t.Fatalf("refusal allocated intent: %#v %v", intents, err)
			}
			for _, directory := range []string{"scratch", "pool", filepath.Join("projects", "shop", "tasks")} {
				if _, err := os.Stat(filepath.Join(f.home, directory)); !os.IsNotExist(err) {
					t.Fatalf("refusal allocated %s: %v", directory, err)
				}
			}
			if branches := strings.TrimSpace(gitTest(t, f.repo, "for-each-ref", "--format=%(refname)", "refs/heads/posse/")); branches != "" {
				t.Fatalf("refusal allocated branches: %s", branches)
			}
		})
	}
}

func TestAdmittedTaskFreezesReviewProviderAcrossConfigChanges(t *testing.T) {
	f := newStartFixture(t)
	if _, err := config.SetFile(config.ConfigPath(f.home, f.project.Name), "defaults.delivery", "greenhouse", true); err != nil {
		t.Fatal(err)
	}
	if code, output := f.start(t); code != 0 {
		t.Fatalf("start code=%d %s", code, output)
	}
	task, _ := f.onlyTask(t)
	plan, err := task.AdmittedPlan()
	if err != nil || plan == nil || plan.ReviewProvider != "greenhouse" {
		t.Fatalf("admitted provider = %#v, %v; want greenhouse", plan, err)
	}
	if _, err := config.SetFile(config.ConfigPath(f.home, f.project.Name), "defaults.delivery", "pr", true); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	updated, err := db.TaskByID(context.Background(), f.project.ID, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	frozen, err := updated.AdmittedPlan()
	if err != nil || frozen == nil || frozen.ReviewProvider != "greenhouse" {
		t.Fatalf("config change moved admitted provider: %#v, %v", frozen, err)
	}
}

func TestWorkerStatusReadsOnlyOwnAdmittedStateWithoutMaintenance(t *testing.T) {
	f := newStartFixture(t)
	if code, output := f.start(t); code != 0 {
		t.Fatalf("start code=%d %s", code, output)
	}
	task, _ := f.onlyTask(t)
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(context.Background(), `INSERT INTO review_patterns(id,ship_task_id,seq,key,title,rule,root_cause,fix_guidance,created_round) VALUES(1,?,1,'dropped-error','Dropped write errors','Check writes','Errors are ignored','Check every write',1)`, task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO review_findings(ship_task_id,seq,pattern_id,fingerprint,round,repository,path,symbol,excerpt,line_at_report,head_sha,severity,origin,in_scope,state) VALUES(?,1,1,?,1,'shop','internal/x.go','save','db.Exec(ctx, q)',1,?,'P1','introduced',1,'open')`, task.ID, strings.Repeat("a", 64), strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	siblingID, err := db.CreateTask(context.Background(), f.project.ID, store.Task{Seq: 2, Type: "research", Title: "private sibling", Profile: "private-profile"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.StartIntent(context.Background(), f.project.ID, siblingID, "start", "done:task.create", "{}", 999999); err != nil {
		t.Fatal(err)
	}
	beforeIntents, err := db.Intents(context.Background(), f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	beforeTask, err := db.TaskByID(context.Background(), f.project.ID, siblingID)
	if err != nil {
		t.Fatal(err)
	}
	// Broken current config and a missing Herdr adapter must not affect status.
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("not valid TOML ["), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", task.PaneID)
	t.Setenv(workerHomeEnv, f.home)
	t.Chdir(task.WorktreePath)
	cli := testService(f.home, nil).CLI()
	output := &bytes.Buffer{}
	cli.Out, cli.ErrOut = output, output
	if code := cli.Run([]string{"status"}); code != 0 {
		t.Fatalf("status triggered preparation: code=%d %s", code, output)
	}
	var view struct {
		Task      string           `json:"task"`
		Admission string           `json:"admission"`
		Plan      taskplan.Plan    `json:"plan"`
		Findings  []map[string]any `json:"open_findings"`
	}
	if err := json.Unmarshal(decodeCLIJSON(t, output.String()), &view); err != nil {
		t.Fatal(err)
	}
	if view.Task != "t1" || view.Admission != "admitted" || view.Plan.Version != taskplan.Version || strings.Contains(output.String(), "private sibling") || strings.Contains(output.String(), "private-profile") {
		t.Fatalf("status exposed wrong Task: %s", output)
	}
	if len(view.Findings) != 1 || view.Findings[0]["id"] != "F-1" || view.Findings[0]["state"] != "open" {
		t.Fatalf("status omitted this Task's open findings: %s", output)
	}
	output.Reset()
	if code := cli.Run([]string{"status", "t2"}); code != 2 {
		t.Fatalf("status allowed sibling selection: code=%d %s", code, output)
	}
	afterTask, err := db.TaskByID(context.Background(), f.project.ID, siblingID)
	if err != nil || !reflect.DeepEqual(beforeTask, afterTask) {
		t.Fatalf("status recovered or cleaned sibling: %#v %v", afterTask, err)
	}
	afterIntents, err := db.Intents(context.Background(), f.project.ID)
	if err != nil || !reflect.DeepEqual(beforeIntents, afterIntents) {
		t.Fatalf("status settled unrelated intents: %#v %v", afterIntents, err)
	}
}

func TestAdmittedBriefAndPreferencesDoNotFollowMutableCopies(t *testing.T) {
	f := newStartFixture(t)
	configText := "[identity.lead]\nlanguage = \"vi\"\n\n[defaults]\nmerge_mode = \"local\"\n\n[profiles.claude]\nkind = \"claude\"\n\n[dispatch.default]\nuse = \"claude\"\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(configText), 0o600); err != nil {
		t.Fatal(err)
	}
	original := []byte("---\r\ntype: change\r\ntitle: Launch probe\r\ndone_when: checked\r\nticket: 12\r\n---\r\nUser words stay exact.\r\n")
	if err := os.WriteFile(f.brief, original, 0o600); err != nil {
		t.Fatal(err)
	}
	prefPath := filepath.Join(f.home, "preferences", "worker.md")
	if err := os.MkdirAll(filepath.Dir(prefPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prefPath, []byte("Original preference.\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := f.start(t); code != 0 {
		t.Fatalf("start code=%d %s", code, output)
	}
	task, _ := f.onlyTask(t)
	plan, err := task.AdmittedPlan()
	if err != nil || plan == nil || !bytes.Equal(plan.Inputs[0].Bytes, original) || plan.ProseLanguage != "English" {
		t.Fatalf("selected Brief lost exact bytes: %#v %v", plan, err)
	}
	if err := os.WriteFile(filepath.Join(plan.Paths.Output, "brief.md"), []byte(strings.ReplaceAll(string(original), "12", "999")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(prefPath, []byte("Edited preference."), 0o600); err != nil {
		t.Fatal(err)
	}
	brief, err := readTaskBrief(f.home, f.project, task)
	if err != nil || brief.Ticket == nil || brief.Ticket.Number != 12 {
		t.Fatalf("frozen ticket followed mutable file: %#v %v", brief, err)
	}
	if err := os.Remove(filepath.Join(plan.Paths.Output, "brief.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(plan.Paths.Output, "launch.md")); err != nil {
		t.Fatal(err)
	}
	if err := restoreAdmittedLaunchFiles(f.home, f.project, task, plan); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(filepath.Join(plan.Paths.Output, "brief.md"))
	if err != nil || !bytes.Equal(restored, original) {
		t.Fatalf("crash restore changed Brief: %q %v", restored, err)
	}
	launch, err := os.ReadFile(filepath.Join(plan.Paths.Output, "launch.md"))
	if err != nil || !strings.Contains(string(launch), "Original preference.") || strings.Contains(string(launch), "Edited preference.") || !strings.Contains(string(launch), "other evidence in English in a neutral voice") {
		t.Fatalf("crash restore used edited preferences: %s %v", launch, err)
	}
	if want := "Original Brief: `" + filepath.Join(plan.Paths.Output, "brief.md") + "`"; !strings.Contains(string(launch), want) {
		t.Fatalf("restored launch Brief lacks %q", want)
	}
	if !strings.Contains(string(launch), "\nTicket: #12\n") {
		t.Fatal("restored launch Brief lacks admitted ticket #12")
	}
}

func TestStartFreezesAndDeliversSelectedInputWithoutDirtyingWorktree(t *testing.T) {
	f := newStartFixture(t)
	original := []byte("contract bytes\r\n")
	if err := os.WriteFile(filepath.Join(f.repo, "contract.md"), original, 0o600); err != nil {
		t.Fatal(err)
	}
	brief := "---\ntype: change\ntitle: Selected input\ndone_when: consume contract\ninputs: [contract.md=Use as the API contract]\n---\nImplement the requested contract.\n"
	if err := os.WriteFile(f.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := f.start(t); code != 0 {
		t.Fatalf("start code=%d %s", code, output)
	}
	task, _ := f.onlyTask(t)
	plan, err := task.AdmittedPlan()
	if err != nil {
		t.Fatal(err)
	}
	var selected *taskplan.Input
	for i := range plan.Inputs {
		if plan.Inputs[i].Role == "selected-input" {
			selected = &plan.Inputs[i]
		}
	}
	if selected == nil || !bytes.Equal(selected.Bytes, original) || selected.Use != "Use as the API contract" {
		t.Fatalf("selected input was not frozen with its purpose: %#v", selected)
	}
	managed := filepath.Join(plan.Paths.Output, "inputs", selected.SHA256+".data")
	contents, err := os.ReadFile(managed)
	if err != nil || !bytes.Equal(contents, original) {
		t.Fatalf("managed input = %q, %v", contents, err)
	}
	info, err := os.Stat(managed)
	if err != nil || info.Mode().Perm()&0o222 != 0 {
		t.Fatalf("managed input is not read-only: %v, %v", info, err)
	}
	if _, err := os.Stat(filepath.Join(task.WorktreePath, "contract.md")); !os.IsNotExist(err) {
		t.Fatalf("unused input was copied into the Task worktree: %v", err)
	}
	if err := os.WriteFile(filepath.Join(f.repo, "contract.md"), []byte("later root edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreAdmittedLaunchFiles(f.home, f.project, task, plan); err != nil {
		t.Fatal(err)
	}
	contents, err = os.ReadFile(managed)
	if err != nil || !bytes.Equal(contents, original) {
		t.Fatalf("root edit changed frozen managed input: %q, %v", contents, err)
	}
}

func TestWorkspaceTaskPlanRejectsBriefPRAgainstGreenhouseMember(t *testing.T) {
	f := newWorkspaceMergeFixture(t, localWorkspaceConfig, []string{"worker"}, []string{"worker"})
	cfg := f.config()
	cfg.Defaults.Delivery, cfg.Defaults.MergeMode = "greenhouse", "greenhouse"
	briefData := []byte("---\ntype: change\ntitle: Greenhouse member\ndone_when: preserve review\nrepos: [worker]\ndelivery: pr\n---\n")
	brief, err := dispatch.ParseBriefText(string(briefData))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.service.planTaskMembers(context.Background(), f.db, f.project, cfg, brief, nil); err == nil || !strings.Contains(err.Error(), "would lower member worker from greenhouse") {
		t.Fatalf("workspace Brief lowered Greenhouse Member delivery: %v", err)
	}
}

func TestWorkspaceTaskPlanHonorsScopedDeliveryDowngrade(t *testing.T) {
	f := newWorkspaceMergeFixture(t, localWorkspaceConfig, []string{"worker"}, []string{"worker"})
	cfg := f.config()
	cfg.Defaults.Delivery, cfg.Defaults.MergeMode = "greenhouse", "greenhouse"
	briefData := []byte("---\ntype: change\ntitle: Consented PR delivery\ndone_when: preserve selected delivery\nrepos: [worker]\ndelivery: pr\n---\n")
	brief, err := dispatch.ParseBriefText(string(briefData))
	if err != nil {
		t.Fatal(err)
	}
	members, _, err := f.service.planTaskMembersWithChoice(context.Background(), f.db, f.project, cfg, brief, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if members[0].EffectiveDelivery != "pr" {
		t.Fatalf("effective delivery = %q, want the consented PR selection", members[0].EffectiveDelivery)
	}
	cfg.Kinds["test"] = config.Kind{}
	resolution := dispatch.Resolution{Profile: "test", Resolved: config.Profile{Kind: "pi"}}
	plan, err := resolveTaskPlan(context.Background(), f.home, f.project, cfg, store.Task{Type: "change", MergeMode: "pr"}, resolution, filepath.Join(f.home, "brief.md"), briefData, members, &taskplan.UserChoice{Quote: "User approved PR delivery", Actor: "lead", Source: "start --user-approved"})
	if err != nil {
		t.Fatal(err)
	}
	member := plan.Execution.Members[0]
	if member.Delivery != "pr" || member.Review == "full-pipeline" || member.ReviewProvider == "greenhouse" {
		t.Fatalf("consented PR delivery retained Greenhouse gates: %#v", member)
	}
}

func TestWorkspaceTaskPlanFreezesGreenhouseMemberGates(t *testing.T) {
	f := newWorkspaceMergeFixture(t, localWorkspaceConfig, []string{"worker"}, []string{"worker"})
	cfg := f.config()
	cfg.Defaults.Delivery, cfg.Defaults.MergeMode = "greenhouse", "greenhouse"
	briefData := []byte("---\ntype: change\ntitle: Greenhouse member\ndone_when: preserve review\nrepos: [worker]\n---\n")
	brief, err := dispatch.ParseBriefText(string(briefData))
	if err != nil {
		t.Fatal(err)
	}
	members, _, err := f.service.planTaskMembers(context.Background(), f.db, f.project, cfg, brief, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Kinds["test"] = config.Kind{}
	resolution := dispatch.Resolution{Profile: "test", Resolved: config.Profile{Kind: "pi"}}
	plan, err := resolveTaskPlan(context.Background(), f.home, f.project, cfg, store.Task{Type: "change", MergeMode: "pr"}, resolution, filepath.Join(f.home, "brief.md"), briefData, members, nil)
	if err != nil || plan.Execution.Members[0].Delivery != "pr" || plan.Execution.Members[0].Review != "full-pipeline" || plan.Execution.Members[0].ReviewProvider != "greenhouse" {
		t.Fatalf("Greenhouse Member gates were not frozen: %#v, %v", plan.Execution.Members, err)
	}
}

func TestWorkspaceAdmissionFreezesSelectedMemberInput(t *testing.T) {
	f := newWorkspaceMergeFixture(t, localWorkspaceConfig, []string{"worker"}, []string{"worker"})
	memberRoot := filepath.Join(f.workspace, "worker")
	if err := os.MkdirAll(filepath.Join(memberRoot, "docs"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memberRoot, "docs", "contract.md"), []byte("member contract"), 0o600); err != nil {
		t.Fatal(err)
	}
	briefData := []byte("---\ntype: change\ntitle: Member input\ndone_when: use member contract\nrepos: [worker]\ninputs: [member:worker/docs/contract.md=Use as the member contract]\n---\nUse the selected contract.\n")
	brief, err := dispatch.ParseBriefText(string(briefData))
	if err != nil {
		t.Fatal(err)
	}
	members, _, err := f.service.planTaskMembers(context.Background(), f.db, f.project, f.config(), brief, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg := f.config()
	cfg.Kinds["test"] = config.Kind{}
	cfg.Repositories = map[string]config.Repository{"worker": {Delivery: "greenhouse"}}
	resolution := dispatch.Resolution{Profile: "test", Resolved: config.Profile{Kind: "pi"}}
	plan, err := resolveTaskPlan(context.Background(), f.home, f.project, cfg, store.Task{Type: "change", MergeMode: "local"}, resolution, filepath.Join(f.home, "brief.md"), briefData, members, nil)
	if err != nil {
		t.Fatalf("workspace admission rejected selected Member input: %v", err)
	}
	if got := plan.Execution.Members[0].ReviewSource; got != "repositories.worker.delivery" {
		t.Fatalf("Member ReviewSource = %q, want repositories.worker.delivery", got)
	}
	var selected *taskplan.Input
	for i := range plan.Inputs {
		if plan.Inputs[i].Role == "selected-input" {
			selected = &plan.Inputs[i]
		}
	}
	if selected == nil || selected.Source != "member:worker/docs/contract.md" || string(selected.Bytes) != "member contract" || selected.Use != "Use as the member contract" {
		t.Fatalf("admitted selected Member input = %#v", selected)
	}
}

func TestStartRejectsUnsafeSelectedInputsBeforeResourceAllocation(t *testing.T) {
	for _, testCase := range []struct {
		name, path, setup, refusal string
	}{
		{name: "symlink", path: "link.md", setup: "symlink", refusal: "symlink"},
		{name: "ancestor-symlink", path: "linked/contract.md", setup: "ancestor-symlink", refusal: "symlink"},
		{name: "traversal", path: "../outside.md", refusal: "relative exact file path"},
		{name: "ignored", path: "ignored.md", setup: "ignored", refusal: "ignored by Git"},
		{name: "directory", path: "docs", setup: "directory", refusal: "not a regular file"},
		{name: "oversized", path: "large.md", setup: "oversized", refusal: "1 MiB per-file limit"},
		{name: "reserved", path: ".git/config", refusal: "reserved metadata"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			f := newStartFixture(t)
			switch testCase.setup {
			case "symlink":
				if err := os.Symlink("missing.md", filepath.Join(f.repo, testCase.path)); err != nil {
					t.Fatal(err)
				}
			case "ancestor-symlink":
				outside := filepath.Join(f.home, "outside")
				if err := os.Mkdir(outside, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(outside, "contract.md"), []byte("external"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outside, filepath.Join(f.repo, "linked")); err != nil {
					t.Fatal(err)
				}
			case "ignored":
				if err := os.WriteFile(filepath.Join(f.repo, ".gitignore"), []byte("ignored.md\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(f.repo, testCase.path), []byte("private"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(filepath.Join(f.repo, testCase.path), 0o700); err != nil {
					t.Fatal(err)
				}
			case "oversized":
				if err := os.WriteFile(filepath.Join(f.repo, testCase.path), bytes.Repeat([]byte{'x'}, maxSelectedInputSize+1), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			brief := "---\ntype: change\ntitle: Unsafe input\ndone_when: refuse unsafe input\ninputs: [" + testCase.path + "=Read it]\n---\n"
			if err := os.WriteFile(f.brief, []byte(brief), 0o600); err != nil {
				t.Fatal(err)
			}
			if code, output := f.start(t); code != 1 || !strings.Contains(output, testCase.refusal) {
				t.Fatalf("unsafe input was not refused: code=%d %s", code, output)
			}
			if f.fake.CallCount("tab.create") != 0 || f.fake.CallCount("agent.start") != 0 {
				t.Fatalf("unsafe input allocated Worker resources: %#v", f.fake.Calls)
			}
		})
	}
}

func TestStartFreezesValidationLoopSettingsAndBriefTightening(t *testing.T) {
	f := newStartFixture(t)
	global := `[defaults]
merge_mode = "local"

[profiles.claude]
kind = "claude"

[dispatch.default]
use = "claude"

[review_loop]
enabled = true
max_rounds = 3
block_at = "P1"
auto_start = false
docs = true
guidance = ["docs/review.md"]

[ci_loop]
max_fix_rounds = 1
rerun_cancelled = 2
`
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	brief := "---\ntype: change\ntitle: Launch probe\ndone_when: the Worker acts\nreview_rounds: 2\n---\nCreate a committed file.\n"
	if err := os.WriteFile(f.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := f.start(t); code != 0 {
		t.Fatalf("start code=%d %s", code, output)
	}
	task, _ := f.onlyTask(t)
	plan, err := task.AdmittedPlan()
	if err != nil || plan == nil || plan.ValidationLoops == nil {
		t.Fatalf("admitted validation loops = %#v, %v", plan, err)
	}
	frozen := plan.ValidationLoops
	if frozen.Review.MaxRounds != 3 || frozen.BriefReviewRounds != 2 || frozen.MaxReviewRounds() != 2 || frozen.Review.AutoStart || !frozen.Review.Docs || !reflect.DeepEqual(frozen.Review.Guidance, []string{"docs/review.md"}) || frozen.CI.MaxFixRounds != 1 || frozen.CI.RerunCancelled != 2 {
		t.Fatalf("admitted validation settings = %#v", frozen)
	}

	changed := strings.ReplaceAll(global, "enabled = true", "enabled = false")
	changed = strings.ReplaceAll(changed, "max_rounds = 3", "max_rounds = 1")
	changed = strings.ReplaceAll(changed, "block_at = \"P1\"", "block_at = \"P2\"")
	changed = strings.ReplaceAll(changed, "auto_start = false", "auto_start = true")
	changed = strings.ReplaceAll(changed, "docs = true", "docs = false")
	changed = strings.ReplaceAll(changed, "docs/review.md", "changed.md")
	changed = strings.ReplaceAll(changed, "max_fix_rounds = 2", "max_fix_rounds = 0")
	changed = strings.ReplaceAll(changed, "max_fix_rounds = 1", "max_fix_rounds = 0")
	changed = strings.ReplaceAll(changed, "rerun_cancelled = 2", "rerun_cancelled = 0")
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(changed), 0o600); err != nil {
		t.Fatal(err)
	}
	task, _ = f.onlyTask(t)
	updated, err := task.AdmittedPlan()
	if err != nil || updated == nil || !reflect.DeepEqual(updated.ValidationLoops, frozen) {
		t.Fatalf("admitted plan followed later config edits: %#v, %v", updated, err)
	}
}

func TestStartRejectsValidationConfigAboveThreeRounds(t *testing.T) {
	f := newStartFixture(t)
	global := "[review_loop]\nmax_rounds = 4\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := f.start(t); code != 1 || !strings.Contains(output, "config_invalid") || !strings.Contains(output, "review_loop.max_rounds") {
		t.Fatalf("invalid review cap exit=%d output=%s", code, output)
	}
	if f.fake.CallCount("tab.create") != 0 || f.fake.CallCount("agent.start") != 0 {
		t.Fatalf("invalid loop config allocated Worker resources: %#v", f.fake.Calls)
	}
}

func TestStartRejectsBriefReviewRoundsAboveConfiguredCap(t *testing.T) {
	f := newStartFixture(t)
	global := `[defaults]
merge_mode = "local"

[profiles.claude]
kind = "claude"

[dispatch.default]
use = "claude"

[review_loop]
max_rounds = 2
`
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	brief := "---\ntype: change\ntitle: Launch probe\ndone_when: the Worker acts\nreview_rounds: 3\n---\nCreate a committed file.\n"
	if err := os.WriteFile(f.brief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := f.start(t); code != 1 || !strings.Contains(output, "brief_invalid") || !strings.Contains(output, "cannot exceed") {
		t.Fatalf("raised Brief cap exit=%d output=%s", code, output)
	}
	if f.fake.CallCount("tab.create") != 0 || f.fake.CallCount("agent.start") != 0 {
		t.Fatalf("invalid Brief allocated Worker resources: %#v", f.fake.Calls)
	}
}

func TestAdmittedCodexInstructionsDoNotReadCurrentHarnessConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEX_HOME", root)
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte("developer_instructions = 'original selected instructions'\napi_key = 'unconsumed credential'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inputs, err := selectedSkillInputs(config.Config{}, "change", "codex")
	if err != nil {
		t.Fatal(err)
	}
	plan := &taskplan.Plan{Inputs: inputs}
	if err := os.WriteFile(filepath.Join(root, "config.toml"), []byte("developer_instructions = 'edited instructions'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, err := appendAdmittedSkillArgs("codex", []string{"-c", `developer_instructions="Profile instructions"`}, posseLaunchSkills{CodexInstructions: "frozen skills"}, plan)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(args)
	if !strings.Contains(string(encoded), "original selected instructions") || strings.Contains(string(encoded), "edited instructions") || strings.Contains(string(encoded), "unconsumed credential") {
		t.Fatalf("launch followed mutable or unconsumed config: %s", encoded)
	}
	for _, input := range inputs {
		if strings.Contains(string(input.Bytes), "unconsumed credential") {
			t.Fatal("snapshotted unrelated credential")
		}
	}
}

func TestSkillSelectionIsFrozenIntoThePlan(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	cfg := config.Config{Skills: config.Skills{Change: []string{"posse-tdd"}, Review: []string{"posse-review"}}}
	inputs, err := selectedSkillInputs(cfg, "change", "claude")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := skillInputNames(inputs), []string{"posse", "posse-setup", "posse-down", "posse-update", "posse-better-each-day", "posse-tdd"}; !slices.Equal(got, want) {
		t.Fatalf("Change Worker skills = %v, want %v", got, want)
	}
	resolve := func(kind string, inputs []taskplan.Input) taskplan.Plan {
		t.Helper()
		root := t.TempDir()
		plan, err := taskplan.Resolve(taskplan.Request{
			Brief:     taskplan.Select("brief", "change.md", []byte("---\ntype: change\ntitle: Change\ndone_when: published\n---\n")),
			Inputs:    inputs,
			Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
			Launch:    taskplan.Launch{ProfileName: "worker", Profile: config.Profile{Kind: kind}},
			Review:    "none", Delivery: "pr", Autonomy: config.Autonomy{Review: "ask", Merge: "ask"},
			Paths: taskplan.Paths{Scratch: filepath.Join(root, "scratch"), Output: filepath.Join(root, "output")},
		})
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	edited := config.Config{Skills: config.Skills{Change: []string{"posse-deslop"}}}
	reconfigured, err := selectReconfiguredLaunchInputs(resolve("codex", inputs), edited)
	if err != nil {
		t.Fatal(err)
	}
	if got := skillInputNames(reconfigured.Inputs); !slices.Equal(got, skillInputNames(inputs)) {
		t.Fatalf("reconfigured plan skills = %v, want the admitted %v", got, skillInputNames(inputs))
	}
	reconfigured, err = selectReconfiguredLaunchInputs(resolve("pi", nil), edited)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := skillInputNames(reconfigured.Inputs), []string{"posse", "posse-setup", "posse-down", "posse-update", "posse-better-each-day", "posse-deslop"}; !slices.Equal(got, want) {
		t.Fatalf("plan without frozen skills selected %v, want %v", got, want)
	}
}

func TestAddedMemberPlanUsesDeliveryOverrideAsReviewSource(t *testing.T) {
	fixture := newWorkspaceMergeFixture(t, `[defaults]
merge_mode = "local"
review = "none"
auto_teardown = "never"
[repositories.e2e-tool]
target_branch = "release"
delivery = "local"
`, []string{"worker"}, []string{"worker"})
	gitTest(t, filepath.Join(fixture.workspace, "e2e-tool"), "branch", "release", "main")
	admitRunningWorkspacePlan(t, fixture)
	ctx := context.Background()
	if err := fixture.db.UpdateTaskWorkspace(ctx, fixture.task.ID, "w1", "w1:p2"); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.UpdateTaskLaunch(ctx, fixture.task.ID, fixture.task.WorktreePath, "w1", "w1:p2", fixture.task.PaneLabel, "worker"); err != nil {
		t.Fatal(err)
	}
	fake := fixture.service.Herdr.(*herdr.Fake)
	fake.SnapshotValue.Panes = append(fake.SnapshotValue.Panes, herdr.Pane{PaneID: "w1:p2", WorkspaceID: "w1", Label: fixture.task.PaneLabel, Agent: "claude", AgentStatus: "idle"})
	outcomeCLI(t, fixture.service, 0, "task", "add-member", "t1", "e2e-tool", "--base", "main", "--user-approved", "Add e2e-tool to this Task")
	planTask, err := fixture.db.TaskByID(ctx, fixture.project.ID, fixture.task.ID)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := planTask.AdmittedPlan()
	if err != nil || plan == nil || len(plan.Execution.Members) != 2 {
		t.Fatalf("admitted plan was not revised with the Member: %#v, %v", plan, err)
	}
	if got := plan.Execution.Members[1].ReviewSource; got != "repositories.e2e-tool.delivery" {
		t.Fatalf("Member ReviewSource = %q, want repositories.e2e-tool.delivery", got)
	}
}

func skillInputNames(inputs []taskplan.Input) []string {
	var names []string
	for _, input := range inputs {
		if input.Role == "skill" {
			names = append(names, input.Source)
		}
	}
	return names
}
