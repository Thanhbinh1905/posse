package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/sessionref"
	"github.com/thanhbinh1905/posse/internal/store"
)

type teardownPanes struct {
	Closed  []string
	Foreign []string
}

type taskPaneTeardownPlan struct {
	panes             teardownPanes
	completedProofs   map[string]string
	paneIDs           map[string]bool
	tabs              map[string]bool
	workspaces        map[string]bool
	workspaceLabels   map[string]string
	returnFocusToLead bool
}

type teardownResult struct {
	Panes               teardownPanes
	Dependants          []string
	BranchRemoved       bool
	RemoteBranchRemoved bool
	PaneCloseProofs     []string
	CacheMaintenance    string
	AlreadyTornDown     bool
	// RemoteBranchErrors name why a merged branch stayed on origin; a later
	// watch pass or `posse pool prune` retries it.
	RemoteBranchErrors []string
}

type paneForegroundProcess struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	CWD  string   `json:"cwd"`
	Argv []string `json:"argv"`
}

type paneProcessInfo struct {
	PaneID                 string                  `json:"pane_id"`
	ShellPID               int                     `json:"shell_pid"`
	ForegroundProcessGroup int                     `json:"foreground_process_group_id"`
	ForegroundProcesses    []paneForegroundProcess `json:"foreground_processes"`
}

func autoTeardownMode(cfg config.Config) string {
	if cfg.Defaults.AutoTeardown == "" {
		return "finished"
	}
	return cfg.Defaults.AutoTeardown
}

func shouldAutoTeardownMerged(cfg config.Config) bool {
	return autoTeardownMode(cfg) == "finished" || autoTeardownMode(cfg) == "merged"
}

func (s *Service) autoTeardownMergedTasks(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	if s.Herdr == nil {
		return nil
	}
	tasks, err := db.MergedTaskCandidates(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		mergedPR := deliveredByPullRequest(task.MergeMode)
		if project.IsWorkspace() {
			repos, err := db.TaskRepos(ctx, task.ID)
			if err != nil {
				return err
			}
			for _, repo := range repos {
				mergedPR = mergedPR || (repo.PRURL != "" && repo.State == store.TaskRepoMerged)
			}
		}
		if !shouldAutoTeardownMerged(cfg) && !mergedPR {
			continue
		}
		if _, err := s.teardownTask(ctx, db, project, cfg, task, false, ""); err != nil {
			var commandError *axi.Error
			if errors.As(err, &commandError) && (commandError.Code == "intent_active" || commandError.Code == "store_busy") {
				continue
			}
			if noticeErr := s.recordTeardownIncomplete(ctx, db, project, task, err); noticeErr != nil {
				return noticeErr
			}
		}
	}
	return nil
}

func safeMergedPRWorktree(ctx context.Context, db *store.DB, project store.Project, task store.Task, observation store.PRObservation) (bool, error) {
	sandboxAvailable, err := taskSandboxAvailable(ctx, db, task)
	if err != nil {
		return false, err
	}
	if !sandboxAvailable || observation.PRURL != task.PRURL || observation.HeadSHA == "" || observation.MergeCommit == "" || task.MergedRef != observation.MergeCommit || task.Branch == "" || task.WorktreePath == "" {
		return false, nil
	}
	branchSHA, err := gitOutput(ctx, project.Root, "rev-parse", "refs/heads/"+task.Branch)
	if err != nil {
		return false, nil
	}
	worktreeBranch, err := gitOutput(ctx, task.WorktreePath, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || worktreeBranch != task.Branch {
		return false, nil
	}
	worktreeSHA, err := gitOutput(ctx, task.WorktreePath, "rev-parse", "HEAD")
	if err != nil || worktreeSHA != branchSHA {
		return false, nil
	}
	if branchSHA != observation.HeadSHA {
		verified, err := db.WasVerifiedPRHead(ctx, task.ID, observation.PRURL, observation.HeadSHA)
		if err != nil || !verified {
			return false, err
		}
		if observation.MergeCommit == observation.HeadSHA {
			return false, nil // No distinct merged commit proves the moved tip is safe.
		}
		// A merge of the PR target after the PR was merged is safe only if
		// it contains both the PR head and the merge commit and carries no
		// additional tree changes. Never discard a subsequent follow-up.
		for _, ancestor := range []string{observation.HeadSHA, observation.MergeCommit} {
			if _, err := gitOutput(ctx, task.WorktreePath, "merge-base", "--is-ancestor", ancestor, branchSHA); err != nil {
				return false, nil
			}
		}
		// Compare against the newest target-branch ancestor of the Task
		// tip. Other changes that merged on the target after this PR are safe;
		// changes made only on the Task branch are not.
		targetRef, err := taskTargetRef(ctx, project, task)
		if err != nil {
			return false, nil
		}
		base, err := gitOutput(ctx, task.WorktreePath, "merge-base", branchSHA, targetRef)
		if err != nil {
			return false, nil
		}
		if _, err := gitOutput(ctx, task.WorktreePath, "merge-base", "--is-ancestor", observation.MergeCommit, base); err != nil {
			return false, nil
		}
		if _, err := gitOutput(ctx, task.WorktreePath, "diff", "--quiet", base, branchSHA); err != nil {
			return false, nil
		}
	}
	status, err := gitStatusOutput(ctx, task.WorktreePath, "--porcelain", "--untracked-files=all")
	if err != nil || status != "" {
		return false, nil
	}
	return true, nil
}

// requireNoLiveTaskAgent refuses approved discard while a Task-owned pane has
// a foreground process. Interrupted discard recovery requires Worker exit;
// a fresh approved teardown stops the Task's processes.
func (s *Service) requireNoLiveTaskAgent(ctx context.Context, project store.Project, task store.Task) error {
	const identityHelp = "Inspect the Worker with `posse peek`, then retry `posse teardown <task> --discard --user-approved \"<User's words>\"` to stop it"
	if s.Herdr == nil {
		return axi.Failure("discard_agent_identity_unavailable", "cannot verify whether the Task has a live agent", true, identityHelp)
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return axi.Failure("discard_agent_identity_unavailable", "cannot verify whether the Task has a live agent", true, err.Error(), identityHelp)
	}
	tabs := taskTabs(snapshot, project, task)
	for _, pane := range snapshot.Panes {
		restoredProof := restoredIdleTaskPane(snapshot, project, task, pane)
		if pane.Label == task.PaneLabel && pane.Agent != "" && !ownsTaskPane(snapshot, project, task, tabs, pane) && !restoredProof {
			return axi.Failure("discard_agent_identity_unavailable", "cannot verify that the Task-labeled pane belongs to this Worker", true, pane.PaneID, identityHelp)
		}
		if !ownsTaskPane(snapshot, project, task, tabs, pane) && !restoredProof {
			continue
		}
		raw, err := s.herdrCall(ctx, "pane.process_info", map[string]any{"pane_id": pane.PaneID})
		if err != nil {
			return axi.Failure("discard_agent_identity_unavailable", "cannot verify the Task pane's foreground process", true, err.Error(), identityHelp)
		}
		var info struct {
			ProcessInfo struct {
				PaneID                 string `json:"pane_id"`
				ShellPID               int    `json:"shell_pid"`
				ForegroundProcessGroup int    `json:"foreground_process_group_id"`
			} `json:"process_info"`
		}
		if err := json.Unmarshal(raw, &info); err != nil || info.ProcessInfo.PaneID != pane.PaneID || info.ProcessInfo.ShellPID <= 1 {
			return axi.Failure("discard_agent_identity_unavailable", "Herdr did not return a valid process identity for the Task pane", true, pane.PaneID, identityHelp)
		}
		foreground := info.ProcessInfo.ForegroundProcessGroup
		if foreground > 1 && foreground != info.ProcessInfo.ShellPID {
			if pane.Agent != "" {
				return axi.Failure("discard_live_agent", "refusing to discard a Task while its Worker agent is still running", false, "Interrupted discard recovery will not retarget a live Worker. Inspect it, then run `posse teardown "+taskIDString(task.Seq)+" --discard --user-approved \"<User's words>\"` to stop it")
			}
			return axi.Failure("discard_agent_identity_unavailable", "cannot verify that the Task pane's non-shell foreground process has exited", true, pane.PaneID, identityHelp)
		}
	}
	return nil
}

func (s *Service) sandboxPaneProcessInfo(ctx context.Context, paneID string) (paneProcessInfo, error) {
	raw, err := s.herdrCall(ctx, "pane.process_info", map[string]any{"pane_id": paneID})
	if err != nil {
		return paneProcessInfo{}, err
	}
	var response struct {
		ProcessInfo paneProcessInfo `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return paneProcessInfo{}, err
	}
	if response.ProcessInfo.PaneID != paneID || response.ProcessInfo.ShellPID <= 1 {
		return paneProcessInfo{}, fmt.Errorf("herdr did not return a valid process identity")
	}
	return response.ProcessInfo, nil
}

func foregroundProcess(info paneProcessInfo, foreground int) (name, cwd string, found bool) {
	for _, process := range info.ForegroundProcesses {
		if process.PID == foreground {
			return process.Name, process.CWD, true
		}
	}
	return "", "", false
}

func snapshotPane(snapshot herdr.Snapshot, paneID string) (herdr.Pane, bool) {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID {
			return pane, true
		}
	}
	return herdr.Pane{}, false
}

func snapshotAgentName(snapshot herdr.Snapshot, paneID string) string {
	for _, agent := range snapshot.Agents {
		if agent.PaneID == paneID {
			return agent.Name
		}
	}
	return ""
}

// waitTaskPanesGone verifies Herdr removed the Task's panes, allowing it a
// moment to notice that the stopped shell exited.
func (s *Service) waitTaskPanesGone(ctx context.Context, project store.Project, task store.Task) (teardownPanes, error) {
	deadline := time.Now().Add(paneRemovalWait)
	for {
		result, err := s.verifyTaskPanesGone(ctx, project, task)
		if err == nil || !time.Now().Before(deadline) || ctx.Err() != nil {
			return result, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

const paneRemovalWait = 5 * time.Second

func (s *Service) verifyTaskPanesGone(ctx context.Context, project store.Project, task store.Task) (teardownPanes, error) {
	plan, err := s.planTaskPaneTeardown(ctx, project, task)
	if err != nil {
		return teardownPanes{}, err
	}
	return s.verifyTaskPanesClosed(ctx, project, task, plan)
}

// planTaskPaneTeardown records the panes Herdr currently associates with a
// Task. Teardown uses the plan only to verify that Herdr removes those panes
// when their retained processes exit; it never closes a pane by id alone.
func (s *Service) planTaskPaneTeardown(ctx context.Context, project store.Project, task store.Task, dbs ...*store.DB) (taskPaneTeardownPlan, error) {
	plan := taskPaneTeardownPlan{paneIDs: map[string]bool{}, tabs: map[string]bool{}, workspaces: map[string]bool{}, workspaceLabels: map[string]string{}, completedProofs: map[string]string{}}
	if task.PaneLabel == "" && task.HerdrWorkspaceID == "" && task.PaneID == "" {
		return plan, nil
	}
	if s.Herdr == nil {
		return plan, axi.Failure("herdr_unavailable", "Herdr is required to verify Task pane teardown", true)
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return plan, err
	}
	plan.tabs = taskTabs(snapshot, project, task)
	if len(dbs) > 0 && dbs[0] != nil {
		proofs, err := s.planCompletedWorkerPaneProofs(ctx, dbs[0], project, task)
		if err != nil {
			return plan, err
		}
		plan.completedProofs = proofs
	}
	childID := ""
	for _, workspace := range snapshot.Workspaces {
		if workspace.WorkspaceID != task.HerdrWorkspaceID || workspace.WorkspaceID == project.HerdrWorkspaceID {
			continue
		}
		newLayout := workspace.Label == workerWorkspaceLabel(task) && (workspace.Root == "" || samePath(workspace.Root, task.WorktreePath))
		legacyLayout := workspace.Worktree.IsLinkedWorktree && samePath(workspace.Worktree.CheckoutPath, task.WorktreePath)
		if !newLayout && !legacyLayout {
			continue
		}
		matchedPane := false
		for _, pane := range snapshot.Panes {
			if pane.WorkspaceID == workspace.WorkspaceID && (pane.Label == task.PaneLabel || legacyLayout) && (pane.Label == task.PaneLabel || ownsTaskPane(snapshot, project, task, plan.tabs, pane)) {
				matchedPane = true
				break
			}
		}
		if matchedPane || newLayout && workspace.Label == workerWorkspaceLabel(task) {
			childID = workspace.WorkspaceID
			plan.workspaces[childID] = true
			plan.workspaceLabels[childID] = workspace.Label
		}
	}
	if !project.IsDirectory() {
		if task.ShortName != "" {
			for _, workspace := range snapshot.Workspaces {
				if workspace.Label != task.ShortName || workspace.Worktree.CheckoutPath != task.WorktreePath || !workspace.Worktree.IsLinkedWorktree {
					continue
				}
				var panes []herdr.Pane
				for _, pane := range snapshot.Panes {
					if pane.WorkspaceID == workspace.WorkspaceID {
						panes = append(panes, pane)
					}
				}
				if len(panes) == 1 && panes[0].Label == "" && panes[0].Agent == "" && pathInside(panes[0].CWD, task.WorktreePath) {
					plan.paneIDs[panes[0].PaneID] = true
					plan.workspaces[workspace.WorkspaceID] = true
					plan.returnFocusToLead = snapshot.FocusedWorkspaceID == workspace.WorkspaceID
				}
			}
		}
	}
	ownedIDs := map[string]bool{}
	for _, pane := range snapshot.Panes {
		if ownsTaskPane(snapshot, project, task, plan.tabs, pane) || plan.completedProofs[pane.PaneID] != "" {
			ownedIDs[pane.PaneID] = true
			plan.paneIDs[pane.PaneID] = true
			if pane.PaneID == snapshot.FocusedPaneID && leadPaneBeside(snapshot, project, pane) != "" {
				plan.returnFocusToLead = true
			}
		}
	}
	for paneID := range ownedIDs {
		plan.panes.Closed = append(plan.panes.Closed, paneID)
	}
	if childID != "" {
		if snapshot.FocusedWorkspaceID == childID {
			if _, found := findAppPane(snapshot.Panes, project.LeadPaneID, project.LeadLabel); found {
				plan.returnFocusToLead = true
			}
		}
		for _, pane := range snapshot.Panes {
			if pane.WorkspaceID == childID && !ownedIDs[pane.PaneID] {
				plan.panes.Foreign = append(plan.panes.Foreign, pane.PaneID)
			}
		}
	}
	for _, pane := range snapshot.Panes {
		if !plan.tabs[pane.TabID] || ownedIDs[pane.PaneID] {
			continue
		}
		if childID == "" || pane.WorkspaceID != childID {
			plan.panes.Foreign = append(plan.panes.Foreign, pane.PaneID)
		}
	}
	sort.Strings(plan.panes.Closed)
	plan.panes.Foreign = uniqueSorted(plan.panes.Foreign)
	return plan, nil
}

// verifyTaskPanesClosed accepts only panes Herdr removed after the retained
// process instances exited. Herdr 0.9.1 has no atomic close precondition, so a
// surviving Task pane is preserved and teardown fails closed.
func (s *Service) verifyTaskPanesClosed(ctx context.Context, project store.Project, task store.Task, plan taskPaneTeardownPlan) (teardownPanes, error) {
	result := teardownPanes{Foreign: append([]string(nil), plan.panes.Foreign...)}
	if len(plan.paneIDs) == 0 && task.PaneLabel == "" {
		return result, nil
	}
	if s.Herdr == nil {
		return result, axi.Failure("herdr_unavailable", "Herdr is required to verify Task pane teardown", true)
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return result, err
	}
	currentTabs := taskTabs(snapshot, project, task)
	for _, pane := range snapshot.Panes {
		if task.PaneLabel != "" && pane.Label == task.PaneLabel || ownsTaskPane(snapshot, project, task, plan.tabs, pane) {
			return result, axi.Failure("herdr_conditional_close_unavailable", fmt.Sprintf("Task pane %s remains open and Herdr cannot close it atomically against the verified process instance", pane.PaneID), false, "Inspect the pane, close it manually if it is still the Task's, then retry Teardown")
		}
		if plan.paneIDs[pane.PaneID] {
			return result, axi.Failure("herdr_conditional_close_unavailable", fmt.Sprintf("pane %s now occupies a verified Task pane identity; refusing to close it without Herdr's atomic process-instance check", pane.PaneID), false, "Inspect the pane and preserve any unrelated process or work, then retry Teardown")
		}
		if plan.tabs[pane.TabID] || plan.workspaces[pane.WorkspaceID] || currentTabs[pane.TabID] {
			result.Foreign = append(result.Foreign, pane.PaneID)
		}
	}
	for paneID := range plan.paneIDs {
		if _, found := snapshotPane(snapshot, paneID); !found {
			result.Closed = append(result.Closed, paneID)
		}
	}
	result.Closed = uniqueSorted(result.Closed)
	result.Foreign = uniqueSorted(result.Foreign)
	for workspaceID, expectedLabel := range plan.workspaceLabels {
		workspaceExists := false
		for _, workspace := range snapshot.Workspaces {
			if workspace.WorkspaceID == workspaceID && workspace.Label == expectedLabel {
				workspaceExists = true
				break
			}
		}
		if !workspaceExists {
			continue
		}
		hasPanes := false
		for _, pane := range snapshot.Panes {
			if pane.WorkspaceID == workspaceID {
				hasPanes = true
				break
			}
		}
		if hasPanes {
			continue
		}
		if _, err := s.herdrCall(ctx, "workspace.close", map[string]any{"workspace_id": workspaceID}); err != nil && !missingPaneError(err) {
			return result, err
		}
	}
	if plan.returnFocusToLead {
		if lead, found := findAppPane(snapshot.Panes, project.LeadPaneID, project.LeadLabel); found {
			_, _ = s.herdrCall(ctx, "pane.focus", map[string]any{"pane_id": lead.PaneID})
		}
	}
	return result, nil
}

// uniqueSorted returns sorted values without duplicates.
func uniqueSorted(values []string) []string {
	if len(values) == 0 {
		return values
	}
	sort.Strings(values)
	unique := values[:1]
	for _, value := range values[1:] {
		if value != unique[len(unique)-1] {
			unique = append(unique, value)
		}
	}
	return unique
}

// leadPaneBeside returns the Lead's pane when it shares pane's workspace.
func leadPaneBeside(snapshot herdr.Snapshot, project store.Project, pane herdr.Pane) string {
	lead, found := findAppPane(snapshot.Panes, project.LeadPaneID, project.LeadLabel)
	if !found || lead.WorkspaceID != pane.WorkspaceID {
		return ""
	}
	return lead.PaneID
}

// taskTabs returns the tabs that hold a pane carrying the Task's label and
// passing the agent check. Recorded tab, pane and workspace ids are never
// trusted alone: Herdr reuses workspace ids, and with them tab and pane ids,
// after a restart.
func taskTabs(snapshot herdr.Snapshot, project store.Project, task store.Task) map[string]bool {
	tabs := map[string]bool{}
	if task.PaneLabel == "" {
		return tabs
	}
	for _, pane := range snapshot.Panes {
		if pane.TabID != "" && pane.Label == task.PaneLabel && ownsTaskPane(snapshot, project, task, nil, pane) {
			tabs[pane.TabID] = true
		}
	}
	return tabs
}

// ownsTaskPane reports whether pane is the Task's: it carries the Task's
// label, or it is an unlabeled pane inside the Sandbox in one of the Task's
// tabs. An unlabeled pane elsewhere, even inside the Sandbox, is not the Task's.
// A pane running an agent must run one of the Task's launches.
func ownsTaskPane(snapshot herdr.Snapshot, project store.Project, task store.Task, tabs map[string]bool, pane herdr.Pane) bool {
	labelMatch := task.PaneLabel != "" && pane.Label == task.PaneLabel
	pathMatch := !labelMatch && pane.Label == "" && pane.TabID != "" && tabs[pane.TabID] && pathInside(pane.CWD, task.WorktreePath)
	if !labelMatch && !pathMatch {
		return false
	}
	if pane.Agent == "" {
		return true
	}
	return taskAgentMatchesPane(snapshot, project, task, pane)
}

const completedPaneCloseProof = "completed_worker_idle_shell"
const taskPaneOwnershipTokenKey = "posse_task_identity"

func completedPaneProofFailure(code, message string, retryable bool, details ...string) *axi.Error {
	help := append([]string{"proof: " + completedPaneCloseProof}, details...)
	return axi.Failure(code, message, retryable, help...)
}

func (s *Service) planCompletedWorkerPaneProofs(ctx context.Context, db *store.DB, project store.Project, task store.Task) (map[string]string, error) {
	proofs := map[string]string{}
	currentTask, err := db.TaskByID(ctx, project.ID, task.ID)
	if err != nil {
		return nil, err
	}
	if currentTask.Launches != task.Launches || currentTask.AgentName != task.AgentName || !completedWorkerHasNoReplacement(currentTask, project) {
		return proofs, nil
	}
	task = currentTask
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	var labeled []herdr.Pane
	for _, pane := range snapshot.Panes {
		if pane.Label == task.PaneLabel && task.PaneLabel != "" {
			labeled = append(labeled, pane)
		}
	}
	if len(labeled) == 0 {
		return proofs, nil
	}
	if len(labeled) != 1 {
		return nil, completedPaneProofFailure("task_pane_identity_ambiguous", "Task pane label does not identify exactly one pane", false, task.PaneLabel)
	}
	pane := labeled[0]
	tasks, err := db.Tasks(ctx, project.ID, true)
	if err != nil {
		return nil, err
	}
	for _, other := range tasks {
		if other.ID != task.ID && other.PaneID == pane.PaneID {
			return nil, completedPaneProofFailure("task_pane_identity_ambiguous", "restored Task pane is also claimed by another Task", false, taskIDString(other.Seq), pane.PaneID)
		}
	}
	if hasCanonicalTaskWorkerIdentity(snapshot, project.Name, pane.PaneID) {
		if snapshotAgentName(snapshot, pane.PaneID) == task.AgentName || pane.Agent == task.AgentName {
			return proofs, nil
		}
		return nil, completedPaneProofFailure("task_pane_replacement_worker", "a canonical Worker identity is reported for the completed Task pane", false, pane.PaneID)
	}
	if pane.PaneID != task.PaneID || pane.WorkspaceID != task.HerdrWorkspaceID {
		return nil, completedPaneProofFailure("task_pane_identity_changed", "restored Task pane no longer matches its recorded Herdr identity", false, pane.PaneID)
	}
	if reportedPaneAgentIdentity(snapshot, project, task, pane) {
		return nil, completedPaneProofFailure("task_pane_replacement_worker", "a reported Worker identity for the completed Task pane does not match its recorded identity", false, pane.PaneID)
	}
	if taskAgentMatchesPane(snapshot, project, task, pane) {
		return proofs, nil
	}
	if pane.Agent == "" && pane.AgentStatus != "exited" {
		return proofs, nil
	}
	if pane.AgentStatus != "idle" && pane.AgentStatus != "exited" {
		return nil, completedPaneProofFailure("task_pane_active_agent", "completed Task pane agent is not idle or exited", false, pane.PaneID)
	}
	if !restoredIdleTaskPane(snapshot, project, task, pane) {
		return proofs, nil
	}
	raw, err := s.herdrCall(ctx, "pane.process_info", map[string]any{"pane_id": pane.PaneID})
	if err != nil {
		return nil, completedPaneProofFailure("task_pane_process_identity_unavailable", "cannot verify the restored Task pane foreground process", false, err.Error())
	}
	var result struct {
		ProcessInfo paneProcessInfo `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.ProcessInfo.PaneID != pane.PaneID || result.ProcessInfo.ShellPID <= 1 || result.ProcessInfo.ForegroundProcessGroup != result.ProcessInfo.ShellPID {
		return nil, completedPaneProofFailure("task_pane_process_identity_unavailable", "restored Task pane does not have its shell in the foreground", false, pane.PaneID)
	}
	if !pathInside(pane.CWD, task.WorktreePath) {
		return nil, completedPaneProofFailure("task_pane_process_identity_unavailable", "restored Task pane is outside the Task Sandbox", false, pane.PaneID)
	}
	if !snapshotStillMatchesCompletedPane(ctx, s, project, task, pane, result.ProcessInfo.ShellPID) {
		return nil, completedPaneProofFailure("task_pane_process_identity_unavailable", "restored Task pane changed during ownership verification", false, pane.PaneID)
	}
	proofs[pane.PaneID] = completedPaneCloseProof
	return proofs, nil
}

func (s *Service) closeCompletedWorkerPanes(ctx context.Context, db *store.DB, project store.Project, task store.Task) ([]string, error) {
	if s.Herdr == nil {
		return nil, nil
	}
	proofs, err := s.planCompletedWorkerPaneProofs(ctx, db, project, task)
	if err != nil {
		return nil, err
	}
	closed := make([]string, 0, len(proofs))
	for paneID, proof := range proofs {
		latest, err := s.planCompletedWorkerPaneProofs(ctx, db, project, task)
		if err != nil {
			return closed, err
		}
		if latest[paneID] != proof {
			return closed, completedPaneProofFailure("task_pane_process_identity_unavailable", "restored Task pane ownership proof changed before closure", false, paneID)
		}
		if _, err := s.herdrCall(ctx, "pane.close", map[string]any{"pane_id": paneID}); err != nil && !missingPaneError(err) {
			return closed, err
		}
		snapshot, err := s.snapshot(ctx)
		if err != nil {
			return closed, err
		}
		if _, found := snapshotPane(snapshot, paneID); found {
			return closed, axi.Failure("task_pane_close_failed", "Herdr left the verified restored Task pane open", true, paneID)
		}
		closed = append(closed, paneID+":"+proof)
	}
	return closed, nil
}

func completedWorkerHasNoReplacement(task store.Task, project store.Project) bool {
	if task.State != store.StateDone && task.State != store.StateMerged && task.State != store.StateTornDown {
		return false
	}
	return task.Launches > 0 && task.AgentName == agentName(project.Name, task.Seq, task.Launches)
}

func snapshotStillMatchesCompletedPane(ctx context.Context, s *Service, project store.Project, task store.Task, pane herdr.Pane, shellPID int) bool {
	bootID, startTime, err := store.ProcessIdentityForPID(shellPID)
	if err != nil {
		return false
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return false
	}
	if !restoredIdleTaskPane(snapshot, project, task, pane) {
		return false
	}
	current, found := snapshotPane(snapshot, pane.PaneID)
	if !found || current.TabID != pane.TabID || current.WorkspaceID != pane.WorkspaceID || current.Agent != pane.Agent || !pathInside(current.CWD, task.WorktreePath) {
		return false
	}
	raw, err := s.herdrCall(ctx, "pane.process_info", map[string]any{"pane_id": pane.PaneID})
	if err != nil {
		return false
	}
	var result struct {
		ProcessInfo paneProcessInfo `json:"process_info"`
	}
	if json.Unmarshal(raw, &result) != nil || result.ProcessInfo.ShellPID != shellPID || result.ProcessInfo.ForegroundProcessGroup != shellPID {
		return false
	}
	currentBootID, currentStartTime, err := store.ProcessIdentityForPID(shellPID)
	return err == nil && currentBootID == bootID && currentStartTime == startTime
}

func restoredIdleTaskPane(snapshot herdr.Snapshot, project store.Project, task store.Task, pane herdr.Pane) bool {
	if !completedWorkerHasNoReplacement(task, project) || task.ContainmentMarker == "" || pane.Tokens[taskPaneOwnershipTokenKey] != task.ContainmentMarker || pane.Label != task.PaneLabel || pane.Label == "" || pane.PaneID != task.PaneID || pane.WorkspaceID != task.HerdrWorkspaceID {
		return false
	}
	if pane.AgentStatus != "idle" && pane.AgentStatus != "exited" {
		return false
	}
	matches := 0
	for _, candidate := range snapshot.Panes {
		if candidate.Label == task.PaneLabel {
			matches++
		}
	}
	return matches == 1 && !hasCanonicalTaskWorkerIdentity(snapshot, project.Name, pane.PaneID) && !reportedPaneAgentIdentity(snapshot, project, task, pane)
}

func reportedPaneAgentIdentity(snapshot herdr.Snapshot, project store.Project, task store.Task, pane herdr.Pane) bool {
	for _, agent := range snapshot.Agents {
		if agent.PaneID != pane.PaneID {
			continue
		}
		if agent.Name != "" {
			if !agentNameMatchesTask(agent.Name, project.Name, task.Seq) {
				return true
			}
			continue
		}
		if (agent.SessionID != "" || task.AgentSession != "") && !namelessAgentMatchesTaskSession(agent, task, pane) {
			return true
		}
	}
	return false
}

func hasCanonicalTaskWorkerIdentity(snapshot herdr.Snapshot, project, paneID string) bool {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID && canonicalTaskWorkerIdentity(pane.Agent, project) {
			return true
		}
	}
	for _, agent := range snapshot.Agents {
		if agent.PaneID == paneID && canonicalTaskWorkerIdentity(agent.Name, project) {
			return true
		}
	}
	return false
}

func canonicalTaskWorkerIdentity(name, project string) bool {
	index := strings.LastIndex(name, "-t")
	if index < 0 {
		return false
	}
	parts := strings.Split(name[index+2:], "-")
	if len(parts) != 2 {
		return false
	}
	sequence, sequenceErr := strconv.Atoi(parts[0])
	launch, launchErr := strconv.Atoi(parts[1])
	return sequenceErr == nil && launchErr == nil && sequence > 0 && launch > 0 && agentNameMatchesTask(name, project, sequence)
}

// taskAgentMatchesPane accepts a canonical launch name or the exact recorded
// session for a named Task pane whose current Herdr agent has no name.
func taskAgentMatchesPane(snapshot herdr.Snapshot, project store.Project, task store.Task, pane herdr.Pane) bool {
	var nameless *herdr.Agent
	namelessCount := 0
	hasNamedAgent := false
	for i := range snapshot.Agents {
		agent := snapshot.Agents[i]
		if agent.PaneID != pane.PaneID {
			continue
		}
		if agent.Name != "" {
			if agentNameMatchesTask(agent.Name, project.Name, task.Seq) {
				return true
			}
			hasNamedAgent = true
			continue
		}
		namelessCount++
		if nameless == nil {
			nameless = &snapshot.Agents[i]
		}
	}
	if nameless == nil || namelessCount != 1 || hasNamedAgent {
		return false
	}
	return namelessAgentMatchesTaskSession(*nameless, task, pane)
}

func namelessAgentMatchesTaskSession(agent herdr.Agent, task store.Task, pane herdr.Pane) bool {
	expectedKind := sessionref.NormalizeKind(task.AgentSessionKind)
	if expectedKind == "" || task.PaneID == "" || pane.PaneID != task.PaneID || !pathInside(pane.CWD, task.WorktreePath) {
		return false
	}
	if sessionref.NormalizeKind(pane.Agent) != expectedKind {
		return false
	}
	agentKind := agent.Agent
	if agentKind == "" {
		agentKind = agent.Kind
	}
	if agentKind == "" {
		agentKind = pane.Agent
	}
	if sessionref.NormalizeKind(agentKind) != expectedKind {
		return false
	}
	expectedSession := agentSessionID(task.AgentSessionKind, task.AgentSession)
	if expectedSession == "" {
		return false
	}
	agentSession := agentSessionID(agentKind, agent.SessionID)
	paneSession := agentSessionID(agentKind, string(pane.AgentSession))
	if agentSession != "" && paneSession != "" && agentSession != paneSession {
		return false
	}
	observedSession := agentSession
	if observedSession == "" {
		observedSession = paneSession
	}
	return observedSession != "" && observedSession == expectedSession
}

// agentNameMatchesTask reports whether name is one of the Task's launches as
// agentName builds it, including its sanitizing and length limit.
func agentNameMatchesTask(name, project string, sequence int) bool {
	cut := strings.LastIndexByte(name, '-')
	if cut < 0 {
		return false
	}
	launch, err := strconv.Atoi(name[cut+1:])
	if err != nil || launch < 1 || strconv.Itoa(launch) != name[cut+1:] {
		return false
	}
	return name == agentName(project, sequence, launch)
}

func pathInside(path, root string) bool {
	if path == "" || root == "" {
		return false
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	resolvedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(resolvedRoot), filepath.Clean(resolvedPath))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func missingPaneError(err error) bool {
	var axiErr *axi.Error
	if errors.As(err, &axiErr) {
		return axiErr.Code == "pane_not_found" || axiErr.Code == "tab_not_found" || axiErr.Code == "workspace_not_found" || axiErr.Code == "not_found"
	}
	var herdrErr *herdr.Error
	if !errors.As(err, &herdrErr) {
		return false
	}
	return herdrErr.Code == "pane_not_found" || herdrErr.Code == "tab_not_found" || herdrErr.Code == "workspace_not_found" || herdrErr.Code == "not_found"
}

func teardownContention(cause error) error {
	return axi.Failure("store_busy", cause.Error(), true, "Retry the command after the store is available")
}

func (s *Service) teardownIncomplete(ctx context.Context, db *store.DB, project store.Project, task store.Task, step string, cause error) error {
	if store.IsOnlyBusy(cause) {
		return teardownContention(cause)
	}
	if err := s.recordTeardownIncomplete(ctx, db, project, task, cause); err != nil {
		return errors.Join(cause, err)
	}
	retryable := !errors.Is(cause, store.ErrInvalidApprovedDiscardTransition)
	help := []string{}
	var structured *axi.Error
	if errors.As(cause, &structured) {
		retryable = retryable && structured.Retryable
		help = append(help, structured.Help...)
	}
	help = append(help, "Repair the failed "+step+" step, then retry `posse teardown "+taskIDString(task.Seq)+"`")
	return axi.Failure("teardown_incomplete", cause.Error(), retryable, help...)
}

func (s *Service) teardownDiscardIncomplete(ctx context.Context, db *store.DB, project store.Project, task store.Task, step string, cause error) error {
	if store.IsOnlyBusy(cause) {
		return teardownContention(cause)
	}
	if err := s.recordTeardownIncomplete(ctx, db, project, task, cause); err != nil {
		return errors.Join(cause, err)
	}
	retryable := true
	var structured *axi.Error
	if errors.As(cause, &structured) {
		retryable = structured.Retryable
	}
	return axi.Failure("teardown_incomplete", cause.Error(), retryable, "Repair the failed "+step+" step, then retry `posse teardown "+taskIDString(task.Seq)+" --discard --user-approved \"<User's original words>\"`")
}

func (s *Service) recordTeardownIncomplete(ctx context.Context, db *store.DB, project store.Project, task store.Task, cause error) error {
	if err := s.recordTeardownBlocked(ctx, db, project, task, cause); err != nil {
		return err
	}
	var structured *axi.Error
	if errors.As(cause, &structured) && slices.Contains([]string{"sandbox_processes_present", "discard_processes_present", "scratch_processes_present"}, structured.Code) {
		_ = s.regenerateProjects(ctx, db)
		return nil
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		return err
	}
	for _, notice := range notices {
		if notice.TaskID != task.ID || notice.Kind != "teardown_incomplete" {
			continue
		}
		var data struct {
			Cause       string `json:"cause"`
			BlockerPIDs []int  `json:"blocker_pids"`
		}
		if err := json.Unmarshal([]byte(notice.DataJSON), &data); err != nil {
			return err
		}
		var cleared bool
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(json_extract(data_json,'$.cleared'),false) FROM notices WHERE id=?`, notice.ID).Scan(&cleared); err != nil {
			return err
		}
		if !cleared && data.Cause == cause.Error() && len(data.BlockerPIDs) == 0 {
			_ = s.regenerateProjects(ctx, db)
			return nil
		}
	}
	summary := fmt.Sprintf("%s teardown incomplete: %s", taskDisplayName(task), cause)
	data, err := json.Marshal(map[string]any{"cause": cause.Error(), "blocker_pids": []int{}})
	if err != nil {
		return err
	}
	if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "teardown_incomplete", Summary: summary, DataJSON: string(data)}); err != nil {
		return err
	}
	_ = s.regenerateProjects(ctx, db)
	return nil
}
