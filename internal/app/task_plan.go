package app

import (
	"context"

	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/store"
)

func resolveLaunch(resolution dispatch.Resolution, kinds map[string]config.Kind) (store.Launch, error) {
	kind, ok := kinds[resolution.Resolved.Kind]
	if !ok {
		return store.Launch{}, cli.Fail("config_invalid", "Task Profile uses unknown agent kind "+resolution.Resolved.Kind)
	}
	// Lead-only launch and delivery settings are not inputs to a Worker contract.
	kind = config.Kind{AutoApproveArgs: kind.AutoApproveArgs, ModelArgs: kind.ModelArgs, EffortArgs: kind.EffortArgs, ResumeArgs: kind.ResumeArgs,
		Prepare: kind.Prepare, BackgroundCommands: kind.BackgroundCommands, Steer: kind.Steer, InterruptKeys: kind.InterruptKeys}
	args := workerAgentArgs(resolution.Resolved, kind, "")
	if resolution.Resolved.Kind == "codex" {
		if _, err := mergeCodexDeveloperInstructionsWithBase(args, "", ""); err != nil {
			return store.Launch{}, err
		}
	}
	identity := configuredLaunchIdentity(resolution.Profile, resolution.Resolved, kind, args)
	return store.Launch{ProfileName: resolution.Profile, DispatchRule: resolution.Rule, Profile: resolution.Resolved, Kind: kind, Args: args,
		ConfiguredModel: identity.ConfiguredModel, ModelKnown: identity.ModelKnown}, nil
}

func resolveTaskPlan(ctx context.Context, home string, project store.Project, cfg config.Config, task store.Task, resolution dispatch.Resolution, briefPath string, briefData []byte, members []taskMember, choice *store.UserChoice) (store.Plan, error) {
	brief, err := dispatch.ParseBriefText(string(briefData))
	if err != nil {
		return store.Plan{}, err
	}
	if project.IsDirectory() {
		return store.Plan{}, executionUnavailable(project)
	}
	launch, err := resolveLaunch(resolution, cfg.Kinds)
	if err != nil {
		return store.Plan{}, err
	}
	execution := store.Execution{Mode: "sandbox", Scope: project.Kind, Base: task.BaseRef, Target: task.TargetBranch, RootContext: brief.RootContext}
	if !project.HasMembers() && execution.Target == "" {
		execution.Target = project.DefaultBranch
	}
	if execution.Scope == "" {
		execution.Scope = "repo"
	}
	if !project.HasMembers() && pinsBase(cfg, brief, "", project.DefaultBranch) {
		execution.BaseCommit, err = selectedBaseCommit(ctx, project.Root, task.BaseRef)
		if err != nil {
			return store.Plan{}, err
		}
	}
	for _, member := range members {
		selected := store.Member{Name: member.Name, Path: member.Path, Base: member.BaseRef, BaseCommit: member.BaseCommit, Target: defaultValue(member.TargetBranch, member.DefaultBranch), Delivery: member.MergeMode}
		if member.BaseCommit == "" && pinsBase(cfg, brief, member.Name, member.DefaultBranch) {
			selected.BaseCommit, err = selectedBaseCommit(ctx, member.Root, member.BaseRef)
			if err != nil {
				return store.Plan{}, err
			}
		}
		execution.Members = append(execution.Members, selected)
	}
	if project.Kind == store.ProjectKindRepo && len(execution.Members) == 1 {
		execution.Base, execution.BaseCommit, execution.Target = execution.Members[0].Base, execution.Members[0].BaseCommit, execution.Members[0].Target
	}
	preferences, err := preferenceSources(home, project, "worker")
	if err != nil {
		return store.Plan{}, err
	}
	var inputs []store.Input
	selectedInputs, err := freezeSelectedInputs(project, members, brief.Inputs)
	if err != nil {
		return store.Plan{}, fmt.Errorf("selected Brief input: %w", err)
	}
	inputs = append(inputs, selectedInputs...)
	for _, source := range preferences {
		if !source.Exists {
			continue
		}
		input := store.Select("preferences", source.Path, []byte(source.Content))
		input.Layer = source.Layer
		inputs = append(inputs, input)
	}
	knowledge, err := knowledgePlanInputs(home, project, cfg)
	if err != nil {
		return store.Plan{}, err
	}
	inputs = append(inputs, knowledge...)
	skills, err := selectedSkillInputs(cfg, task.Type, launch.Profile.Kind)
	if err != nil {
		return store.Plan{}, err
	}
	inputs = append(inputs, skills...)
	root, err := filepath.Abs(home)
	if err != nil {
		return store.Plan{}, err
	}
	// The owning home already exists. Resolve it just as Task scratch does.
	root = resolvedPath(root)
	source := briefPath
	if source != "-" {
		source, err = filepath.Abs(source)
		if err != nil {
			return store.Plan{}, err
		}
	}
	delivery := projectMergeMode(ctx, project, cfg)
	if project.HasMembers() {
		delivery = task.MergeMode
	}
	return store.Resolve(store.Request{Brief: store.Select("brief", source, briefData), Inputs: inputs, Execution: execution, Launch: launch,
		ReviewOf: task.ReviewsTaskID, Delivery: delivery,
		Autonomy: cfg.Autonomy, ConfigSources: cfg.Files, UserChoice: choice, ProseLanguage: artifactProseLanguage,
		Paths:           store.Paths{Scratch: filepath.Join(root, "scratch", project.Name, "{task}"), Output: filepath.Join(root, "projects", project.Name, "tasks", "{task}")},
		ValidationLoops: &store.ValidationLoops{CI: cfg.CILoop},
		MergeMethod:     cfg.Defaults.MergeMethod, Pool: config.Pool{Clean: cfg.Pool.Clean, Setup: cfg.Pool.Setup},
		DeleteBranchOnMerge: cfg.Defaults.DeleteBranchOnMerge})
}

// Restore files absent after a crash from the admitted inputs, never from
// mutable Brief, preferences or Profile sources. Existing launch text is kept.
func restoreAdmittedLaunchFiles(home string, project store.Project, task store.Task, plan *store.Plan) error {
	if err := writeSelectedInputFiles(plan.Paths.Output, plan.Inputs); err != nil {
		return err
	}
	launchPath := filepath.Join(plan.Paths.Output, "launch.md")
	if _, err := os.Stat(launchPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	brief, err := dispatch.ParseHistoricalBriefText(string(plan.Inputs[0].Bytes))
	if err != nil {
		return err
	}
	var members []taskMember
	for _, member := range plan.Execution.Members {
		members = append(members, taskMember{repoTarget: repoTarget{Name: member.Name, DefaultBranch: member.Target}, Path: member.Path, BaseRef: member.Base, TargetBranch: member.Target, MergeMode: member.Delivery})
	}
	contents := workerProtocol(home, project, task, brief, plan.Paths.Scratch, plan.Execution.RootContext, members) + selectedInputProtocol(plan.Paths.Output, plan.Inputs) + roleSkillProtocol(plan, task) + workspaceProtocol(project, members, plan.Execution.RootContext) + workerWaitRules(plan.Launch.Kind) + "\n\n" + brief.Body + "\n"
	contents = appendPreferenceInstructions(contents, "worker", planPreferences(plan))
	contents = appendKnowledgeInstructions(contents, project, planKnowledge(plan))
	return writeFile(launchPath, []byte(contents))
}

func planPreferences(plan *store.Plan) []preferenceSource {
	var sources []preferenceSource
	for _, input := range plan.Inputs {
		if input.Role == "preferences" {
			sources = append(sources, preferenceSource{Layer: input.Layer, Path: input.Source, Content: string(input.Bytes), Exists: true})
		}
	}
	return sources
}

func (s *Service) status(ctx *axi.Context, args []string) error {
	if len(args) == 1 && args[0] == "--context" {
		return s.context(ctx, nil)
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	if !s.workerCaller(ctx.Context, home) {
		return s.taskStatus(ctx, args)
	}
	// Bare Worker status must not prepare the Project or read mutable config.
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return err
	}
	defer db.Close()
	task, err := s.workerTask(ctx.Context, db)
	if err != nil {
		if store.IsBusy(err) {
			return err
		}
		return cli.Fail("not_in_task", "cannot find this Worker's Task", "Run `posse status` from the Worker's pane or Sandbox")
	}
	if len(args) != 0 {
		if args[0] != taskIDString(task.Seq) {
			return axi.Usage("a Worker may inspect only its own status", "Do not read another Task's Sandbox: its files may be unfinished. Ask the Lead for its Report or what you need from it with `posse signal ask \"<question>\"`")
		}
		return s.taskStatus(ctx, args)
	}
	plan, err := task.AdmittedPlan()
	if err != nil {
		return admittedPlanFailure(err)
	}
	admission := "legacy"
	if plan != nil {
		admission = "admitted"
	}
	output := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: string(task.State)}, {Key: "admission", Value: admission}, {Key: "launches", Value: task.Launches}}
	if task.Declared != "" {
		output = append(output, axi.Field{Key: "declared", Value: task.Declared})
	}
	if task.DoneRefused != "" {
		output = append(output, axi.Field{Key: "done_refused", Value: task.DoneRefused})
	}
	if plan != nil {
		output = append(output, axi.Field{Key: "plan", Value: planSummary(plan)})
	}
	help := []any{"Run `posse brief` for the launch Brief, or `posse status " + taskIDString(task.Seq) + "` for the original Brief"}
	return ctx.Print(append(output, axi.Field{Key: "help", Value: help}))
}

// planSummary leaves out the launch inputs, which make a frozen plan tens of KB.
func planSummary(plan *store.Plan) axi.Object {
	return axi.Object{{Key: "version", Value: plan.Version}, {Key: "revision", Value: plan.Revision}, {Key: "type", Value: plan.Type}, {Key: "delivery", Value: plan.Delivery}}
}

func admittedPlanFailure(err error) error {
	if _, ok := err.(*dispatch.BriefError); ok {
		return cli.Fail("brief_invalid", err.Error())
	}
	return cli.Fail("usage", fmt.Sprintf("Task execution plan refused: %v", err))
}

func selectedSkillInputs(cfg config.Config, taskType, kind string) ([]store.Input, error) {
	var inputs []store.Input
	if kind == "codex" {
		instructions, err := codexConfigDeveloperInstructions()
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, store.Select("codex-developer-instructions", "Codex config: developer_instructions", []byte(instructions)))
	}
	if kind == "claude" || kind == "codex" || kind == "pi" {
		skills, err := roleSkillInputs(cfg, taskType)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, skills...)
	}
	return inputs, nil
}

func selectReconfiguredLaunchInputs(plan store.Plan, cfg config.Config) (store.Plan, error) {
	kind := plan.Launch.Profile.Kind
	var inputs []store.Input
	hasSkills := false
	for _, input := range plan.Inputs {
		switch input.Role {
		case "launch-settings", "execution-settings", "codex-developer-instructions":
			continue
		case "skill":
			hasSkills = true
		}
		inputs = append(inputs, input)
	}
	if !hasSkills {
		selected, err := selectedSkillInputs(cfg, plan.Type, kind)
		if err != nil {
			return store.Plan{}, err
		}
		inputs = append(inputs, selected...)
	} else if kind == "codex" {
		instructions, err := codexConfigDeveloperInstructions()
		if err != nil {
			return store.Plan{}, err
		}
		inputs = append(inputs, store.Select("codex-developer-instructions", "Codex config: developer_instructions", []byte(instructions)))
	}
	plan.Inputs = inputs
	return plan, nil
}

func appendAdmittedSkillArgs(kind string, args []string, skills posseLaunchSkills, plan *store.Plan) ([]string, error) {
	if plan != nil && kind == "codex" {
		for _, input := range plan.Inputs {
			if input.Role == "codex-developer-instructions" {
				return mergeCodexDeveloperInstructionsWithBase(args, skills.CodexInstructions, string(input.Bytes))
			}
		}
		return nil, fmt.Errorf("admitted plan has no selected Codex developer instructions")
	}
	return appendPosseSkillLaunchArgs(kind, args, skills)
}

func branchSelection(scalar string, byRepo map[string]string, repo string) (string, bool) {
	if branch, ok := byRepo[repo]; ok {
		return branch, true
	}
	return scalar, scalar != ""
}

func configTargetBranch(cfg config.Config, repo string, defaultBranch string) (string, bool) {
	branch := defaultValue(cfg.Repositories[repo].TargetBranch, cfg.Defaults.TargetBranch)
	return defaultValue(branch, defaultBranch), branch != ""
}

func validateBranchMapMembers(field string, branches map[string]string, requested []string) error {
	for name := range branches {
		if !slices.Contains(requested, name) {
			return cli.Fail("brief_invalid", fmt.Sprintf("%s names member %s that this Task does not include", field, name), "Add the member to `repos:` or remove it from the branch map")
		}
	}
	return nil
}

func selectedBranchRef(ctx context.Context, root, branch, field string) (string, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return "", cli.Fail("brief_invalid", field+" branch cannot be empty")
	}
	if _, err := gitOutput(ctx, root, "check-ref-format", "refs/heads/"+branch); err != nil {
		return "", cli.Fail("brief_invalid", fmt.Sprintf("%s branch %q is not a valid Git branch name", field, branch)+": "+err.Error())
	}
	if _, err := gitOutput(ctx, root, "remote", "get-url", "origin"); err == nil {
		ref := "refs/heads/" + branch
		output, err := gitOutput(ctx, root, "ls-remote", "--heads", "origin", ref)
		if err != nil {
			return "", cli.Fail("brief_invalid", "could not validate "+field+" branch "+branch+" on origin: "+err.Error()).WithRetry(true)
		}
		found := false
		for _, line := range strings.Split(output, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[1] == ref {
				found = true
				break
			}
		}
		if !found {
			return "", cli.Fail("brief_invalid", fmt.Sprintf("%s branch %q does not exist on origin", field, branch), "Push the branch to origin or choose an existing branch; after a Task merges, start from its target")
		}
		// Admission is read-only. Sandbox acquisition fetches a selected base
		// only after all choices have been admitted.
		return "refs/remotes/origin/" + branch, nil
	}
	localRef := "refs/heads/" + branch
	if _, err := gitOutput(ctx, root, "rev-parse", "--verify", localRef+"^{commit}"); err != nil {
		return "", cli.Fail("brief_invalid", fmt.Sprintf("%s branch %q does not exist", field, branch), "Create the branch locally or choose an existing branch; after a Task merges, start from its target")
	}
	return localRef, nil
}

func targetBranchForTask(cfg config.Config, brief dispatch.Brief, repo string, defaultBranch string) (string, bool) {

	if branch, ok := branchSelection(brief.Target, brief.TargetByRepo, repo); ok {
		return branch, true
	}
	return configTargetBranch(cfg, repo, defaultBranch)
}

func baseFromTarget(cfg config.Config, brief dispatch.Brief, repo string, defaultBranch string) bool {
	if brief.Type != "change" {
		return false
	}
	if _, explicit := branchSelection(brief.Base, brief.BaseByRepo, repo); explicit {
		return false
	}
	target, selected := targetBranchForTask(cfg, brief, repo, defaultBranch)
	return selected && target != defaultBranch
}

func pinsBase(cfg config.Config, brief dispatch.Brief, repo string, defaultBranch string) bool {

	_, explicit := branchSelection(brief.Base, brief.BaseByRepo, repo)
	return !hasLandedPrerequisite(brief.After) && (explicit || baseFromTarget(cfg, brief, repo, defaultBranch))
}

func startPlanFields(cfg config.Config, project store.Project, brief dispatch.Brief, plan store.Plan, warnings ...any) axi.Object {
	var fields axi.Object
	warnings = append(warnings, briefSkillWarnings(cfg, brief.Type, brief.Title+"\n"+brief.Body)...)
	if brief.Type == "change" {
		branches, branchWarnings := startBranchPlan(project, plan)
		fields = append(fields, axi.Field{Key: "delivery", Value: plan.Delivery}, axi.Field{Key: "branches", Value: branches})
		warnings = append(warnings, branchWarnings...)
	} else if brief.Type == "research" && len(plan.Execution.Members) > 0 && len(plan.Dependencies) == 0 {
		warnings = append(warnings, "Research Task uses local refs; origin was not checked.")
	}
	if len(warnings) > 0 {
		fields = append(fields, axi.Field{Key: "warnings", Value: warnings})
	}
	return fields
}

func startBranchPlan(project store.Project, plan store.Plan) ([]axi.Object, []any) {
	type branchPlan struct{ repo, base, commit, target string }
	selected := []branchPlan{{project.Name, plan.Execution.Base, plan.Execution.BaseCommit, plan.Execution.Target}}
	if project.HasMembers() {
		selected = selected[:0]
		for _, member := range plan.Execution.Members {
			selected = append(selected, branchPlan{member.Name, member.Base, member.BaseCommit, member.Target})
		}
	}
	rows, warnings := []axi.Object{}, []any{}
	for _, branch := range selected {
		base := strings.TrimPrefix(strings.TrimPrefix(branch.base, "refs/remotes/origin/"), "refs/heads/")
		rows = append(rows, axi.Object{{Key: "repo", Value: branch.repo}, {Key: "base", Value: base}, {Key: "base_commit", Value: branch.commit}, {Key: "target", Value: branch.target}})
		if base != branch.target {
			warnings = append(warnings, fmt.Sprintf("%s: base %s differs from target %s", branch.repo, base, branch.target))
		}
	}
	return rows, warnings
}
