package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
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
// pane, so a restore brings back that Lead rather than lead.kind.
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
		if len(pane.AgentSession) > 0 && string(pane.AgentSession) != "null" {
			var reported struct {
				Agent string `json:"agent"`
			}
			if json.Unmarshal(pane.AgentSession, &reported) == nil && reported.Agent != "" && sessionref.NormalizeKind(reported.Agent) != kind {
				return db.SetProjectLeadAgent(ctx, project.ID, store.LeadAgent{Kind: kind})
			}
		}
		session := agentSessionID(kind, string(pane.AgentSession))
		return db.ObserveProjectLeadAgent(ctx, project.ID, store.LeadAgent{Kind: kind, Session: session})
	}
	return nil
}

func claudeLeadSessionExists(root, session string) bool {
	if session == "" {
		return false
	}
	configDir := os.Getenv("CLAUDE_CONFIG_DIR")
	if configDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return false
		}
		configDir = filepath.Join(home, ".claude")
	}
	project, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	dir := filepath.Join(configDir, "projects", strings.ReplaceAll(filepath.Clean(project), string(filepath.Separator), "-"))
	path := filepath.Join(dir, session+".jsonl")
	if filepath.IsAbs(session) {
		path = filepath.Clean(session)
	}
	rel, err := filepath.Rel(dir, path)
	info, statErr := os.Stat(path)
	return err == nil && statErr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && info.Mode().IsRegular()
}

// restoreLeadAgent picks the kind and session for a restored Lead: the
// recorded Lead when its kind is still configured, else lead.kind.
func (s *Service) restoreLeadAgent(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) (string, string, error) {
	recorded, err := db.ProjectLeadAgent(ctx, project.ID)
	if err != nil {
		return "", "", err
	}
	if _, ok := cfg.Kinds[recorded.Kind]; ok {
		if recorded.Kind == "claude" && !claudeLeadSessionExists(project.Root, recorded.Session) {
			return recorded.Kind, "", nil
		}
		return recorded.Kind, recorded.Session, nil
	}
	return s.currentLeadKind(ctx, project, cfg, cfg.Lead.Kind), "", nil
}

// withResume adds the kind's resume arguments for session. A Codex opening
// prompt stays the last positional argument.
func (launch leadLaunch) withResume(kind config.Kind, session string) leadLaunch {
	if session == "" || len(kind.ResumeArgs) == 0 {
		return launch
	}
	resume := make([]string, 0, len(kind.ResumeArgs))
	for _, arg := range kind.ResumeArgs {
		resume = append(resume, strings.ReplaceAll(arg, "{session}", session))
	}
	args := append([]string{}, launch.Args...)
	if launch.OpeningPromptArg && len(args) > 0 {
		last := args[len(args)-1]
		args = append(append(args[:len(args)-1], resume...), last)
	} else {
		args = append(args, resume...)
	}
	launch.Args = args
	return launch
}

// restoreAll is `posse up --all`: it brings back the Lead, Workers and watch
// of every Project that is not down, or only of those up.projects lists.
func (s *Service) restoreAll(ctx *axi.Context) error {
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	actor := s.configCaller(ctx.Context, db)
	if actor.role == "worker" {
		return cli.Fail("lead_only", "posse up --all cannot run from a Worker pane", "Run `posse up --all` from a User or Lead shell")
	}
	if s.Herdr == nil {
		return cli.Fail("herdr_unavailable", "").WithRetry(true)
	}
	if err := s.Herdr.CheckProtocol(ctx.Context); err != nil {
		return herdrError(err)
	}
	cfg, err := config.Load(home, "")
	if err != nil {
		return configError(err)
	}
	warnConfig(ctx, cfg)
	projects, err := db.Projects(ctx.Context)
	if err != nil {
		return err
	}
	restored := []any{}
	failed := []any{}
	down := []any{}
	parked := []any{}
	skipped := []any{}
	help := []any{}
	inLeadPane := 0
	for _, project := range projects {
		if cfg.Up.Projects != nil && !slices.Contains(cfg.Up.Projects, project.Name) {
			skipped = append(skipped, project.Name)
			continue
		}
		if project.IsDown() {
			down = append(down, project.Name)
			continue
		}
		if project.IsParked() {
			parked = append(parked, map[string]any{"project": project.Name, "reason": projectParkReason()})
			continue
		}
		if project.HerdrWorkspaceID == "" && project.LeadPaneID == "" {
			continue // Never started; `posse up` in its folder starts it.
		}
		err := s.restoreProject(ctx.Context, db, home, project)
		// Herdr cannot start an agent in the pane running this command;
		// `posse up` there replaces the shell with the Lead instead.
		if cli.Is(err, "agent_pane_busy") && actor.role == "lead" && actor.projectID == project.ID && actor.paneID == project.LeadPaneID {
			failed = append(failed, map[string]any{"project": project.Name, "error": "posse up --all runs in the Lead pane " + project.LeadPaneID + ", so Herdr cannot start the Lead there"})
			help = append(help, "Run `posse up` in the Lead pane of "+project.Name+" to start its Lead, or run `posse up --all` from another pane")
			inLeadPane++
			continue
		}
		if err != nil {
			failed = append(failed, map[string]any{"project": project.Name, "error": err.Error()})
			continue
		}
		restored = append(restored, map[string]any{"project": project.Name})
	}
	state := "restored"
	if len(failed) > 0 {
		state = "partial"
	}
	if len(failed) > inLeadPane {
		help = append(help, "Fix the failed Projects and run `posse up --all` again")
	}
	if len(down) > 0 {
		help = append(help, "Run `posse up` in a down Project's folder to start it")
	}
	if len(parked) > 0 {
		help = append(help, "Run `posse up` in a parked Project's folder to resume it")
	}
	if len(skipped) > 0 {
		help = append(help, "Run `posse up` in a skipped Project's folder to restore it, or add it to up.projects")
	}
	result := axi.Object{{Key: "restored", Value: restored}, {Key: "failed_projects", Value: failed}}
	if len(down) > 0 {
		result = append(result, axi.Field{Key: "down_projects", Value: down})
	}
	if len(parked) > 0 {
		result = append(result, axi.Field{Key: "parked_projects", Value: parked})
	}
	if len(skipped) > 0 {
		result = append(result, axi.Field{Key: "skipped_projects", Value: skipped})
	}
	result = append(result, axi.Field{Key: "state", Value: state})
	if len(help) > 0 {
		result = append(result, axi.Field{Key: "help", Value: help})
	}
	return ctx.Print(result)
}

func (s *Service) restoreProject(ctx context.Context, db *store.DB, home string, project store.Project) error {
	project, err := db.ProjectByID(ctx, project.ID)
	if err != nil {
		return err
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	if err := refuseForeignLeadForProject(snapshot, project, os.Getenv("HERDR_PANE_ID")); err != nil {
		return err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	if !leadAgentStarted(project, snapshot) {
		project, err = s.ensureRecoveryWorkspace(ctx, db, project, snapshot)
		if err != nil {
			return err
		}
		if err := s.restartLead(ctx, db, home, project, cfg, snapshot); err != nil {
			return fmt.Errorf("restore Lead: %w", err)
		}
	}
	return s.restoreWorkers(ctx, db, home, project, cfg, snapshot)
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
		if found && paneAgentRunning(pane) && (task.AgentServerStartedAt == snapshot.ServerStartedAt || task.AgentServerStartedAt == "") {
			continue
		}
		if _, err := s.relaunchTaskAttempt(ctx, db, home, project, cfg, task, "", true, 0); err != nil {
			failures = errors.Join(failures, fmt.Errorf("restore %s: %w", taskIDString(task.Seq), err))
			continue
		}
		restored = append(restored, taskDisplayName(task))
	}
	if len(restored) > 0 {
		_, err = db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "recovery", Summary: "Restored Workers: " + strings.Join(restored, ", "), DataJSON: marshalJSON(map[string]any{"server_started_at": snapshot.ServerStartedAt, "tasks": restored})})
	}
	return errors.Join(failures, err)
}
