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
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execution"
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
			{Key: "next", Value: "Run `posse lead` to read the Lead protocol and continue"},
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

func (s *Service) recover(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("recover", args, map[string]flagSpec{"all": {boolean: true}, "rebuild": {boolean: true}})
	if err != nil {
		return err
	}
	if parsed.Bool("all") {
		return axi.Failure("command_removed", "recover --all was replaced by `posse up --all`", false, "Run `posse up --all` to restore every Project that is not down")
	}
	if len(parsed.Positionals) != 0 || !parsed.Bool("rebuild") {
		return axi.Usage("recover requires --rebuild")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	if !rebuildCallerMayBeUser(ctx.Context, home) {
		return axi.Failure("user_only", "recover --rebuild can only be run by the User", false)
	}
	databasePath := filepath.Join(home, "posse.db")
	var orphanedSidecars []string
	if _, statErr := os.Stat(databasePath); errors.Is(statErr, os.ErrNotExist) {
		orphanedSidecars, err = preserveMissingDatabaseSidecars(databasePath)
		if err != nil {
			return fmt.Errorf("preserve orphaned database sidecars before rebuild: %w", err)
		}
	} else if statErr != nil {
		return statErr
	} else if store.IsCorruptDatabaseFile(databasePath) {
		if _, moveErr := moveCorruptDatabaseAside(databasePath); moveErr != nil {
			return fmt.Errorf("preserve corrupt database before rebuild: %w", moveErr)
		}
	}
	db, err := store.Open(home)
	if err != nil {
		return schemaFailure(err)
	}
	defer db.Close()
	if s.configCallerRole(ctx.Context, db) != "user" {
		return axi.Failure("user_only", "recover --rebuild can only be run by the User", false)
	}
	count, err := db.RebuildFromSnapshots(ctx.Context, home)
	if err != nil {
		return axi.Failure("rebuild_failed", "could not rebuild the database from Task snapshots", false, err.Error())
	}
	if err := execution.NewManager(db).EnsureSandboxLeases(ctx.Context); err != nil {
		return axi.Failure("rebuild_failed", "database was rebuilt, but Sandbox resource custody could not be reconciled", false, err.Error())
	}
	result := axi.Object{{Key: "rebuilt_tasks", Value: count}, {Key: "source", Value: filepath.Join(home, "projects")}}
	if len(orphanedSidecars) > 0 {
		result = append(result, axi.Field{Key: "orphaned_sidecars", Value: orphanedSidecars})
	}
	return ctx.Print(result)
}

func rebuildCallerMayBeUser(ctx context.Context, home string) bool {
	if os.Getenv("HERDR_PANE_ID") != "" {
		return false
	}
	if root, err := gitTop(ctx, ""); err == nil && store.IsTaskWorktreeSnapshot(home, root) {
		return false
	}
	return true
}

func preserveMissingDatabaseSidecars(path string) ([]string, error) {
	stamp := time.Now().UTC().Format("20060102T150405.000000000")
	backup := path + ".orphaned-" + stamp
	type movedFile struct{ source, target string }
	var moved []movedFile
	for _, suffix := range []string{"-wal", "-shm"} {
		source := path + suffix
		target := backup + suffix
		if err := os.Rename(source, target); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			var rollbackErr error
			for index := len(moved) - 1; index >= 0; index-- {
				rollbackErr = errors.Join(rollbackErr, os.Rename(moved[index].target, moved[index].source))
			}
			return nil, errors.Join(err, rollbackErr)
		}
		moved = append(moved, movedFile{source: source, target: target})
	}
	orphaned := make([]string, len(moved))
	for index, file := range moved {
		orphaned[index] = file.target
	}
	return orphaned, nil
}

func moveCorruptDatabaseAside(path string) (string, error) {
	stamp := time.Now().UTC().Format("20060102T150405.000000000")
	backup := path + ".corrupt-" + stamp
	type movedFile struct{ source, target string }
	var moved []movedFile
	for _, suffix := range []string{"-wal", "-shm", ""} {
		source := path + suffix
		target := backup + suffix
		if err := os.Rename(source, target); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			for index := len(moved) - 1; index >= 0; index-- {
				_ = os.Rename(moved[index].target, moved[index].source)
			}
			return "", err
		}
		moved = append(moved, movedFile{source: source, target: target})
	}
	return backup, nil
}

func recoverableTaskState(state store.State) bool {
	switch state {
	case store.StateWorking, store.StateNeedsDecision, store.StateBlocked, store.StateStalled, store.StateLost, store.StateFailed:
		return true
	default:
		return false
	}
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
		return store.Project{}, axi.Failure("herdr_invalid_response", "Herdr did not return a recovered Project workspace", true)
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
			return axi.Failure("herdr_invalid_response", "Herdr did not return a pane for the restarted Lead", true)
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
		return axi.Failure("config_invalid", "unknown Lead agent kind "+kind, false)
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
			return axi.Failure("agent_exit_timeout", "Herdr did not return the recorded Lead pane to its shell", true, "Inspect the Lead pane and retry recovery")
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
	return errors.As(err, &cliError) && (cliError.Code == "agent_not_found" || cliError.Code == "agent_not_ready" || cliError.Code == "not_found")
}
