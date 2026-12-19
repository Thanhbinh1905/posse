package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) context(ctx *axi.Context, args []string) error {
	if len(args) != 0 {
		return nil
	}
	paneID := os.Getenv("HERDR_PANE_ID")
	if paneID == "" {
		return nil
	}
	home, err := s.homePath()
	if err != nil {
		return nil
	}
	db, err := store.OpenReadOnly(home)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return nil
	}
	defer db.Close()
	if task, err := db.TaskByPane(ctx.Context, paneID); err == nil {
		project, err := db.ProjectByID(ctx.Context, task.ProjectID)
		if err != nil {
			return nil
		}
		_ = ctx.PrintWithoutHelp(axi.Object{
			{Key: "role", Value: "worker"},
			{Key: "project", Value: project.Name},
			{Key: "task", Value: taskIDString(task.Seq)},
			{Key: "state", Value: string(task.State)},
			{Key: "next", Value: "Run `posse brief` to read your launch Brief and continue"},
		})
	}
	if project, err := db.ProjectByLeadPane(ctx.Context, paneID); err == nil {
		if !s.recordedLeadIsLive(ctx.Context, paneID) {
			return nil
		}
		_ = ctx.PrintWithoutHelp(axi.Object{
			{Key: "role", Value: "lead"},
			{Key: "project", Value: project.Name},
			{Key: "next", Value: "Run `posse up --instructions` to read the Lead protocol and continue"},
		})
	}
	return nil
}

func (s *Service) recordedLeadIsLive(ctx context.Context, paneID string) bool {
	if s.Herdr == nil {
		return false
	}
	snapshot, err := s.Herdr.Snapshot(ctx)
	if err != nil {
		return false
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID && pane.Agent != "" && pane.AgentStatus != "exited" && pane.AgentStatus != "stopped" {
			return true
		}
	}
	return false
}

func recoverableTask(task store.Task) bool {
	return task.State == store.StateActive && !task.Done()
}

func (s *Service) ensureRecoveryWorkspace(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot) (store.Project, error) {
	// Reconcile follows a Lead pane that moved; a reused id is not the Lead's.
	if _, found := leadWorkspace(snapshot, project); found {
		return project, nil
	}
	var created json.RawMessage
	created, err := s.herdrCall(ctx, "workspace.create", map[string]any{"cwd": project.Root, "label": leadWorkspaceLabel(project), "focus": false, "no_focus": true})
	if err != nil {
		return store.Project{}, err
	}
	var result struct {
		Workspace struct {
			WorkspaceID string `json:"workspace_id"`
		} `json:"workspace"`
	}
	if err := json.Unmarshal(created, &result); err != nil {
		return store.Project{}, err
	}
	if result.Workspace.WorkspaceID == "" {
		return store.Project{}, cli.Fail("herdr_unavailable", "Herdr did not return a recovered Project workspace").WithRetry(true)
	}
	if err := db.SetProjectWorkspace(ctx, project.ID, result.Workspace.WorkspaceID); err != nil {
		return store.Project{}, err
	}
	return db.ProjectByID(ctx, project.ID)
}

func (s *Service) restartLead(ctx context.Context, db *store.DB, home string, project store.Project, cfg config.Config, snapshot herdr.Snapshot) (returnErr error) {
	if err := refuseForeignLeadForProject(snapshot, project, os.Getenv("HERDR_PANE_ID")); err != nil {
		return err
	}
	now := time.Now()
	claimed, err := db.ClaimLeadStart(ctx, project.ID, now.UnixMilli(), now.Add(-2*time.Minute).UnixMilli(), "restore", os.Getpid())
	if err != nil {
		return err
	}
	if !claimed {
		return nil
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if releaseErr := db.ReleaseLeadStart(releaseCtx, project.ID, "restore", os.Getpid()); releaseErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("release Lead start claim: %w", releaseErr))
		}
	}()
	var current *herdr.Pane
	leadLabel := project.LeadLabel
	if leadLabel == "" {
		leadLabel = "posse:" + project.Name + ":lead"
	}
	for i := range snapshot.Panes {
		pane := &snapshot.Panes[i]
		if pane.PaneID == project.LeadPaneID && project.LeadPaneID != "" || pane.Label == leadLabel {
			current = pane
			break
		}
	}
	if current != nil && current.Agent != "" {
		if err := s.stopLeadAgent(ctx, current.PaneID, current.Agent); err != nil {
			return err
		}
	}
	if current == nil {
		var created json.RawMessage
		var err error
		created, err = s.herdrCall(ctx, "tab.create", map[string]any{"workspace_id": project.HerdrWorkspaceID, "cwd": project.Root, "label": project.LeadLabel, "focus": false, "no_focus": true})
		if err != nil {
			return err
		}
		var result struct {
			RootPane struct {
				PaneID string `json:"pane_id"`
			} `json:"root_pane"`
		}
		if err := json.Unmarshal(created, &result); err != nil {
			return err
		}
		if result.RootPane.PaneID == "" {
			return cli.Fail("herdr_unavailable", "Herdr did not return a pane for the restarted Lead").WithRetry(true)
		}
		current = &herdr.Pane{PaneID: result.RootPane.PaneID, WorkspaceID: project.HerdrWorkspaceID}
	}
	label := project.LeadLabel
	if label == "" {
		label = "posse:" + project.Name + ":lead"
	}
	if _, err := s.herdrCall(ctx, "pane.rename", map[string]any{"pane_id": current.PaneID, "label": label}); err != nil {
		return err
	}
	if _, err := s.herdrCall(ctx, "workspace.rename", map[string]any{"workspace_id": current.WorkspaceID, "label": leadWorkspaceLabel(project)}); err != nil {
		return err
	}
	kind, session, err := s.restoreLeadAgent(ctx, db, project, cfg)
	if err != nil {
		return err
	}
	if _, ok := cfg.Kinds[kind]; !ok {
		return cli.Fail("config_invalid", "unknown Lead agent kind "+kind)
	}
	if _, err := s.herdrCall(ctx, "pane.report_metadata", leadDisplayMetadata(project, current.PaneID, "", kind)); err != nil {
		return err
	}
	gaps, err := s.readiness(ctx, db, project, cfg)
	if err != nil {
		return err
	}
	leadStart, err := s.prepareLeadLaunch(home, project, cfg, kind, gaps)
	if err != nil {
		return err
	}
	leadStart = leadStart.withResume(cfg.Kinds[kind], session)
	launch, err := db.NextLeadLaunch(ctx, project.ID)
	if err != nil {
		return err
	}
	// Herdr's agent.start has no env parameter, so launchAgent exports the
	// environment only into the Lead's shell, not global config or other panes.
	if err := s.launchAgent(ctx, current.PaneID, leadAgentName(project.Name, launch), kind, leadStart.Args, leadStart.Env, filepath.Join(home, "projects", project.Name, "lead-launch.sh")); err != nil {
		return err
	}
	if err := s.waitLeadStarted(ctx, current.PaneID, leadStart); err != nil {
		return err
	}
	if err := db.SetProjectLeadAgent(ctx, project.ID, store.LeadAgent{Kind: kind, Session: session}); err != nil {
		return err
	}
	if err := db.SetProjectLead(ctx, project.ID, current.WorkspaceID, current.PaneID, label); err != nil {
		return err
	}
	project, err = db.ProjectByID(ctx, project.ID)
	if err != nil {
		return err
	}
	s.relabelProjectTabs(ctx, db, project)
	if leadStart.TypedPrompt != "" {
		if err := s.deliverLaunchPrompt(ctx, current.PaneID, leadStart.TypedPrompt); err != nil {
			return err
		}
	}
	if leadStart.HandoffLoaded {
		if err := s.archiveStartedLeadHandoff(ctx, home, project); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) stopLeadAgent(ctx context.Context, paneID, agent string) error {
	if _, err := s.herdrCall(ctx, "agent.send_keys", map[string]any{"target": paneID, "keys": []string{"ctrl+c"}}); err != nil && !inactiveLeadAgentError(err) {
		return err
	}
	if err := s.waitLeadShellFor(ctx, paneID, 500*time.Millisecond); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, err := s.herdrCall(ctx, "agent.send_keys", map[string]any{"target": paneID, "keys": []string{"esc"}}); err != nil && !inactiveLeadAgentError(err) {
			return err
		}
		if err := s.waitLeadShellFor(ctx, paneID, 500*time.Millisecond); err == nil {
			return nil
		} else if ctx.Err() != nil {
			return ctx.Err()
		}
		command := leadExitCommand(agent)
		if command != "" {
			if _, err := s.herdrCall(ctx, "agent.prompt", map[string]any{"target": paneID, "text": command}); err != nil && !inactiveLeadAgentError(err) {
				return err
			}
		} else if _, err := s.herdrCall(ctx, "agent.send_keys", map[string]any{"target": paneID, "keys": []string{"ctrl+d"}}); err != nil && !inactiveLeadAgentError(err) {
			return err
		}
	} else {
		return nil
	}
	return s.waitLeadShell(ctx, paneID)
}

func leadExitCommand(agent string) string {
	switch strings.ToLower(agent) {
	case "claude":
		return "/exit"
	case "codex", "pi", "opencode":
		return "/quit"
	default:
		return ""
	}
}

func (s *Service) waitLeadShell(ctx context.Context, paneID string) error {
	return s.waitLeadShellFor(ctx, paneID, 10*time.Second)
}

func (s *Service) waitLeadShellFor(ctx context.Context, paneID string, timeout time.Duration) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		if s.leadPaneIsShell(ctx, paneID) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			return cli.Fail("harness_unavailable", "Herdr did not return the recorded Lead pane to its shell", "Inspect the Lead pane and retry recovery").WithRetry(true)
		case <-ticker.C:
		}
	}
}

func (s *Service) leadPaneIsShell(ctx context.Context, paneID string) bool {
	snapshot, err := s.Herdr.Snapshot(ctx)
	if err != nil {
		return false
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID != paneID {
			continue
		}
		if pane.Agent == "" || pane.AgentStatus == "exited" || pane.AgentStatus == "stopped" {
			return true
		}
		if pane.AgentStatus != "unknown" && pane.AgentStatus != "idle" {
			return false
		}
		raw, err := s.herdrCall(ctx, "pane.process_info", map[string]any{"pane_id": paneID})
		if err != nil {
			return false
		}
		var result struct {
			ProcessInfo paneProcessInfo `json:"process_info"`
		}
		if json.Unmarshal(raw, &result) != nil {
			return false
		}
		return result.ProcessInfo.PaneID == paneID && result.ProcessInfo.ShellPID > 1 && result.ProcessInfo.ForegroundProcessGroup == result.ProcessInfo.ShellPID
	}
	return false
}

func inactiveLeadAgentError(err error) bool {
	var apiError *herdr.Error
	if errors.As(err, &apiError) {
		return apiError.Code == "agent_not_found" || apiError.Code == "agent_not_ready" || apiError.Code == "not_found"
	}
	var cliError *axi.Error
	return errors.As(err, &cliError) && (cliError.Code == "agent_missing" || cliError.Code == "herdr_not_found")
}
