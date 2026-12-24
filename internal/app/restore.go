package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/sessionref"
	"github.com/thanhbinh1905/posse/internal/store"
)

// paneAgentRunning reports whether Herdr confirms a running agent in the pane.
func paneAgentRunning(pane herdr.Pane) bool {
	return pane.Agent != "" && pane.AgentStatus != "" && pane.AgentStatus != "unknown" && pane.AgentStatus != "exited" && pane.AgentStatus != "stopped"
}

// observeLeadAgent records the agent kind and session running in the Lead
// pane, so the next `posse up` brings back that Lead rather than lead.harness.
func observeLeadAgent(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot) error {
	if project.IsDown() || project.LeadPaneID == "" {
		return nil
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID != project.LeadPaneID || pane.WorkspaceID != project.HerdrWorkspaceID {
			continue
		}
		if pane.Agent == "" || pane.AgentStatus == "exited" || pane.AgentStatus == "stopped" {
			return nil
		}
		kind := sessionref.NormalizeKind(pane.Agent)
		return db.ObserveProjectLeadAgent(ctx, project, store.LeadAgent{Kind: kind, Session: agentSessionID(kind, string(pane.AgentSession))})
	}
	return nil
}

func claudeLeadSessionExists(session string) bool {
	session = strings.TrimSuffix(filepath.Base(session), ".jsonl")
	configDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		configDir = filepath.Join(home, ".claude")
	}
	projects := filepath.Join(configDir, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	for _, dir := range entries {
		if _, err := os.Stat(filepath.Join(projects, dir.Name(), session+".jsonl")); !dir.Type().IsRegular() && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

func (launch leadLaunch) withResume(kindName string, kind config.Kind, session string) leadLaunch {
	if kindName == "claude" && !claudeLeadSessionExists(session) {
		session = ""
	}
	if session == "" || len(kind.ResumeArgs) == 0 {
		return launch
	}
	for _, arg := range kind.ResumeArgs {
		launch.Args = append(launch.Args, strings.ReplaceAll(arg, "{session}", session))
	}
	return launch
}

func (s *Service) restoreWorkers(ctx context.Context, db *store.DB, home string, project store.Project, cfg config.Config, snapshot herdr.Snapshot) error {
	tasks, err := db.LiveTasks(ctx, project.ID)
	if err != nil {
		return err
	}
	var restored []string
	var failures error
	for _, candidate := range tasks {
		task, err := db.TaskByID(ctx, project.ID, candidate.ID)
		if err != nil {
			return err
		}
		if task.Declared == "fail" || !recoverableTask(task) {
			continue
		}
		pane, found := findTaskPane(snapshot.Panes, task)
		if found && pane.WorkspaceID != project.HerdrWorkspaceID {
			s.placeWorkerWorkspace(ctx, db, home, project.ID, task.ID, project.HerdrWorkspaceID, pane.WorkspaceID)
		}
		running := task.AgentServerStartedAt == snapshot.ServerStartedAt && hasLiveAgent(pane) || task.AgentServerStartedAt == "" && paneAgentRunning(pane)
		if found && running {
			unconfined, err := s.taskHarnessUnconfined(ctx, task, pane, cfg.Sandbox.Confine, taskKind(cfg, task))
			if err != nil && !missingPaneError(err) {
				failures = errors.Join(failures, fmt.Errorf("restore %s: %w", taskIDString(task.Seq), err))
				continue
			}
			if err == nil && !unconfined {
				continue
			}
		}
		since := time.Now().UnixMilli()
		if _, err := s.relaunchTaskAttempt(ctx, db, home, project, cfg, task, "", true, 0, 0); err != nil {
			failures = errors.Join(failures, fmt.Errorf("restore %s: %w", taskIDString(task.Seq), err))
			// The old Worker may have recorded no exit, so a restore that left no agent reports it.
			if current, currentErr := db.TaskByID(ctx, project.ID, task.ID); currentErr == nil && !s.paneHasAgentAuthority(ctx, current.PaneID) {
				key := "restore:" + snapshot.ServerStartedAt
				failures = errors.Join(failures, db.KeyExitNotices(ctx, task.ID, key, since), db.CreateNoticeOnce(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_exited", Summary: task.Title + ": Worker exited", DataJSON: fmt.Sprintf(`{"task_launches":%d}`, current.Launches), CreatedAt: time.Now().UnixMilli()}, key))
			}
			continue
		}
		restored = append(restored, taskDisplayName(task))
	}
	if len(restored) > 0 {
		_, err = db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "recovery", Summary: "Restored Workers: " + strings.Join(restored, ", "), DataJSON: marshalJSON(map[string]any{"server_started_at": snapshot.ServerStartedAt, "tasks": restored})})
	}
	return errors.Join(failures, err)
}
