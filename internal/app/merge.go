package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

const mergeAction = "merge"

var errMergeDeferred = errors.New("branch is behind its target or conflicts")

func (s *Service) recordMergeAuthority(ctx context.Context, db *store.DB, project store.Project, task store.Task, cfg config.Config, quote string) error {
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
	return db.RecordMergeAuthority(ctx, task.ID, quote, actor, currentConfigSource, observed)
}

const currentConfigSource = "current Project config"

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
	scope   string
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
	if project.Kind == store.ProjectKindWorkspace {
		views, err := workspaceMembers(ctx, db, project, task)
		if err != nil {
			return nil, err
		}
		if plan, err := task.AdmittedBrief(); err == nil && plan != nil {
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
		} else if m.head == "" && project.Kind == store.ProjectKindRepo {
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
	var scope []string
	for _, m := range members {
		if m.changed {
			scope = append(scope, defaultValue(m.name, "head")+" "+m.head+" into "+taskTargetBranch(m.project, m.task))
		}
	}
	for index := range members {
		members[index].scope = strings.Join(scope, ", ")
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
	plan, err := task.AdmittedBrief()
	if err != nil {
		return admittedPlanFailure(err)
	}
	if plan != nil && plan.Execution.Mode == "in-place" {
		return cli.Fail("usage", "in-place Tasks never use Merge", "Inspect the recorded source changes with `posse status "+id+"`")
	}
	if task.Type != "change" {
		return cli.Fail("usage", "only Change Tasks can be Merged")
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
		return cli.Fail("merge_not_current", "", "Run `posse status "+id+"` to inspect its state")
	}
	cfg, err := config.LoadReadOnly(s.Home, project.Name)
	if err != nil {
		return configError(err)
	}
	members, err := s.mergeMembers(ctx.Context, db, project, task)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(members, func(m mergeMember) bool { return m.changed }) {
		return cli.Fail("usage", "Task has no change to deliver", "Run `posse close "+id+"` to finish it")
	}
	scope := members[0].scope
	answered, err := db.LatestMergeDecision(ctx.Context, task.ID, scope, false)
	if err != nil {
		return err
	}
	if answered.Scope == scope && answered.Answer == "approve" {
		quote = defaultValue(quote, answered.UserQuote)
	} else if execute {
		if err := requireNoCIApproval(ctx.Context, db, task, members); err != nil {
			return explainUncountedApproval(err, answered, scope)
		}
	}
	if execute && cfg.Autonomy.Merge != "auto" && quote == "" {
		if err := s.requireGreenhouse(ctx.Context, db, task, members); err != nil {
			return explainUncountedApproval(err, answered, scope)
		}
		return explainUncountedApproval(s.refuseUnapprovedMerge(ctx.Context, db, project, task, scope, answered), answered, scope)
	}
	if !execute {
		if err := s.recordGatedHeads(ctx.Context, db, task, members); err != nil {
			return err
		}
		return ctx.Print(s.mergeResult(task, members, "merging", "", nil, "Run `posse merge "+id+" --execute` after `merge_ready`"))
	}
	action, err := s.startTaskActionWithPayload(ctx.Context, db, project.ID, task.ID, mergeAction, marshalJSON(map[string]any{"user_quote": quote}))
	if err != nil {
		return actionStartFailure(err)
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
		return s.recordMergeAuthority(ctx.Context, db, project, task, cfg, quote)
	}
	if err := requireNoChangesRequested(ctx.Context, db, task); err != nil {
		return err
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
			if cli.Is(mergeErr, "merge_head_mismatch") {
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

func explainUncountedApproval(err error, answered store.Decision, scope string) error {
	var refusal *cli.Error
	if errors.As(err, &refusal) && refusal.Code == "merge_needs_approval" && answered.Answer == "approve" {
		refusal.Message = fmt.Sprintf("the approval in Decision %d covers `%s`, not the current `%s`; %s", answered.ID, answered.Scope, scope, refusal.Message)
	}
	return err
}

func (s *Service) refuseUnapprovedMerge(ctx context.Context, db *store.DB, project store.Project, task store.Task, scope string, answered store.Decision) error {
	if err := s.raiseNoticeDecisions(ctx, db, project); err != nil {
		return err
	}
	pending, err := db.LatestMergeDecision(ctx, task.ID, scope, true)
	if err != nil {
		return err
	}
	id, reason := taskIDString(task.Seq), "Merge needs User approval"
	help := "Run `posse status " + id + "` to see what blocks the merge; Posse asks the User once it is ready"
	if answered.Scope == scope {
		reason = fmt.Sprintf("the User declined this merge in Decision %d", answered.ID)
		help = "If the User changes their mind, run `posse merge " + id + " --execute --user-approved \"<User's words>\"`"
	}
	if pending.Scope == scope {
		reason += fmt.Sprintf("; Decision %d asks the User", pending.ID)
		help = fmt.Sprintf("Run `posse decide %d approve --user-approved \"<User's words>\"`, then `posse merge %s --execute`", pending.ID, id)
	}
	return cli.Fail("merge_needs_approval", reason, help)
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
	if project.Kind == store.ProjectKindWorkspace {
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
	crashActionAt("merge", "after", "teardown.ready")
	teardown, completedElsewhere, err := s.teardownTaskAndWait(ctx, db, project, cfg, current, "", teardownOptions{})
	if cli.Is(err, "teardown_in_progress") {
		return out.Print(append(result, axi.Field{Key: "teardown", Value: "in_progress"}, axi.Field{Key: "help", Value: []any{"The daemon will finish Task Teardown"}}))
	}
	if err != nil {
		return err
	}
	result = append(result, axi.Field{Key: "teardown", Value: "torn-down"})
	if !completedElsewhere {
		result = withTeardownDetails(append(result, axi.Field{Key: "closed_panes", Value: teardown.Panes.Closed}, axi.Field{Key: "remote_branch_removed", Value: teardown.RemoteBranchRemoved}), teardown)
	}
	return out.Print(append(appendBranchState(ctx, db, project, current, result), axi.Field{Key: "help", Value: []any{"The Task Report remains in its Project record"}}))
}

func (s *Service) teardownTaskAndWait(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, quote string, option teardownOptions) (teardownResult, bool, error) {
	waitCtx, cancel := context.WithTimeout(ctx, teardownWaitTimeout)
	defer cancel()
	for {
		if action, err := db.ActionByTask(ctx, task.ID); err == nil && action.Command != "teardown" {
			return teardownResult{}, false, actionStartFailure(store.ErrActionOwned)
		} else if err != nil && !store.IsNotFound(err) {
			return teardownResult{}, false, err
		}
		result, err := s.teardownTask(ctx, db, project, cfg, task, false, quote, option)
		if err == nil {
			return result, result.AlreadyTornDown, nil
		}
		if !cli.Is(err, "intent_active", "store_busy") {
			return result, false, err
		}
		if waitCtx.Err() != nil {
			return result, false, cli.Fail("teardown_in_progress", "Task Teardown is in progress", "Retry after the active Teardown completes").WithRetry(true)
		}
		if action, actionErr := db.ActionByTask(ctx, task.ID); actionErr == nil && action.Command != "teardown" {
			return result, false, err
		} else if actionErr != nil && !store.IsNotFound(actionErr) {
			return result, false, actionErr
		}
		select {
		case <-waitCtx.Done():
			return result, false, cli.Fail("teardown_in_progress", "Task Teardown is in progress", "Retry after the active Teardown completes").WithRetry(true)
		case <-time.After(teardownPollInterval):
		}
	}
}

func (s *Service) closeTask(ctx *axi.Context, args []string) (returnErr error) {
	parsed, err := parseArgs("close", args, map[string]flagSpec{"discard": {boolean: true}, "keep-branch": {boolean: true}, "quote": {}, "user-approved": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 1 {
		return axi.Usage("close requires one Task id")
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
	defer func() { _ = nameTask(returnErr, task.Seq) }()
	if task.Done() && !task.Merging {
		needsPRPoll := task.PRURL != ""
		if project.HasMembers() {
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
		fields := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}, {Key: "already_torn_down", Value: true}}
		return ctx.Print(appendBranchState(ctx.Context, db, project, task, fields))
	}
	if task.State == store.StateQueued {
		if err := db.CloseTask(ctx.Context, task.ID, store.ClosedDiscarded); err != nil {
			return err
		}
		fields := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}}
		fields = append(fields, axi.Field{Key: "help", Value: []any{"Queued Task canceled without allocating a Sandbox, pane or branch"}})
		return ctx.Print(fields)
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	plan, planErr := task.AdmittedBrief()
	if planErr != nil {
		return admittedPlanFailure(planErr)
	}
	inPlace := plan != nil && plan.Execution.Mode == "in-place"
	quote := parsed.Flags["quote"]
	if quote == "" {
		quote = parsed.Flags["user-approved"]
	}
	if inPlace && !parsed.Bool("discard") && !task.Done() && strings.TrimSpace(quote) == "" {
		return cli.Fail("user_only", "in-place work without a current done requires a User choice to relaunch or preserve", "Run `posse relaunch "+taskIDString(task.Seq)+"`, or pass `--quote \"<User's words>\"` to preserve and stop it")
	}
	if parsed.Bool("discard") {
		if inPlace {
			return cli.Fail("work_unmerged", "in-place source changes cannot be discarded or rolled back", "Run `posse close <task>` to stop the Worker and preserve its output")
		}
		if strings.TrimSpace(quote) == "" {
			work, err := s.unmergedWork(ctx.Context, db, project, task)
			if err != nil {
				return err
			}
			return raiseDiscardDecision(ctx.Context, db, project, task, work, parsed.Bool("keep-branch"))
		}
		result, err := s.teardownTask(ctx.Context, db, project, cfg, task, true, quote, teardownOptions{keepBranch: keepBranchOption(parsed.Bool("keep-branch"))})
		if err != nil {
			return err
		}
		output := withTeardownDetails(append(appendBranchState(ctx.Context, db, project, task, axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}, {Key: "closed_panes", Value: result.Panes.Closed}, {Key: "foreign_panes", Value: result.Panes.Foreign}}), axi.Field{Key: "remote_branch_removed", Value: result.RemoteBranchRemoved}), result)
		help, err := discardRecoveryHelp(ctx.Context, db, project, task)
		if err != nil {
			return err
		}
		return ctx.Print(append(output, axi.Field{Key: "help", Value: append([]any{taskIDString(task.Seq) + " is closed"}, help...)}))
	}
	if !inPlace && !task.Merged() && !task.Done() && !(task.Type == "review" && (task.Declared == "fail" || task.AgentStatus == store.AgentStatusNoPane || task.AgentStatus == store.AgentStatusNoAgent)) {
		empty, work, err := s.failedTaskEmpty(ctx.Context, db, project, task)
		if err != nil {
			return err
		}
		if !empty {
			reason := "a live Worker needs a User-approved cancellation"
			if work != "" {
				reason = work
			}
			return cli.Fail("work_unmerged", "unmerged work requires --discard and User approval", reason, "Pass `--discard --quote \"<User's words>\"`")
		}
	}
	if task.Merged() {
		cfg, err = s.prepareProjectForTask(ctx.Context, db, project)
	} else {
		cfg, err = s.prepareProjectWithOptions(ctx.Context, db, project, projectPreparationOptions{allowRecovery: true, pollRepositories: true, allowRunningLeadNetworkRecovery: true, deliverMessages: true, teardownTask: &task.ID, closesTeardownTask: true})
	}
	if err != nil {
		return err
	}
	preserveQuote := ""
	if inPlace && !task.Done() {
		preserveQuote = quote
	}
	result, _, err := s.teardownTaskAndWait(ctx.Context, db, project, cfg, task, preserveQuote, teardownOptions{keepBranch: keepBranchOption(parsed.Bool("keep-branch"))})
	if cli.Is(err, "teardown_in_progress") {
		return ctx.Print(axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "teardown_in_progress"}})
	}
	if err != nil {
		return err
	}
	return ctx.Print(withTeardownDetails(append(appendBranchState(ctx.Context, db, project, task, axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "torn-down"}, {Key: "closed_panes", Value: result.Panes.Closed}, {Key: "foreign_panes", Value: result.Panes.Foreign}}), axi.Field{Key: "remote_branch_removed", Value: result.RemoteBranchRemoved}), result))
}

func appendBranchState(ctx context.Context, db *store.DB, project store.Project, task store.Task, fields axi.Object) axi.Object {
	if task.Branch == "" {
		return fields
	}
	members := []memberMerge{{target: repoTarget{Root: taskRepositoryRoot(project, task)}}}
	if project.Kind == store.ProjectKindWorkspace {
		var err error
		if members, err = workspaceMembers(ctx, db, project, task); err != nil {
			return fields
		}
	}
	removed, rows := false, []any(nil)
	for _, member := range members {
		_, err := gitOutput(ctx, member.target.Root, "rev-parse", "--verify", "--quiet", "refs/heads/"+task.Branch+"^{commit}")
		if err != nil && !gitRefMissing(err) {
			continue
		}
		removed = removed || err != nil
		rows = append(rows, axi.Object{{Key: "repo", Value: member.repo.Repo}, {Key: "removed", Value: err != nil}})
	}
	if len(rows) == len(members) {
		fields = append(fields, axi.Field{Key: "branch_removed", Value: removed})
		if project.Kind == store.ProjectKindWorkspace {
			fields = append(fields, axi.Field{Key: "member_branches", Value: rows})
		}
	}
	return fields
}

func reportedTask(task store.Task) bool {
	return task.Type != "change" && task.Done()
}

type teardownOptions struct {
	keepBranch       *bool
	keepPullRequests bool
}

func keepBranchOption(keepBranch bool) *bool {
	if !keepBranch {
		return nil
	}
	return &keepBranch
}

func (s *Service) teardownTask(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, discardable bool, quote string, options ...teardownOptions) (result teardownResult, returnErr error) {
	var option teardownOptions
	if len(options) > 0 {
		option = options[0]
	}
	var keepBranch bool
	if option.keepBranch == nil {
		if returnErr = db.QueryRowContext(ctx, `SELECT COALESCE((SELECT json_extract(payload_json,'$.keep_branch') FROM actions WHERE task_id=? AND command='teardown' ORDER BY id DESC LIMIT 1),0)`, task.ID).Scan(&keepBranch); returnErr != nil {
			return result, returnErr
		}
	} else {
		keepBranch = *option.keepBranch
	}
	if discardable {
		if strings.TrimSpace(quote) == "" {
			return result, cli.Fail("discard_needs_quote", "discard requires a recorded User approval quote", "Pass `--discard --quote \"<User's words>\"`")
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
	if errors.Is(err, store.ErrTeardownBackoff) {
		return result, cli.Fail("teardown_incomplete", err.Error(), "Posse retries the teardown after the backoff; read the earlier failure in `posse inbox`").WithRetry(true)
	}
	if err != nil {
		settled, settleErr := s.finishSettledTeardownAction(ctx, db, project.ID, task.ID)
		if settleErr != nil {
			return result, settleErr
		}
		if settled {
			result.AlreadyTornDown = true
			return result, nil
		}
		return result, actionStartFailure(err)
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
	plan, planErr := task.AdmittedBrief()
	if planErr != nil {
		return result, admittedPlanFailure(planErr)
	}
	inPlace := plan != nil && plan.Execution.Mode == "in-place"
	if discardable && inPlace {
		return result, cli.Fail("work_unmerged", "in-place source changes cannot be discarded or rolled back")
	}
	sandboxHeld := task.WorktreePath != ""
	if sandboxHeld {
		if _, statErr := os.Lstat(task.WorktreePath); errors.Is(statErr, os.ErrNotExist) {
			sandboxHeld = false
		} else if statErr != nil {
			return result, statErr
		}
	}
	if !discardable && !inPlace && task.Type == "change" && task.Done() && !task.Merged() {
		err = withSandboxStateLock(ctx, db, func() error {
			var err error
			work := ""
			if sandboxHeld {
				work, err = s.unmergedWork(ctx, db, project, task)
			} else {
				work, err = releasedTaskWork(ctx, db, project, task)
			}
			if err != nil {
				return err
			}
			if work != "" {
				return cli.Fail("work_unmerged", "unmerged work requires --discard and User approval", work)
			}
			return nil
		})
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
		if stoppedTask.Merged() != task.Merged() || stoppedTask.State != store.StateActive || stoppedTask.Launches != task.Launches || stoppedTask.AgentName != task.AgentName || stoppedTask.WorktreePath != task.WorktreePath || stoppedTask.PaneID != task.PaneID || stoppedTask.PRURL != task.PRURL {
			return result, discardIdentityRefused("Task changed launch, PR identity or custody during Worker shutdown")
		}
		task = stoppedTask
		branchSHA := ""
		if project.Kind == store.ProjectKindWorkspace {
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
			var leftover leftoverWork
			if errors.As(err, &leftover) {
				return result, raiseDiscardDecision(ctx, db, project, task, "It merged, but "+string(leftover), keepBranch)
			}
			return result, err
		}
	}
	if reportedTask(task) && !discardable && (sandboxHeld || task.Type == "research") {
		if err := s.runActionStep(ctx, db, intent, "report.attachments", func() error {
			if task.Type == "research" {
				if !sandboxHeld && task.ReportDigest == "" {
					files, err := archivedTaskFiles(filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq)))
					if err != nil {
						return err
					}
					if len(files) == 0 {
						return nil
					}
				}
				return finalizeReportBundle(ctx, db, home, project, task)
			}
			return nil
		}); err != nil {
			return result, raiseDiscardDecision(ctx, db, project, task, "Its Report attachments could not be kept ("+err.Error()+"); repairing the Sandbox and retrying the close keeps them", keepBranch)
		}
	}
	if err := s.runActionStep(ctx, db, intent, "task.files.save", func() error {
		plan, err := task.AdmittedPlan()
		if err != nil {
			return err
		}
		if err := db.PersistTaskPlan(ctx, task.ID, plan); err != nil {
			return err
		}
		root := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
		files, err := archivedTaskFiles(root)
		if err != nil {
			return err
		}
		return db.SaveTaskFiles(ctx, task.ID, files)
	}); err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Task files archive", err)
	}
	if err := s.runActionStep(ctx, db, intent, "scratch.remove", func() error {
		if err := s.saveTaskUsage(ctx, db, home, project, task); err != nil {
			return err
		}
		if err := removeTaskHarnessState(home, project, task); err != nil {
			return err
		}
		// Delete before taking the machine-wide lock: a large tree takes minutes.
		scratch, err := validatedTaskScratchRoot(home, project, task)
		if err != nil {
			return err
		}
		retained, err := s.removeTaskPath(ctx, db, project, task, scratch, false)
		if err != nil || retained {
			return err
		}
		return withSandboxStateLock(ctx, db, func() error {
			return removeTaskScratch(home, project, task)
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
			return nil
		}
		return s.releaseTaskSandbox(ctx, db, project, task, cfg.Pool.Clean, discardable)
	})
	if err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Sandbox release", err)
	}
	result.Panes = paneResult
	retained, err := db.NoticeOnceExists(ctx, task.ID, "task_stuck", retainedCheckoutNotice)
	if err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Sandbox retention", err)
	}
	keepBranch = keepBranch || retained
	if project.Kind == store.ProjectKindWorkspace {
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
			_, removeErr := s.removeWorkspaceBranches(ctx, db, project, task, tips)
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
					_, err = removeTaskBranch(ctx, db, project, task, intent.ID, ref, sha)
					if err != nil {
						return err
					}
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
						return removeReportBranch(ctx, db, home, project, task)
					})
				}
				if !cfg.Defaults.DeleteBranchOnMerge {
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
						_, err := removeTaskBranch(ctx, db, project, task, intent.ID, ref, sha)
						if err != nil {
							return err
						}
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
		if project.Kind == store.ProjectKindWorkspace {
			members, memberErr := workspaceMembers(ctx, db, project, task)
			if memberErr != nil {
				return result, memberErr
			}
			for _, member := range members {
				if member.repo.State != store.TaskRepoMerged || !deliveredByPullRequest(member.repo.MergeMode) || member.repo.PRURL == "" {
					continue
				}
				observation, observationErr := db.LatestMemberPRObservation(ctx, task.ID, member.repo.Repo)
				if observationErr != nil {
					return result, observationErr
				}
				removed, kept := cleanUpMergedRemoteBranch(ctx, member.project, member.task, member.repo.Repo, cfg, observation.HeadSHA)
				result.RemoteBranchRemoved = result.RemoteBranchRemoved || removed
				for _, cause := range kept {
					result.RemoteBranchErrors = append(result.RemoteBranchErrors, member.repo.Repo+": "+cause)
				}
			}
		} else if deliveredByPullRequest(task.MergeMode) {
			observation, observationErr := db.LatestPRObservation(ctx, task.ID)
			if observationErr != nil && !store.IsNotFound(observationErr) {
				return result, observationErr
			}
			if observationErr == nil && observation.State == "MERGED" {
				result.RemoteBranchRemoved, result.RemoteBranchErrors = cleanUpMergedRemoteBranch(ctx, project, task, "", cfg, observation.HeadSHA)
			}
		}
	}
	if len(result.RemoteBranchErrors) > 0 {
		// Teardown by the daemon has no output, so the Lead reads the cause here.
		summary := taskIDString(task.Seq) + " merged, but branch cleanup on origin is incomplete. " + strings.Join(result.RemoteBranchErrors, "; ")
		if _, err := db.RaiseNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_stuck", Summary: summary, DataJSON: `{"posture":"remote_branch_kept"}`, CreatedAt: currentTime()}, "remote_branch_kept"); err != nil {
			return result, err
		}
	}
	if err := db.AbandonSubmittingMessagesForTeardown(ctx, task.ID); err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "message terminalization", err)
	}
	err = s.runActionStep(ctx, db, intent, "task.torn_down", func() error {
		switch {
		case discardable && !task.Merged():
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
	if err := s.runActionStep(ctx, db, intent, "task.files.remove", func() error {
		return removeTree(filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq)))
	}); err != nil {
		return result, s.teardownIncomplete(ctx, db, project, task, "Task files removal", err)
	}
	if err := db.ObsoleteTaskDecisions(ctx, task.ID); err != nil {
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
	if len(result.RemoteBranchErrors) > 0 {
		fields = append(fields, axi.Field{Key: "remote_branch_errors", Value: result.RemoteBranchErrors})
	}
	return fields
}

func releasedTaskWork(ctx context.Context, db *store.DB, project store.Project, task store.Task) (string, error) {
	project.Root = taskRepositoryRoot(project, task)
	if project.Kind == store.ProjectKindWorkspace || task.Type != "change" || task.PRURL != "" {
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

func isMissingGitRef(err error) bool {
	return strings.Contains(err.Error(), "unknown revision") || strings.Contains(err.Error(), "Needed a single revision") || strings.Contains(err.Error(), "not a valid object name")
}
