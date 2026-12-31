package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/atomicfile"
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

// reportResumeCommands sets what Herdr types into a pane after a restart instead
// of its own resume, which has no Posse hooks: the Lead reopens through Posse and
// a Worker waits for recoverWorkers. Herdr before 0.9.2 ignores the command.
func (s *Service) reportResumeCommands(ctx context.Context, project store.Project, snapshot herdr.Snapshot) {
	for _, pane := range snapshot.Panes {
		if !strings.HasPrefix(pane.Label, "posse:"+project.Name+":") || !hasLiveAgent(pane) {
			continue
		}
		command := []string{"true"}
		if pane.Label == leadPaneLabel(project.Name) {
			command = []string{"posse", "up", "--reopened"}
		}
		_, _ = s.herdrCall(ctx, "pane.report_agent_session", map[string]any{"pane_id": pane.PaneID, "source": "posse", "agent": pane.Agent, "resume_argv": command})
	}
}

func oldHerdrWarnings(version string) []string {
	if !newerVersion(version, "v0.9.2") {
		return nil
	}
	return []string{"Herdr server " + version + " cannot keep Posse's resume commands, so a Herdr restart brings back a partial Lead. Update Herdr to 0.9.2 or newer (`herdr update --handoff` keeps running agents)."}
}

func partialLeadWarnings(home string, project store.Project) []string {
	if inLeadLaunch(home, project) {
		return nil
	}
	return []string{"This Lead is partial: it was resumed without Posse's launch setup (hooks, skills, launch settings). Tell the User to exit this agent, then run `posse up` in this pane."}
}

const cleanStopFile = "daemon-stopped"

func recoveryPath(home, project string) string {
	return filepath.Join(home, "projects", project, "recovered")
}

func holdsLeadPane(snapshot herdr.Snapshot, project store.Project) bool {
	_, found := herdr.FindPane(snapshot.Panes, snapshot.RecordedPane(project.LeadPaneID, project.LeadLabel, project.LeadServer), project.LeadLabel)
	return found
}

// recoverWorkers restores the Workers that ended with an earlier Herdr server,
// once per server. A server without the Lead pane, such as another Herdr
// session, does not hold the Project.
func (s *Service) recoverWorkers(ctx context.Context, db *store.DB, home string, project store.Project, cfg config.Config, snapshot herdr.Snapshot) error {
	project, err := db.ProjectByID(ctx, project.ID)
	if err != nil {
		return err
	}
	path := recoveryPath(home, project.Name)
	recorded, _ := os.ReadFile(path)
	server, boot, _ := strings.Cut(string(recorded), " ")
	if len(recorded) == 0 {
		server = project.LeadServer
	}
	current := snapshot.ServerStartedAt + " " + store.BootID()
	if snapshot.ServerStartedAt == "" || string(recorded) == current || project.IsDown() || !holdsLeadPane(snapshot, project) {
		return nil
	}
	if server != snapshot.ServerStartedAt || boot != "" && boot != store.BootID() {
		if err := s.restoreWorkers(ctx, db, home, project, cfg, snapshot, recoveryProgress{Server: current, Cause: restartCause(home, boot, snapshot.ServerStartedAt), Tasks: map[string]string{}}); err != nil {
			return err
		}
	}
	return os.WriteFile(path, []byte(current), 0o600)
}

// restartCause says what ended the Workers. The last daemon of the earlier boot
// recorded a clean stop unless the machine lost power or crashed.
func restartCause(home, boot, server string) string {
	if boot == "" || boot == store.BootID() {
		_, ticks, _ := strings.Cut(server, ":")
		return "Herdr restarted" + sinceBoot(ticks)
	}
	if stopped, _ := os.ReadFile(filepath.Join(home, cleanStopFile)); string(stopped) == boot {
		return "Machine restarted" + sinceBoot("0")
	}
	return "Machine lost power or crashed, and started again" + sinceBoot("0")
}

// sinceBoot formats a kernel start time, in ticks of 10 ms, as a wall clock time.
func sinceBoot(ticks string) string {
	stat, _ := os.ReadFile("/proc/stat")
	_, after, _ := strings.Cut(string(stat), "\nbtime ")
	line, _, _ := strings.Cut(after, "\n")
	booted, bootErr := strconv.ParseInt(line, 10, 64)
	offset, err := strconv.ParseInt(ticks, 10, 64)
	if bootErr != nil || err != nil {
		return ""
	}
	return " at " + time.Unix(booted+offset/100, 0).Format("15:04")
}

// recoveryProgress outlives a daemon that stops during a restore. Tasks holds
// the sentence of the Notice about each Task.
type recoveryProgress struct {
	Server, Cause string
	Tasks         map[string]string
}

func (s *Service) restoreWorkers(ctx context.Context, db *store.DB, home string, project store.Project, cfg config.Config, snapshot herdr.Snapshot, progress recoveryProgress) error {
	progressPath := recoveryPath(home, project.Name) + ".progress"
	var earlier recoveryProgress
	if data, _ := os.ReadFile(progressPath); json.Unmarshal(data, &earlier) == nil && earlier.Server == progress.Server {
		progress = earlier
	}
	record := func(id, outcome string) error {
		progress.Tasks[id] = outcome
		return atomicfile.Write(progressPath, []byte(marshalJSON(progress)), 0o600)
	}
	tasks, err := db.LiveTasks(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, candidate := range tasks {
		task, err := db.TaskByID(ctx, project.ID, candidate.ID)
		if err != nil {
			return err
		}
		id := taskIDString(task.Seq)
		runs, outcome := id+" is running again", progress.Tasks[id]
		if task.Declared == "fail" || !recoverableTask(task) || outcome != "" && outcome != runs {
			continue
		}
		// The daemon resumes an unfinished command by itself.
		if _, err := db.ActionByTask(ctx, task.ID); err == nil {
			continue
		}
		pane, found := findTaskPane(snapshot.Panes, task)
		if found && pane.WorkspaceID != project.HerdrWorkspaceID {
			s.placeWorkerWorkspace(ctx, db, home, project.ID, task.ID, project.HerdrWorkspaceID, pane.WorkspaceID)
		}
		running := task.AgentServerStartedAt == snapshot.ServerStartedAt && hasLiveAgent(pane) || task.AgentServerStartedAt == "" && paneAgentRunning(pane)
		if found && !running {
			// A new Herdr server lists its panes before it starts their shells.
			info, err := s.paneProcesses(ctx, pane.PaneID)
			for deadline := time.Now().Add(leadDetectWait); (err != nil || !store.ProcessAlive(info.ShellPID)) && ctx.Err() == nil && time.Now().Before(deadline); {
				time.Sleep(100 * time.Millisecond)
				info, err = s.paneProcesses(ctx, pane.PaneID)
			}
			// A live handoff keeps the processes, and Herdr detects their agents only later.
			running = err == nil && slices.ContainsFunc(info.ForegroundProcesses, func(process paneForegroundProcess) bool {
				return processRunsAgent(process.Name, info.ForegroundProcesses, process.PID, taskKind(cfg, task)) && processInTask(process.PID, home, project.Name, task)
			})
		}
		if found && running {
			unconfined, err := s.taskHarnessUnconfined(ctx, task, pane, cfg.Sandbox.Confine, taskKind(cfg, task))
			if err != nil && !missingPaneError(err) {
				if err := record(id, id+" could not be checked: "+truncate(err.Error(), 300)); err != nil {
					return err
				}
				continue
			}
			if err == nil && !unconfined {
				continue
			}
		}
		if err := record(id, runs); err != nil {
			return err
		}
		if _, err := s.relaunchTaskAttempt(ctx, db, home, project, cfg, task, "", true, 0, 0); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := record(id, id+" did not start: "+truncate(err.Error(), 300)+". Run `posse relaunch "+id+"`"); err != nil {
				return err
			}
			// The old Worker may have recorded no exit. This row gives the Task its
			// failure reason; it is settled because the recovery Notice names the Task.
			if current, currentErr := db.TaskByID(ctx, project.ID, task.ID); currentErr == nil && !s.paneHasAgentAuthority(ctx, current.PaneID) {
				_, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_exited", Summary: task.Title + ": Worker exited", DataJSON: fmt.Sprintf(`{"task_launches":%d}`, current.Launches), CreatedAt: time.Now().UnixMilli()})
				if err := errors.Join(err, db.SettleExitNotices(ctx, task.ID)); err != nil {
					return err
				}
			}
		}
	}
	summary := []string{progress.Cause}
	for _, task := range tasks {
		if outcome := progress.Tasks[taskIDString(task.Seq)]; outcome != "" {
			summary = append(summary, outcome)
		}
	}
	if len(summary) == 1 {
		return nil
	}
	_, err = db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "recovery", Summary: strings.Join(summary, ". ") + ".", DataJSON: marshalJSON(map[string]any{"server_started_at": snapshot.ServerStartedAt, "tasks": progress.Tasks})})
	return err
}
