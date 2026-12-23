package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type openedTab struct {
	WorkspaceID string
	TabID       string
	PaneID      string
}

func leadWorkspaceLabel(project store.Project) string { return "Lead:" + project.Name }

func workerWorkspaceLabel(task store.Task) string { return "└ " + workerTabLabel(task) }

func leadWorkspace(snapshot herdr.Snapshot, project store.Project) (string, bool) {
	if project.HerdrWorkspaceID == "" {
		return "", false
	}
	for _, pane := range snapshot.Panes {
		if pane.WorkspaceID == project.HerdrWorkspaceID {
			return project.HerdrWorkspaceID, true
		}
	}
	if project.LeadPaneID == "" {
		for _, workspace := range snapshot.Workspaces {
			if workspace.WorkspaceID == project.HerdrWorkspaceID {
				return project.HerdrWorkspaceID, true
			}
		}
	}
	return "", false
}

func isLegacyWorkerWorkspace(snapshot herdr.Snapshot, project store.Project, task store.Task, pane herdr.Pane) bool {
	if project.Kind == store.ProjectKindWorkspace || pane.WorkspaceID == "" || pane.WorkspaceID != task.HerdrWorkspaceID {
		return false
	}
	for _, workspace := range snapshot.Workspaces {
		if workspace.WorkspaceID == pane.WorkspaceID {
			return workspace.Worktree.IsLinkedWorktree && samePath(workspace.Worktree.CheckoutPath, task.WorktreePath)
		}
	}
	return false
}

func sandboxOccupied(holder string) error {
	return cli.Fail("ownership_uncertain", "another Herdr workspace already holds this Sandbox: "+holder, "Inspect the Sandbox's open panes before retrying")
}

func workspaceMatchesTaskPath(snapshot herdr.Snapshot, workspace herdr.Workspace, task store.Task, path string) bool {
	if workspace.Root != "" && samePath(workspace.Root, path) {
		return true
	}
	if workspace.Worktree.IsLinkedWorktree && samePath(workspace.Worktree.CheckoutPath, path) {
		return true
	}
	for _, pane := range snapshot.Panes {
		if pane.WorkspaceID != workspace.WorkspaceID || !samePath(pane.CWD, path) {
			continue
		}
		if _, owned := findTaskPane([]herdr.Pane{pane}, task); owned {
			return true
		}
	}
	return false
}

func (s *Service) openWorkerTab(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, path, displayAgent string) (openedTab, error) {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return openedTab{}, err
	}
	workspaceID, found := leadWorkspace(snapshot, project)
	if !found {
		return openedTab{}, cli.Fail("lead_missing", "the Lead's Herdr workspace is not open", "Run `posse up` to restart the Lead, then retry")
	}
	reuseWorkerWorkspace := false
	for _, workspace := range snapshot.Workspaces {
		if workspace.WorkspaceID == project.HerdrWorkspaceID {
			continue
		}
		matchesPath := workspaceMatchesTaskPath(snapshot, workspace, task, path)
		if !matchesPath {
			continue
		}
		isOwnWorkspace := workspace.WorkspaceID == task.HerdrWorkspaceID && workspace.WorkspaceID != project.HerdrWorkspaceID &&
			matchesPath && workspace.Label == workerWorkspaceLabel(task)
		if isOwnWorkspace {
			workspaceID = workspace.WorkspaceID
			reuseWorkerWorkspace = true
			continue
		}
		for _, pane := range snapshot.Panes {
			if pane.WorkspaceID == workspace.WorkspaceID {
				return openedTab{}, sandboxOccupied("workspace " + workspace.WorkspaceID + ", pane " + pane.PaneID)
			}
		}
		return openedTab{}, sandboxOccupied("workspace " + workspace.WorkspaceID)
	}
	for _, pane := range snapshot.Panes {
		if !samePath(pane.CWD, path) || pane.PaneID == task.PaneID {
			continue
		}
		otherTaskPane := strings.HasPrefix(pane.Label, "posse:"+project.Name+":t") && pane.Label != task.PaneLabel
		if (!project.HasMembers() && !reuseWorkerWorkspace) || pane.WorkspaceID != workspaceID || otherTaskPane {
			return openedTab{}, sandboxOccupied("pane " + pane.PaneID + " label " + pane.Label + " in workspace " + pane.WorkspaceID)
		}
	}
	method := "workspace.create"
	params := map[string]any{
		"cwd": path, "label": workerWorkspaceLabel(task), "focus": false, "no_focus": true,
		"env": map[string]string{workerHomeEnv: filepath.Clean(home)},
	}
	if reuseWorkerWorkspace {
		method = "tab.create"
		params = map[string]any{"workspace_id": workspaceID, "cwd": path, "label": workerTabLabel(task), "focus": false,
			"env": map[string]string{workerHomeEnv: filepath.Clean(home)}}
	}
	raw, err := s.herdrCall(ctx, method, params)
	if err != nil {
		return openedTab{}, err
	}
	var result struct {
		AlreadyOpen bool `json:"already_open"`
		Workspace   struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspace"`
		Tab struct {
			TabID string `json:"tab_id"`
		} `json:"tab"`
		RootPane struct {
			PaneID string `json:"pane_id"`
			TabID  string `json:"tab_id"`
		} `json:"root_pane"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.RootPane.PaneID == "" {
		return openedTab{}, cli.Fail("herdr_unavailable", "Herdr did not return the Worker's pane").WithRetry(true)
	}
	if result.AlreadyOpen {
		return openedTab{}, cli.Fail("ownership_uncertain", "the Worker tab was opened before Posse could label its pane", "Inspect the Sandbox's open panes before retrying")
	}
	if !reuseWorkerWorkspace {
		if result.AlreadyOpen || result.Workspace.WorkspaceID == "" || result.Workspace.WorkspaceID == project.HerdrWorkspaceID {
			return openedTab{}, cli.Fail("ownership_uncertain", "Herdr did not create a new Worker workspace", "Inspect the Sandbox's open panes before retrying")
		}
		workspaceID = result.Workspace.WorkspaceID
	}
	opened := openedTab{WorkspaceID: workspaceID, TabID: result.RootPane.TabID, PaneID: result.RootPane.PaneID}
	if opened.TabID == "" {
		opened.TabID = result.Tab.TabID
	}
	if _, err := s.herdrCall(ctx, "workspace.rename", map[string]any{"workspace_id": opened.WorkspaceID, "label": workerWorkspaceLabel(task)}); err != nil {
		s.closeUnlabeledWorker(ctx, project, task, opened)
		return openedTab{}, err
	}
	task.PaneID = opened.PaneID
	metadata := workerDisplayMetadata(task, "", displayAgent)
	if _, err := s.herdrCall(ctx, "pane.report_metadata", metadata); err != nil {
		s.closeUnlabeledWorker(ctx, project, task, opened)
		return openedTab{}, err
	}
	if _, err := s.herdrCall(ctx, "pane.rename", map[string]any{"pane_id": opened.PaneID, "label": task.PaneLabel}); err != nil {
		s.closeUnlabeledWorker(ctx, project, task, opened)
		return openedTab{}, err
	}
	if db != nil {
		s.placeWorkerWorkspace(ctx, db, home, project.ID, task.ID, project.HerdrWorkspaceID, opened.WorkspaceID)
	}
	return opened, nil
}

func (s *Service) closeUnlabeledWorker(ctx context.Context, project store.Project, task store.Task, opened openedTab) {
	if opened.WorkspaceID != "" && opened.WorkspaceID != task.HerdrWorkspaceID {
		_, _ = s.herdrCall(ctx, "workspace.close", map[string]any{"workspace_id": opened.WorkspaceID})
	} else if opened.TabID != "" {
		_, _ = s.herdrCall(ctx, "tab.close", map[string]any{"tab_id": opened.TabID})
	}
}

func findTaskPane(panes []herdr.Pane, task store.Task) (herdr.Pane, bool) {
	if task.ContainmentMarker != "" {
		for _, pane := range panes {
			if pane.Tokens[taskPaneOwnershipTokenKey] == task.ContainmentMarker {
				return pane, true
			}
		}
		for _, pane := range panes {
			if pane.Tokens[taskPaneOwnershipTokenKey] == "" && pane.Label == task.PaneLabel && pathInside(pane.CWD, task.WorktreePath) {
				return pane, true
			}
		}
		return herdr.Pane{}, false
	}
	pane, found := herdr.FindPane(panes, task.PaneID, task.PaneLabel)
	if found && pane.Label == "" && !pathInside(pane.CWD, task.WorktreePath) {
		return herdr.Pane{}, false
	}
	return pane, found
}

// replaceWorkerPane moves a Task whose stopped agent left an agent record
// into a fresh pane. The old pane is closed only while its shell is still the
// foreground. An unstarted pane holds only the agent that Herdr is about to
// resume, so it closes even if that agent started meanwhile.
func (s *Service) replaceWorkerPane(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, old herdr.Pane, kind string, unstarted bool) (herdr.Pane, error) {
	opened, err := s.openWorkerTab(ctx, db, home, project, task, task.WorktreePath, kind)
	if err != nil {
		return herdr.Pane{}, err
	}
	fresh := herdr.Pane{PaneID: opened.PaneID, WorkspaceID: opened.WorkspaceID, TabID: opened.TabID, Label: task.PaneLabel}
	group := 0
	if !unstarted {
		group, err = s.paneAgentGroup(ctx, old.PaneID)
	}
	if err != nil {
		if missingPaneError(err) {
			return fresh, nil
		}
		return fresh, err
	}
	if group != 0 {
		return fresh, agentStopPaneChanged(old.PaneID)
	}
	if _, err := s.herdrCall(ctx, "pane.close", map[string]any{"pane_id": old.PaneID}); err != nil && !missingPaneError(err) {
		return fresh, err
	}
	return fresh, nil
}
