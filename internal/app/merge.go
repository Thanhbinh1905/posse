package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execution"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

const mergeAction = "merge"

var errMergeDeferred = errors.New("branch is behind its target or conflicts")

func mergeAuthorityAtAction(task store.Task, plan *taskplan.Plan, live config.Config) bool {
	current := live.Autonomy.Merge
	if current == "" {
		current = "ask"
	}
	if plan == nil {
		return task.AutonomyMerge == "auto" && current == "auto"
	}
	for _, grant := range plan.Grants {
		if grant.Name != "autonomy.merge" {
			continue
		}
		if strings.HasPrefix(grant.Source, "brief:") {
			return grant.Value == "auto" && current == "auto"
		}
		if strings.HasPrefix(grant.Source, "effective config: ") {
			return current == "auto"
		}
		return task.AutonomyMerge == "auto" && current == "auto"
	}
	return task.AutonomyMerge == "auto" && current == "auto"
}

func (s *Service) recordMergeAuthority(ctx context.Context, db *store.DB, project store.Project, task store.Task, plan *taskplan.Plan, cfg config.Config, quote string) error {
	actor := s.configCaller(ctx, db).role
	if strings.TrimSpace(quote) != "" {
		actor = "user"
	} else if actor != "user" {
		actor = "lead"
	}
	sources, err := cfg.EffectiveSources()
	if err != nil {
		return err
	}
	configKey, configValue := "autonomy.merge", cfg.Autonomy.Merge
	if cfg.Autonomy.Yolo {
		configKey, configValue = "autonomy.yolo", "true"
	}
	observed := fmt.Sprintf(`{"key":%q,"value":%q,"source":%q}`, configKey, configValue, strings.Join(sources[configKey], ","))
	return db.RecordMergeAuthority(ctx, task.ID, project.ID, quote, actor, mergeAuthoritySource(task, plan, cfg), configKey, configValue, observed)
}

func mergeAuthoritySource(task store.Task, plan *taskplan.Plan, live config.Config) string {
	if plan != nil {
		for _, grant := range plan.Grants {
			if grant.Name == "autonomy.merge" {
				if strings.HasPrefix(grant.Source, "brief:") || !strings.HasPrefix(grant.Source, "effective config: ") {
					return grant.Source
				}
				return "current Project config"
			}
		}
	}
	if task.AutonomyMerge != "" && task.AutonomyMerge != live.Autonomy.Merge {
		return "legacy grant and current Project config"
	}
	return "current Project config"
}

// mergeMember is one repository of a Task's delivery: the Task itself in a
// repository Project, or one member of a workspace Task. project and task are
// seen as that member, so the repository helpers apply unchanged.
type mergeMember struct {
	name    string
	project store.Project
	task    store.Task
	repo    *store.TaskRepo
	mirror  string
	head    string
	changed bool
}

func (m mergeMember) label() string {
	if m.name == "" {
		return ""
	}
	return m.name + ": "
}

func (m mergeMember) merged() bool { return m.repo != nil && m.repo.State == store.TaskRepoMerged }

// declaredHeads returns the heads of the latest done, keyed by member name ("" in
// a repository Project).
func declaredHeads(ctx context.Context, db *store.DB, task store.Task) (map[string]string, error) {
	signals, err := db.TaskSignals(ctx, task.ID, 50)
	if err != nil {
		return nil, err
	}
	for _, signal := range signals {
		if signal.Verb != "done" {
			continue
		}
		var data struct {
			Heads map[string]string `json:"heads"`
		}
		_ = json.Unmarshal([]byte(signal.DataJSON), &data)
		return data.Heads, nil
	}
	return nil, nil
}

func (s *Service) mergeMembers(ctx context.Context, db *store.DB, project store.Project, task store.Task) ([]mergeMember, error) {
	heads, err := declaredHeads(ctx, db, task)
	if err != nil {
		return nil, err
	}
	var members []mergeMember
	if project.IsWorkspace() {
		views, err := workspaceMembers(ctx, db, project, task)
		if err != nil {
			return nil, err
		}
		if plan, err := task.AdmittedPlan(); err == nil && plan != nil {
			order := map[string]int{}
			for index, member := range plan.Execution.Members {
				order[member.Name] = index + 1
			}
			slices.SortStableFunc(views, func(a, b memberMerge) int { return order[a.repo.Repo] - order[b.repo.Repo] })
		}
		for _, view := range views {
			repo := view.repo
			members = append(members, mergeMember{name: repo.Repo, project: view.project, task: view.task, repo: &repo, mirror: view.target.Root})
		}
	} else {
		members = []mergeMember{{project: project, task: task, mirror: taskRepositoryRoot(project, task)}}
	}
	for index := range members {
		m := &members[index]
		m.head = heads[m.name]
		if m.head == "" && m.repo != nil {
			m.head = m.repo.GatedSHA
		} else if m.head == "" && !project.IsWorkspace() {
			m.head = task.GatedSHA
		}
		if m.head == "" && m.task.Branch != "" {
			m.head, _ = gitOutput(ctx, m.mirror, "rev-parse", "refs/heads/"+m.task.Branch)
		}
		if m.merged() {
			m.changed = true
			continue
		}
		if m.head == "" {
			continue
		}
		base := m.task.BaseRef
		ahead, err := commitsAhead(ctx, m.mirror, base, m.head)
		if err != nil && m.task.WorktreePath != "" {
			ahead, err = commitsAhead(ctx, m.task.WorktreePath, base, m.head)
		}
		// A gated head stays changed after its target absorbed it, so an
		// interrupted merge that already landed is recorded on its rerun.
		gated := m.repo != nil && (m.repo.State == store.TaskRepoGated || m.repo.State == store.TaskRepoMerge) && m.repo.GatedSHA == m.head ||
			m.repo == nil && task.GatedSHA != "" && task.GatedSHA == m.head
		m.changed = err != nil || ahead > 0 || gated
	}
	return members, nil
}

func (s *Service) merge(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("merge", args, map[string]flagSpec{"execute": {boolean: true}, "user-approved": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 1 {
		return axi.Usage("merge requires one Task id")
	}
	execute, quote := parsed.Bool("execute"), strings.TrimSpace(parsed.Flags["user-approved"])
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLead(ctx.Context, db, project); err != nil {
		return err
	}
	if project.IsDirectory() {
		return executionUnavailable(project)
	}
	task, err := s.currentTask(ctx.Context, db, project, parsed.Positionals[0])
	if err != nil {
		return err
	}
	return s.mergeTask(ctx, db, project, task, execute, quote)
}

func (s *Service) mergeTask(ctx *axi.Context, db *store.DB, project store.Project, task store.Task, execute bool, quote string) (returnErr error) {
	id := taskIDString(task.Seq)
	plan, err := task.AdmittedPlan()
	if err != nil {
		return admittedPlanFailure(err)
	}
	if plan != nil && plan.Execution.Mode == "in-place" {
		return axi.Failure("merge_refused", "in-place Tasks never use Merge", false, "Inspect the recorded source changes with `posse show "+id+"`")
	}
	if task.Type != "change" {
		return axi.Failure("merge_refused", "only Change Tasks can be Merged", false)
	}
	if usesRemovedNoMistakes(task) {
		return noMistakesRemoved(task)
	}
	if usesRemovedReviewLoop(task) {
		return reviewLoopRemoved(task)
	}
	if task.Merged() {
		return ctx.Print(axi.Object{{Key: "task", Value: id}, {Key: "state", Value: "merged"}, {Key: "merged_ref", Value: task.MergedRef}, {Key: "result", Value: "Task is already merged"}})
	}
	if !task.Done() {
		return axi.Failure("merge_refused", "Task needs a current done before Merge", false, "Run `posse show "+id+"` to inspect its state")
	}
	cfg, err := config.LoadReadOnly(s.Home, project.Name)
	if err != nil {
		return configFailure(err)
	}
	if execute && !mergeAuthorityAtAction(task, plan, cfg) && quote == "" {
		return axi.Failure("merge_approval_required", "Merge needs User approval", false, "Pass `--user-approved \"<User's words>\"` after the User approves")
	}
	members, err := s.mergeMembers(ctx.Context, db, project, task)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(members, func(m mergeMember) bool { return m.changed }) {
		return axi.Failure("merge_refused", "Task has no change to deliver", false, "Run `posse teardown "+id+"` to finish it")
	}
	if !execute {
		if err := s.recordGatedHeads(ctx.Context, db, task, members); err != nil {
			return err
		}
		return ctx.Print(s.mergeResult(task, members, "merging", "", nil, "Run `posse merge "+id+" --execute` after `merge_ready`"))
	}
	action, err := s.startTaskActionWithPayload(ctx.Context, db, project.ID, task.ID, mergeAction, marshalJSON(map[string]any{"user_quote": quote}))
	if err != nil {
		if store.IsOnlyBusy(err) {
			return axi.Failure("store_busy", "the store was busy while recording the merge action", true, "Retry the command after the store is available")
		}
		return axi.Failure("intent_active", "Task already has an unfinished command", true, err.Error())
	}
	actionOpen := true
	end := func(finish func(context.Context, int64, int) error) error {
		actionOpen = false
		return finish(ctx.Context, action.ID, action.ProcessID)
	}
	defer func() {
		if actionOpen {
			if err := db.RefuseAction(ctx.Context, action.ID, action.ProcessID); returnErr == nil {
				returnErr = err
			}
		}
	}()
	if err := s.recordGatedHeads(ctx.Context, db, task, members); err != nil {
		return err
	}
	authorized := false
	authorize := func() error {
		if authorized {
			return nil
		}
		authorized = true
		return s.recordMergeAuthority(ctx.Context, db, project, task, plan, cfg, quote)
	}
	blocked := func(m mergeMember, cause error) error {
		reason := "refused"
		var failure *axi.Error
		switch {
		case errors.Is(cause, errMergeDeferred):
			reason = "behind_or_conflict"
		case errors.As(cause, &failure) && failure.Code == "merge_target_busy":
			reason = "root_dirty"
		case errors.As(cause, &failure):
			reason = failure.Code
		}
		_, err := db.CreateNotice(ctx.Context, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "merge_blocked",
			Summary:  task.Title + ": " + m.label() + "merge blocked: " + cause.Error(),
			DataJSON: marshalJSON(map[string]any{"action_id": action.ID, "reason": reason, "repo": m.name})})
		return err
	}
	if err := requireNoChangesRequested(ctx.Context, db, task); err != nil {
		return errors.Join(err, blocked(mergeMember{}, err))
	}
	merged := 0
	for index := range members {
		m := &members[index]
		if m.merged() {
			merged++
		}
		if !m.changed || m.merged() {
			continue
		}
		crashActionAt(mergeAction, "before", "merge")
		mergedRef, mergeErr := s.mergeMember(ctx.Context, db, cfg, task, *m)
		if mergeErr == nil {
			crashActionAt(mergeAction, "after", "merge")
			mergeErr = s.recordMemberMerge(ctx.Context, db, task, m, mergedRef)
			crashActionAt(mergeAction, "after", "merged_ref.record")
		}
		if mergeErr == nil {
			mergeErr = authorize()
		}
		if mergeErr == nil {
			merged++
			continue
		}
		if err := blocked(*m, mergeErr); err != nil {
			return errors.Join(mergeErr, err)
		}
		help := "Run `posse merge " + id + " --execute` again after the blocking reason clears"
		switch {
		case errors.Is(mergeErr, errMergeDeferred):
			if err := s.queueRefresh(ctx.Context, db, task, *m); err != nil {
				return err
			}
			outcome := "deferred"
			if merged > 0 {
				outcome = "partial"
			}
			if err := end(db.FinishAction); err != nil {
				return err
			}
			return ctx.Print(s.mergeResult(task, members, outcome, m.name, mergeErr, "The Worker was asked to update its branch; run `posse merge "+id+" --execute` after its next done"))
		case merged > 0:
			if err := end(db.PartialAction); err != nil {
				return err
			}
			return ctx.Print(s.mergeResult(task, members, "partial", m.name, mergeErr, help))
		}
		if m.repo == nil {
			gated := task.GatedSHA
			var failure *axi.Error
			if errors.As(mergeErr, &failure) && failure.Code == "branch_moved" {
				gated = ""
			}
			if err := db.SetTaskGatedSHA(ctx.Context, task.ID, gated); err != nil {
				return errors.Join(mergeErr, err)
			}
		}
		return mergeErr
	}
	if err := authorize(); err != nil {
		return err
	}
	if err := end(db.FinishAction); err != nil {
		return err
	}
	return s.finishMerge(ctx, db, project, cfg, task, members)
}

func (s *Service) recordGatedHeads(ctx context.Context, db *store.DB, task store.Task, members []mergeMember) error {
	for _, m := range members {
		if m.repo == nil {
			if m.head != task.GatedSHA {
				if err := db.SetTaskGatedSHA(ctx, task.ID, m.head); err != nil {
					return err
				}
			}
			continue
		}
		if m.merged() || m.repo.State == store.TaskRepoMerge {
			continue
		}
		repo := *m.repo
		repo.State, repo.GatedSHA = store.TaskRepoGated, m.head
		if !m.changed {
			repo.State, repo.GatedSHA = store.TaskRepoUnchanged, ""
		}
		if repo != *m.repo {
			if err := db.UpdateTaskRepo(ctx, repo); err != nil {
				return err
			}
			*m.repo = repo
		}
	}
	return nil
}

// recordMemberMerge stores a merged local member, or a forge merge the watch
// still has to confirm.
func (s *Service) recordMemberMerge(ctx context.Context, db *store.DB, task store.Task, m *mergeMember, mergedRef string) error {
	if m.repo == nil {
		if m.task.MergeMode == "local" {
			return db.UpdateTaskMerge(ctx, task.ID, task.PRURL, mergedRef)
		}
		return nil
	}
	repo := *m.repo
	repo.GatedSHA, repo.State = m.head, store.TaskRepoMerge
	if m.task.MergeMode == "local" {
		repo.State, repo.MergedRef = store.TaskRepoMerged, mergedRef
	}
	if err := db.UpdateTaskRepo(ctx, repo); err != nil {
		return err
	}
	*m.repo = repo
	return nil
}

func (s *Service) finishMerge(out *axi.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, members []mergeMember) error {
	ctx := out.Context
	id := taskIDString(task.Seq)
	if project.IsWorkspace() {
		if _, err := db.SettleWorkspaceTask(ctx, task.ID); err != nil {
			return err
		}
	}
	current, err := db.TaskByID(ctx, project.ID, task.ID)
	if err != nil {
		return err
	}
	if !current.Merged() {
		return out.Print(s.mergeResult(current, members, "merging", "", nil, "Posse raises a Notice when the forge reports the merge"))
	}
	if _, err := s.syncProjectRoot(ctx, db, project, cfg, true); err != nil {
		return err
	}
	result := s.mergeResult(current, members, "merged", "", nil, "")
	if !shouldAutoTeardownMerged(cfg) {
		if err := s.regenerateProjects(ctx, db); err != nil {
			return err
		}
		return out.Print(append(result, axi.Field{Key: "help", Value: []any{"Run `posse teardown " + id + "` to release the Sandbox"}}))
	}
	crashActionAt("merge", "after", "teardown.ready")
	teardown, completedElsewhere, err := s.teardownMergedTask(ctx, db, project, cfg, current)
	if err != nil {
		return err
	}
	result = append(result, axi.Field{Key: "teardown", Value: "torn-down"})
	if !completedElsewhere {
		result = withTeardownDetails(append(result, axi.Field{Key: "closed_panes", Value: teardown.Panes.Closed}, axi.Field{Key: "branch_removed", Value: teardown.BranchRemoved}, axi.Field{Key: "remote_branch_removed", Value: teardown.RemoteBranchRemoved}), teardown)
	}
	return out.Print(append(result, axi.Field{Key: "help", Value: []any{"The Task Report remains in its Project record"}}))
}

// teardownMergedTask reports success only after the Task reaches torn-down.
func (s *Service) teardownMergedTask(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task) (teardownResult, bool, error) {
	current, err := db.TaskByID(ctx, project.ID, task.ID)
	if err != nil {
		return teardownResult{}, false, err
	}
	if current.State == store.StateClosed {
		return teardownResult{AlreadyTornDown: true}, true, nil
	}
	result, err := s.teardownTask(ctx, db, project, cfg, current, false, "")
	if err == nil {
		return result, result.AlreadyTornDown, nil
	}
	var commandError *axi.Error
	if !errors.As(err, &commandError) || commandError.Code != "intent_active" {
		return result, false, err
	}
	activeError := err
	if err := waitForTaskTeardown(ctx, db, project.ID, task.ID); err != nil {
		return result, false, err
	}
	current, err = db.TaskByID(ctx, project.ID, task.ID)
	if err != nil {
		return result, false, err
	}
	if current.State == store.StateClosed {
		return teardownResult{AlreadyTornDown: true}, true, nil
	}
	return result, false, activeError
}

func (s *Service) teardown(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("teardown", args, map[string]flagSpec{"discard": {boolean: true}, "keep-branch": {boolean: true}, "user-approved": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 1 {
		return axi.Usage("teardown requires one Task id")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLead(ctx.Context, db, project); err != nil {
		return err
	}
	task, err := s.currentTask(ctx.Context, db, project, parsed.Positionals[0])
	if err != nil {
		return err
	}
	if task.Done() && !task.Merging {
		needsPRPoll := task.PRURL != ""
		if project.IsWorkspace() {
			repos, err := db.TaskRepos(ctx.Context, task.ID)
			if err != nil {
				return err
			}
			for _, repo := range repos {
				needsPRPoll = needsPRPoll || repo.PRURL != ""
			}
		}
		if needsPRPoll {
			cfg, err := config.Load(home, project.Name)
			if err != nil {
				return configError(err)
			}
			if err := s.pollProjectPullRequests(ctx.Context, db, project, cfg, true); err != nil {
				return err
			}
			task, err = db.TaskByID(ctx.Context, project.ID, task.ID)
			if err != nil {
				return err
			}
		}
	}
	if task.State == store.StateClosed {
		if _, err := s.finishSettledTeardownAction(ctx.Context, db, project.ID, task.ID); err != nil {
			return err
		}
		dependants, err := s.holdQueuedDependants(ctx.Context, db, project, task)
		if err != nil {
			return err
		}
		fields := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}, {Key: "already_torn_down", Value: true}}
		if len(dependants) > 0 {
			fields = append(fields, axi.Field{Key: "dependants", Value: dependants})
		}
		return ctx.Print(fields)
	}
	if task.State == store.StateQueued {
		if err := db.CloseTask(ctx.Context, task.ID, store.ClosedDiscarded); err != nil {
			return err
		}
		dependants, err := s.holdQueuedDependants(ctx.Context, db, project, task)
		if err != nil {
			return err
		}
		fields := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}}
		if len(dependants) > 0 {
			fields = append(fields, axi.Field{Key: "dependants", Value: dependants})
		}
		fields = append(fields, axi.Field{Key: "help", Value: []any{"Queued Task canceled without allocating a Sandbox, pane or branch"}})
		return ctx.Print(fields)
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	if _, err := recordTaskUsage(ctx.Context, db, task, cfg); err != nil {
		return err
	}
	plan, planErr := task.AdmittedPlan()
	if planErr != nil {
		return admittedPlanFailure(planErr)
	}
	inPlace := plan != nil && plan.Execution.Mode == "in-place"
	quote := parsed.Flags["user-approved"]
	if inPlace && !parsed.Bool("discard") && !task.Done() && strings.TrimSpace(quote) == "" {
		return axi.Failure("decision_required", "in-place work without a current done requires a User choice to relaunch or preserve", false, "Answer the recovery Decision with `preserve`, or pass `--user-approved \"<User's words>\"` to preserve and stop it")
	}
	if parsed.Bool("discard") {
		if inPlace {
			return axi.Failure("teardown_refused", "in-place source changes cannot be discarded or rolled back", false, "Run `posse teardown <task>` to stop the Worker and preserve its output")
		}
		if strings.TrimSpace(quote) == "" {
			return axi.Failure("teardown_refused", "discard requires a recorded User approval quote", false, "Pass `--discard --user-approved \"<User's words>\"`")
		}
		if task.Merged() {
			return axi.Failure("teardown_refused", "a merged Task cannot be discarded", false)
		}
		result, err := s.teardownTask(ctx.Context, db, project, cfg, task, true, quote, teardownOptions{keepBranch: parsed.Bool("keep-branch")})
		if err != nil {
			return err
		}
		return ctx.Print(withTeardownDetails(axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}, {Key: "closed_panes", Value: result.Panes.Closed}, {Key: "foreign_panes", Value: result.Panes.Foreign}, {Key: "branch_removed", Value: result.BranchRemoved}, {Key: "remote_branch_removed", Value: result.RemoteBranchRemoved}}, result))
	}
	if !inPlace && !task.Merged() && !task.Done() && !(task.Type == "review" && (task.Declared == "fail" || task.AgentStatus == store.AgentStatusNoPane || task.AgentStatus == store.AgentStatusNoAgent)) {
		empty, err := s.failedStartEmpty(ctx.Context, db, project, task)
		if err != nil {
			return err
		}
		if !empty {
			return axi.Failure("teardown_refused", "unmerged work requires --discard and User approval", false, "a live Worker needs a User-approved cancellation", "Pass `--discard --user-approved \"<User's words>\"`")
		}
	}
	cfg, err = s.prepareTaskProject(ctx.Context, db, project, task.ID)
	if err != nil {
		return err
	}
	preserveQuote := ""
	if inPlace && !task.Done() {
		preserveQuote = quote
	}
	result, err := s.teardownTask(ctx.Context, db, project, cfg, task, false, preserveQuote, teardownOptions{keepBranch: parsed.Bool("keep-branch")})
	if err != nil {
		return err
	}
	return ctx.Print(withTeardownDetails(axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}, {Key: "closed_panes", Value: result.Panes.Closed}, {Key: "foreign_panes", Value: result.Panes.Foreign}, {Key: "branch_removed", Value: result.BranchRemoved}, {Key: "remote_branch_removed", Value: result.RemoteBranchRemoved}}, result))
}

func reportedTask(task store.Task) bool {
	return task.Type != "change" && task.Done()
}

type teardownOptions struct {
	keepBranch       bool
	keepPullRequests bool
}

func (s *Service) teardownTask(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, discardable bool, quote string, options ...teardownOptions) (result teardownResult, returnErr error) {
	var option teardownOptions
	if len(options) > 0 {
		option = options[0]
	}
	keepBranch := option.keepBranch
	if discardable {
		if strings.TrimSpace(quote) == "" {
			return result, axi.Failure("teardown_refused", "discard requires a recorded User approval quote", false, "Pass `--discard --user-approved \"<User's words>\"`")
		}
		if task.Merged() {
			return result, axi.Failure("teardown_refused", "a merged Task cannot be discarded", false)
		}
	}
	release, err := s.holdTaskTeardown(ctx, db, task.ID)
	if err != nil {
		return result, err
	}
	defer release()
	var intent store.Action
	payload := marshalJSON(map[string]any{"discard": discardable, "user_quote": quote, "keep_branch": keepBranch, "keep_pull_requests": option.keepPullRequests})
	intent, err = s.startTaskActionWithPayload(ctx, db, project.ID, task.ID, "teardown", payload)
	if err != nil {
		settled, settleErr := s.finishSettledTeardownAction(ctx, db, project.ID, task.ID)
		if settleErr != nil {
			return result, settleErr
		}
		if settled {
			result.AlreadyTornDown = true
			return result, nil
		}
		return result, axi.Failure("intent_active", "Task already has an unfinished command", true, err.Error())
	}
	intentFinished := false
	defer func() {
		if intentFinished {
			return
		}
		if returnErr != nil {
			returnErr = errors.Join(returnErr, db.FailAction(context.WithoutCancel(ctx), intent, returnErr))
			return
		}
		if finishErr := db.FinishAction(context.WithoutCancel(ctx), intent.ID, intent.ProcessID); finishErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("finish Teardown intent: %w", finishErr))
		}
	}()
	current, err := db.TaskByID(ctx, project.ID, task.ID)
	if err != nil {
		return result, err
	}
	if current.State == store.StateClosed {
		result.AlreadyTornDown = true
		return result, nil
	}
	if current.State != task.State {
		return result, fmt.Errorf("%w: Task %d is not in %q", store.ErrStateRace, task.ID, task.State)
	}
	if discardable && (current.Launches != task.Launches || current.AgentName != task.AgentName || current.PaneID != task.PaneID || current.WorktreePath != task.WorktreePath) {
		return result, discardIdentityRefused("Task Worker changed before approved discard acquired its intent")
	}
	task = current
	plan, planErr := task.AdmittedPlan()
	if planErr != nil {
		return result, admittedPlanFailure(planErr)
	}
	inPlace := plan != nil && plan.Execution.Mode == "in-place"
	if discardable && inPlace {
		return result, axi.Failure("teardown_refused", "in-place source changes cannot be discarded or rolled back", false)
	}
	if discardable && task.Merged() {
		return result, axi.Failure("teardown_refused", "a merged Task cannot be discarded", false)
	}
	var sandboxHeld bool
	if !discardable && !inPlace && task.Type == "change" && task.Done() && !task.Merged() {
		err = withSandboxStateLock(ctx, db, func() error {
			var err error
			sandboxHeld, err = taskSandboxHeldBy(ctx, db, task)
			if err != nil {
				return err
			}
			work := ""
			if sandboxHeld {
				work, err = s.unmergedWork(ctx, project, task)
			} else {
				var released bool
				released, err = taskSandboxReleaseComplete(ctx, db, project.ID, task)
				if err == nil && released {
					work, err = releasedTaskWork(ctx, db, project, task)
				} else if err == nil {
					var pending bool
					pending, err = taskSandboxReleasePending(ctx, db, project.ID, task)
					if err == nil && pending {
						work, err = releasedTaskWork(ctx, db, project, task)
					} else if err == nil {
						work = "Task Sandbox ownership is ambiguous"
					}
				}
			}
			if err != nil {
				return err
			}
			if work != "" {
				return axi.Failure("teardown_refused", "unmerged work requires --discard and User approval", false, work)
			}
			return nil
		})
	} else {
		sandboxHeld, err = taskSandboxHeldBy(ctx, db, task)
	}
	if err != nil {
		return result, err
	}
	var discardPRs []discardPullRequest
	if discardable {
		discardPRs, err = s.discardPullRequests(ctx, db, project, task)
		if err != nil {
			return result, err
		}
		if err := s.requireDiscardPullRequestsUnmerged(ctx, db, discardPRs, cfg); err != nil {
			return result, err
		}
	}
	home, err := s.homePath()
	if err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Task artifact access", err)
	}
	panePlan, err := s.planTaskPaneTeardown(ctx, project, task)
	if err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "pane inspection", err)
	}
	stopTask := func() error {
		return s.stopTaskProcesses(ctx, home, project, task)
	}
	if discardable {
		if !option.keepPullRequests {
			if err := s.closeAndVerifyDiscardPullRequests(ctx, db, discardPRs, cfg); err != nil {
				return result, s.teardownDiscardIncomplete(ctx, db, project, task, "recorded pull request closure", err)
			}
		}
		// The User quote is already durable in the intent. Stop before recording
		// the branch tip: interruption can finish a commit, which must be
		// captured and discarded at its final SHA.
		if err := s.runActionStep(ctx, db, intent, "worker.stop", stopTask); err != nil {
			return result, s.teardownDiscardIncomplete(ctx, db, project, task, "Worker stop", err)
		}
		// A shutdown handler can emit a final Signal. Accept its new unmerged
		// state, but never reinterpret approval as permission to discard a
		// relaunched Worker or work that has Merged.
		stoppedTask, err := db.TaskByID(ctx, project.ID, task.ID)
		if err != nil {
			return result, err
		}
		if stoppedTask.Merged() || stoppedTask.State != store.StateActive || stoppedTask.Launches != task.Launches || stoppedTask.AgentName != task.AgentName || stoppedTask.WorktreePath != task.WorktreePath || stoppedTask.PaneID != task.PaneID || stoppedTask.PRURL != task.PRURL {
			return result, discardIdentityRefused("Task changed launch, PR identity or custody during Worker shutdown")
		}
		task = stoppedTask
		branchSHA := ""
		if project.IsWorkspace() {
			var tipsErr error
			if branchSHA, tipsErr = s.workspaceBranchTips(ctx, db, project, task); tipsErr != nil {
				return result, tipsErr
			}
		} else if task.Branch != "" {
			var shaErr error
			branchSHA, shaErr = gitOutput(ctx, taskRepositoryRoot(project, task), "rev-parse", "refs/heads/"+task.Branch)
			if shaErr != nil && !isMissingGitRef(shaErr) {
				return result, shaErr
			}
		}
		if err := s.runActionStep(ctx, db, intent, "approval.record", func() error {
			_, err := db.RecordDiscardApprovalForAction(ctx, intent.ID, intent.ProcessID, task.ID, quote, branchSHA)
			return err
		}); err != nil {
			return result, err
		}
	}
	if discardable {
		if err := s.runActionStep(ctx, db, intent, "discard.capture", func() error {
			return s.captureDiscardTips(ctx, db, home, project, task)
		}); err != nil {
			return result, s.teardownIncomplete(ctx, db, project, task, "discard tip capture", err)
		}
	}
	if !discardable {
		if err := s.runActionStep(ctx, db, intent, "process.stop", stopTask); err != nil {
			return result, s.teardownIncomplete(ctx, db, project, task, "Task process shutdown", err)
		}
	}
	var paneResult teardownPanes
	err = s.runActionStep(ctx, db, intent, "panes.close", func() error {
		if err := s.closeTaskWorkspaces(ctx, task, panePlan); err != nil {
			return err
		}
		var closeErr error
		// Herdr removes a pane soon after the stopped scope took its shell.
		for deadline := time.Now().Add(paneRemovalWait); ; time.Sleep(100 * time.Millisecond) {
			paneResult, closeErr = s.verifyTaskPanesClosed(ctx, project, task, panePlan)
			if closeErr == nil || time.Now().After(deadline) || ctx.Err() != nil {
				break
			}
		}
		if closeErr == nil {
			s.relabelProjectTabs(ctx, db, project)
		}
		return closeErr
	})
	if err != nil {
		if discardable {
			return result, s.teardownDiscardIncomplete(ctx, db, project, task, "pane closure", err)
		}
		return result, s.teardownIncomplete(ctx, db, project, task, "pane closure", err)
	}
	if sandboxHeld && task.Merged() && !discardable {
		if err := s.checkClosedWork(ctx, db, project, task); err != nil {
			return result, err
		}
	}
	if reportedTask(task) && !discardable && (sandboxHeld || task.Type == "research") {
		if err := s.runActionStep(ctx, db, intent, "report.attachments", func() error {
			home, err := s.homePath()
			if err != nil {
				return err
			}
			if sandboxHeld {
				if err := preserveReportAttachments(ctx, db, home, project, task); err != nil {
					return err
				}
			}
			if task.Type == "research" {
				if !sandboxHeld && task.ReportDigest == "" {
					if task.WorktreePath != "" {
						return fmt.Errorf("research Sandbox is not held and no Report bundle has been finalized")
					}
					return nil // Legacy Tasks without a recorded Sandbox cannot be resealed safely.
				}
				return finalizeReportBundle(ctx, db, home, project, task)
			}
			return nil
		}); err != nil {
			_, decisionErr := db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: project.ID, TaskID: task.ID, Kind: "orphan", Origin: "orphan:unrecoverable:" + strconv.FormatInt(task.ID, 10), Question: "Report attachments could not be preserved. Repair the Sandbox and retry Teardown, or approve discarding the unsaved attachments?", Options: []string{"repair", "discard"}})
			if decisionErr != nil {
				return result, errors.Join(err, decisionErr)
			}
			return result, s.teardownIncomplete(ctx, db, project, task, "Report attachment preservation", err)
		}
	}
	if err := s.runActionStep(ctx, db, intent, "scratch.remove", func() error {
		return withSandboxStateLock(ctx, db, func() error {
			if err := removeTaskScratch(home, project, task); err != nil {
				return err
			}
			return removeTaskHarnessState(home, project, task)
		})
	}); err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Task scratch removal", err)
	}
	err = s.runActionStep(ctx, db, intent, "sandbox.release", func() error {
		latestPanes, paneErr := s.verifyTaskPanesClosed(ctx, project, task, panePlan)
		if paneErr != nil {
			return paneErr
		}
		paneResult = latestPanes
		if inPlace {
			leases, err := db.ResourceLeases(ctx, project.ID)
			if err != nil {
				return err
			}
			manager := execution.NewManager(db)
			prefix := fmt.Sprintf("in-place:%d:", task.ID)
			for _, lease := range leases {
				if lease.OwnerTaskID == task.ID && strings.HasPrefix(lease.SourceKey, prefix) {
					if err := manager.Reconcile(ctx, lease, "Legacy Directory Task was stopped and its source was preserved"); err != nil {
						return err
					}
				}
			}
		}
		return s.releaseTaskSandbox(ctx, db, project, task, cfg.Pool.Clean, discardable)
	})
	if err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Sandbox release", err)
	}
	result.Panes = paneResult
	if project.IsWorkspace() {
		err = s.runActionStep(ctx, db, intent, "branch.remove", func() error {
			if keepBranch {
				return nil
			}
			tips := ""
			if discardable {
				var tipsErr error
				if tips, tipsErr = db.LatestApprovalBranchSHA(ctx, task.ID, "discard"); tipsErr != nil {
					return tipsErr
				}
				if tips == "" {
					return nil
				}
			}
			var removeErr error
			result.BranchRemoved, removeErr = s.removeWorkspaceBranches(ctx, db, project, task, tips)
			return removeErr
		})
		if err != nil {
			return result, s.teardownIncomplete(ctx, db, project, task, "Task branch removal", err)
		}
	} else if discardable {
		if task.Branch != "" {
			err = s.runActionStep(ctx, db, intent, "branch.remove", func() error {
				if keepBranch {
					return nil
				}
				ref := "refs/heads/" + task.Branch
				sha, err := db.LatestApprovalBranchSHA(ctx, task.ID, "discard")
				if err != nil {
					return err
				}
				if sha != "" {
					removed, err := removeTaskBranch(ctx, db, project, task, intent.ID, ref, sha)
					if err != nil {
						return err
					}
					result.BranchRemoved = removed
				}
				return nil
			})
			if err != nil {
				return result, s.teardownIncomplete(ctx, db, project, task, "Task branch removal", err)
			}
		}
	} else {
		if task.Branch != "" {
			err = s.runActionStep(ctx, db, intent, "branch.remove", func() error {
				if keepBranch {
					return nil
				}
				if task.Type == "review" || task.Type == "research" {
					return withSandboxStateLock(ctx, db, func() error {
						return s.removeResearchReviewBranch(ctx, db, home, project, task)
					})
				}
				if !plan.DeletesBranchOnMerge("") {
					return nil
				}
				// A PR branch advanced after its external merge stays at its
				// existing tip even when the Sandbox can be safely released.
				if deliveredByPullRequest(task.MergeMode) {
					observation, observationErr := db.LatestPRObservation(ctx, task.ID)
					if observationErr != nil && !store.IsNotFound(observationErr) {
						return observationErr
					}
					if observationErr == nil && observation.State == "MERGED" {
						branchSHA, revErr := gitOutput(ctx, taskRepositoryRoot(project, task), "rev-parse", "refs/heads/"+task.Branch)
						if revErr == nil && branchSHA != observation.HeadSHA {
							return nil
						}
					}
				}
				ref := "refs/heads/" + task.Branch
				if sha, revErr := gitOutput(ctx, taskRepositoryRoot(project, task), "rev-parse", ref); revErr == nil {
					merged := false
					if task.Merged() && deliveredByPullRequest(task.MergeMode) {
						observation, observationErr := db.LatestPRObservation(ctx, task.ID)
						if observationErr != nil && !store.IsNotFound(observationErr) {
							return observationErr
						}
						if observationErr == nil && observation.State == "MERGED" {
							if sha != observation.HeadSHA {
								return nil // Preserve work added after the merged PR head.
							}
							merged = true // The recorded merge is enough even if its target ref disappeared.
						}
					}
					if !merged {
						targetRef, targetErr := mergedTaskTargetRef(ctx, project, task)
						if targetErr != nil {
							return targetErr
						}
						if _, mergeErr := gitOutput(ctx, taskRepositoryRoot(project, task), "merge-base", "--is-ancestor", ref, targetRef); mergeErr == nil {
							merged = true
						}
					}
					if merged {
						removed, err := removeTaskBranch(ctx, db, project, task, intent.ID, ref, sha)
						if err != nil {
							return err
						}
						result.BranchRemoved = removed
					}
				}
				return nil
			})
			if err != nil {
				return result, s.teardownIncomplete(ctx, db, project, task, "Task branch removal", err)
			}
		}
	}
	if !discardable && !keepBranch && task.Merged() {
		if project.IsWorkspace() {
			members, memberErr := workspaceMembers(ctx, db, project, task)
			if memberErr != nil {
				return result, memberErr
			}
			for _, member := range members {
				if member.repo.State != store.TaskRepoMerged || member.repo.MergeMode != "pr" || member.repo.PRURL == "" {
					continue
				}
				observation, observationErr := db.LatestMemberPRObservation(ctx, task.ID, member.repo.Repo)
				if observationErr != nil {
					return result, observationErr
				}
				removed, cause, removeErr := cleanUpMergedRemoteBranch(ctx, member.project, member.task, member.repo.Repo, cfg, observation.HeadSHA)
				if removeErr != nil {
					return result, removeErr
				}
				result.RemoteBranchRemoved = result.RemoteBranchRemoved || removed
				if cause != "" {
					result.RemoteBranchErrors = append(result.RemoteBranchErrors, member.repo.Repo+": "+cause)
				}
			}
		} else if deliveredByPullRequest(task.MergeMode) {
			observation, observationErr := db.LatestPRObservation(ctx, task.ID)
			if observationErr != nil && !store.IsNotFound(observationErr) {
				return result, observationErr
			}
			if observationErr == nil && observation.State == "MERGED" {
				removed, cause, removeErr := cleanUpMergedRemoteBranch(ctx, project, task, "", cfg, observation.HeadSHA)
				if removeErr != nil {
					return result, removeErr
				}
				result.RemoteBranchRemoved = removed
				if cause != "" {
					result.RemoteBranchErrors = append(result.RemoteBranchErrors, cause)
				}
			}
		}
	}
	if err := db.AbandonSubmittingMessagesForTeardown(ctx, task.ID); err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "message terminalization", err)
	}
	err = s.runActionStep(ctx, db, intent, "task.torn_down", func() error {
		switch {
		case discardable:
			return db.CloseTask(ctx, task.ID, store.ClosedDiscarded)
		case inPlace && strings.TrimSpace(quote) != "":
			return db.CloseTaskDiscarded(ctx, task.ID, quote)
		case task.Merged():
			return db.CloseTask(ctx, task.ID, store.ClosedMerged)
		case reportedTask(task) || inPlace && task.Done():
			return db.CloseTask(ctx, task.ID, store.ClosedReported)
		}
		return db.CloseTask(ctx, task.ID, store.ClosedDiscarded)
	})
	if err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Task state update", err)
	}
	if err := db.ObsoleteTaskDecisions(ctx, task.ID); err != nil {
		return result, err
	}
	result.Dependants, err = s.holdQueuedDependants(ctx, db, project, task)
	if err != nil {
		return result, err
	}
	if err := s.regenerateProjects(ctx, db); err != nil {
		return result, err
	}
	// Another Teardown may already have completed this settled intent.
	if err := db.FinishAction(ctx, intent.ID, intent.ProcessID); err != nil && !errors.Is(err, store.ErrActionOwned) {
		return result, err
	}
	intentFinished = true
	return result, nil
}

func withTeardownDetails(fields axi.Object, result teardownResult) axi.Object {
	if len(result.Dependants) > 0 {
		fields = append(fields, axi.Field{Key: "dependants", Value: result.Dependants})
	}
	if len(result.RemoteBranchErrors) > 0 {
		fields = append(fields, axi.Field{Key: "remote_branch_errors", Value: result.RemoteBranchErrors})
	}
	return fields
}

func taskSandboxReleaseComplete(ctx context.Context, db *store.DB, projectID int64, task store.Task) (bool, error) {
	if task.SandboxID == 0 && task.WorktreePath == "" {
		return false, nil
	}
	sandboxes, err := db.Sandboxes(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, sandbox := range sandboxes {
		if task.SandboxID != 0 && sandbox.ID != task.SandboxID || task.SandboxID == 0 && sandbox.Path != task.WorktreePath {
			continue
		}
		if sandbox.ProjectID != projectID {
			return false, nil
		}
		if sandbox.State == "held" && sandbox.TaskID != task.ID {
			return task.SandboxID == 0, nil
		}
		if sandbox.ReleasedAt == 0 {
			return false, nil
		}
		return sandbox.State == "idle" && sandbox.TaskID == 0, nil
	}
	return false, nil
}

func taskSandboxReleasePending(ctx context.Context, db *store.DB, projectID int64, task store.Task) (bool, error) {
	if task.SandboxID == 0 {
		return false, nil
	}
	sandboxes, err := db.Sandboxes(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, sandbox := range sandboxes {
		if sandbox.ID == task.SandboxID {
			return sandbox.ProjectID == projectID && sandbox.State == "releasing" && sandbox.TaskID == task.ID, nil
		}
	}
	return false, nil
}

func releasedTaskWork(ctx context.Context, db *store.DB, project store.Project, task store.Task) (string, error) {
	project.Root = taskRepositoryRoot(project, task)
	if project.IsWorkspace() || task.Type != "change" || task.PRURL != "" {
		return "Task may hold work beyond its base", nil
	}
	if task.Branch == "" {
		return "Task has no recorded branch", nil
	}
	branchRef := "refs/heads/" + task.Branch
	branchTip, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", branchRef+"^{commit}")
	if err != nil {
		if gitRefMissing(err) {
			_, authorized, err := db.TaskBranchRemovalAuthorization(ctx, task.ProjectID, task.ID, branchRef)
			if err != nil {
				return "", err
			}
			if authorized {
				return "", nil
			}
			return "Task branch is missing", nil
		}
		return "", err
	}
	authorizedTip, authorized, err := db.TaskBranchRemovalAuthorization(ctx, task.ProjectID, task.ID, branchRef)
	if err != nil {
		return "", err
	}
	if authorized && authorizedTip != branchTip {
		return "Task branch changed since safe removal was authorized", nil
	}
	for _, target := range []string{taskTargetBranch(project, task), "refs/remotes/origin/" + taskTargetBranch(project, task)} {
		if !strings.HasPrefix(target, "refs/") {
			target = "refs/heads/" + target
		}
		if _, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", target+"^{commit}"); err != nil {
			if gitRefMissing(err) {
				continue
			}
			return "", err
		}
		if _, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", branchTip, target); err == nil {
			return "", nil
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return "", err
			}
		}
	}
	if task.BaseRef == "" {
		return "Task has no recorded base ref", nil
	}
	count, err := gitOutput(ctx, project.Root, "rev-list", "--count", task.BaseRef+".."+branchRef)
	if err != nil {
		return "Task base ref cannot be verified", nil
	}
	ahead, err := strconv.Atoi(count)
	if err != nil || ahead != 0 {
		return fmt.Sprintf("branch has %s commits ahead of %s", count, task.BaseRef), nil
	}
	return "", nil
}

func removeTaskBranch(ctx context.Context, db *store.DB, project store.Project, task store.Task, intentID int64, ref, tip string) (bool, error) {
	project.Root = taskRepositoryRoot(project, task)
	currentTip, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		if !gitRefMissing(err) {
			return false, err
		}
		authorizedTip, authorized, authErr := db.TaskBranchRemovalAuthorization(ctx, project.ID, task.ID, ref)
		if authErr != nil {
			return false, authErr
		}
		if authorized && authorizedTip == tip {
			return false, nil
		}
		return false, fmt.Errorf("task branch disappeared without matching removal authorization: %s", ref)
	}
	if currentTip != tip {
		return false, store.ErrTaskBranchRemovalTipChanged
	}
	if err := db.AuthorizeTaskBranchRemoval(ctx, project.ID, task.ID, intentID, ref, tip); err != nil {
		return false, err
	}
	_, err = gitOutput(ctx, project.Root, "update-ref", "-d", ref, tip)
	return err == nil, err
}

func taskSandboxHeldBy(ctx context.Context, db *store.DB, task store.Task) (bool, error) {
	sandbox, err := db.SandboxByTask(ctx, task.ID)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return sandbox.ID == task.SandboxID && sandbox.TaskID == task.ID && sandbox.State == "held", nil
}

func taskSandboxAvailable(ctx context.Context, db *store.DB, task store.Task) (bool, error) {
	held, err := taskSandboxHeldBy(ctx, db, task)
	if err != nil || held {
		return held, err
	}
	return task.SandboxID == 0, nil
}

func isMissingGitRef(err error) bool {
	return strings.Contains(err.Error(), "unknown revision") || strings.Contains(err.Error(), "Needed a single revision") || strings.Contains(err.Error(), "not a valid object name")
}
