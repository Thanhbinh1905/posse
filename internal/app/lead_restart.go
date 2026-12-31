package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/herdr"
	posseproject "github.com/thanhbinh1905/posse/internal/project"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) context(ctx *axi.Context, args []string) error {
	if len(args) != 0 {
		return nil
	}
	if os.Getenv("HERDR_PANE_ID") == "" {
		return nil
	}
	paneID := s.callerPane(ctx.Context)
	opened := os.Getenv(workerHomeEnv) == "" && leadSetupFromEnv().PaneID != ""
	home, err := s.homePath()
	if err != nil {
		return nil
	}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		if opened {
			return printLeadContext(ctx, "setting_up", os.Getenv("POSSE_PROJECT"))
		}
		return nil
	}
	defer db.Close()
	if project, found := s.reopenedLead(ctx.Context, db, paneID); found {
		return printLeadContext(ctx, "lead", project.Name, partialLeadWarnings(home, project)...)
	}
	if opened {
		return printLeadContext(ctx, "setting_up", os.Getenv("POSSE_PROJECT"))
	}
	if task, err := s.callerTask(ctx.Context, db); err == nil {
		project, err := db.ProjectByID(ctx.Context, task.ProjectID)
		if err != nil {
			return nil
		}
		_ = ctx.PrintWithoutHelp(axi.Object{
			{Key: "role", Value: "worker"},
			{Key: "project", Value: project.Name},
			{Key: "task", Value: taskIDString(task.Seq)},
			{Key: "state", Value: string(task.State)},
			{Key: "next", Value: "Follow your launch prompt; run `posse brief` only if your Brief is not in context (as after a compaction)"},
		})
		return nil
	}
	if project, err := s.projectByLeadPane(ctx.Context, db, paneID); err == nil && s.recordedLeadIsLive(ctx.Context, paneID) {
		return printLeadContext(ctx, "lead", project.Name, partialLeadWarnings(home, project)...)
	}
	return nil
}

func printLeadContext(ctx *axi.Context, role, project string, warnings ...string) error {
	result := axi.Object{
		{Key: "role", Value: role},
		{Key: "project", Value: project},
		{Key: "next", Value: "Run `posse up --instructions` to read the Lead protocol and continue"},
		{Key: "delegation", Value: strings.TrimSpace(posseproject.Delegation)},
	}
	if len(warnings) > 0 {
		result = append(result, axi.Field{Key: "warnings", Value: warnings})
	}
	_ = ctx.PrintWithoutHelp(result)
	return nil
}

// reopenedLead finds the Project whose Lead Herdr reopened in this pane: the
// pane keeps its label and its agent session even when Herdr gives it a new id.
func (s *Service) reopenedLead(ctx context.Context, db *store.DB, paneID string) (store.Project, bool) {
	if s.Herdr == nil {
		return store.Project{}, false
	}
	snapshot, err := s.Herdr.Snapshot(ctx)
	if err != nil {
		return store.Project{}, false
	}
	projects, err := db.Projects(ctx)
	if err != nil {
		return store.Project{}, false
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID != paneID {
			continue
		}
		for _, project := range projects {
			if !project.IsDown() && isLeadPane(ctx, db, project, pane) {
				return project, true
			}
		}
	}
	return store.Project{}, false
}

func isLeadPane(ctx context.Context, db *store.DB, project store.Project, pane herdr.Pane) bool {
	if pane.Label == leadPaneLabel(project.Name) {
		return true
	}
	recorded, err := db.ProjectLeadAgent(ctx, project.ID)
	return err == nil && recorded.Session != "" && agentSessionID(pane.Agent, string(pane.AgentSession)) == recorded.Session
}

func (s *Service) recordedLeadIsLive(ctx context.Context, paneID string) bool {
	if s.Herdr == nil {
		return false
	}
	snapshot, err := s.Herdr.Snapshot(ctx)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(snapshot.Panes, func(pane herdr.Pane) bool { return pane.PaneID == paneID && hasLiveAgent(pane) })
}

func recoverableTask(task store.Task) bool {
	return task.State == store.StateActive && !task.Done()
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
	return s.waitLeadShellFor(ctx, paneID, 10*time.Second)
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
	if apiError, ok := errors.AsType[*herdr.Error](err); ok {
		return apiError.Code == "agent_not_found" || apiError.Code == "agent_not_ready" || apiError.Code == "not_found"
	}
	return cli.Is(err, "agent_missing", "herdr_not_found")
}
