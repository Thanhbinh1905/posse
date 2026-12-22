package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type projectSummary struct {
	Name        string              `json:"name"`
	Mode        string              `json:"mode"`
	Autonomy    string              `json:"autonomy"`
	Lead        string              `json:"lead"`
	Watch       string              `json:"watch"`
	OpenTasks   int                 `json:"open_tasks"`
	Tasks       []activeTaskSummary `json:"tasks,omitempty"`
	OpenNotices int                 `json:"open_notices"`
	Error       string              `json:"error,omitempty"`
	Reason      string              `json:"reason,omitempty"`
}

func (s *Service) leadStatus(ctx context.Context, project store.Project) string {
	if project.IsParked() {
		return "parked"
	}
	if project.IsDown() {
		return "down"
	}
	if s.Herdr == nil || (project.LeadPaneID == "" && project.LeadLabel == "") {
		return project.Status
	}
	snapshot, err := s.Herdr.Snapshot(ctx)
	if err != nil {
		return project.Status
	}
	for _, pane := range snapshot.Panes {
		if (project.LeadPaneID != "" && pane.PaneID == project.LeadPaneID) || (project.LeadLabel != "" && pane.Label == project.LeadLabel) {
			if pane.AgentStatus != "" {
				return pane.AgentStatus
			}
			if pane.Agent == "" {
				return "idle"
			}
			return "unknown"
		}
	}
	return "missing"
}

type activeTaskSummary struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	State         string `json:"state"`
	Declared      string `json:"declared,omitempty"`
	Agent         string `json:"agent,omitempty"`
	AgentMismatch string `json:"agent_mismatch,omitempty"`
}

type taskSummary struct {
	ID                    string   `json:"id"`
	Type                  string   `json:"type"`
	State                 string   `json:"state"`
	Declared              string   `json:"declared,omitempty"`
	CloseReason           string   `json:"close_reason,omitempty"`
	DoneRefused           string   `json:"done_refused,omitempty"`
	Agent                 string   `json:"agent,omitempty"`
	AgentMismatch         string   `json:"agent_mismatch,omitempty"`
	Title                 string   `json:"title"`
	Name                  string   `json:"name"`
	PRState               string   `json:"pr_state,omitempty"`
	PRURL                 string   `json:"pr_url,omitempty"`
	WorkerWorkspaceLayout string   `json:"worker_workspace_layout,omitempty"`
	Profile               string   `json:"profile,omitempty"`
	Harness               string   `json:"harness"`
	Model                 string   `json:"model"`
	Branch                string   `json:"branch,omitempty"`
	Reason                string   `json:"reason,omitempty"`
	Decisions             []int64  `json:"decisions,omitempty"`
	Issues                []string `json:"issues,omitempty"`
	Refs                  []string `json:"refs,omitempty"`
	CreatedAt             string   `json:"created_at,omitempty"`
	Age                   string   `json:"age,omitempty"`
	After                 []string `json:"after,omitempty"`
	WaitReason            string   `json:"wait_reason,omitempty"`
	Ticket                string   `json:"ticket,omitempty"`
	CI                    string   `json:"ci,omitempty"`
	Intent                string   `json:"intent,omitempty"`
	LastSignal            string   `json:"last_signal,omitempty"`
}

type noticeSummary struct {
	ID      int64  `json:"id"`
	Task    string `json:"task"`
	Name    string `json:"name,omitempty"`
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
}

func (s *Service) adapterDashboard(ctx *axi.Context, args []string) error {
	if len(args) != 0 {
		return axi.Usage("posse _adapter dashboard accepts no arguments")
	}
	return s.home(ctx, []string{"--full"})
}

func (s *Service) home(ctx *axi.Context, args []string) error {
	if len(args) > 1 || len(args) == 1 && args[0] != "--full" {
		return axi.Usage("posse accepts only --full", "Run `posse --help` to list commands")
	}
	full := len(args) == 1 && args[0] == "--full"
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if dir, dirErr := currentDir(); dirErr == nil {
		project, found, err := registeredProjectFor(ctx.Context, db, dir)
		if err != nil {
			return err
		}
		if found {
			return s.printProjectHome(ctx, db, project, full)
		}
	}
	projects, err := db.Projects(ctx.Context)
	if err != nil {
		return err
	}
	var summaries []projectSummary
	for _, project := range projects {
		projectName := project.Name
		cfg, err := s.prepareProject(store.WithDeferrableWrites(ctx.Context), db, project)
		err = deferObservationContention(ctx, err, "Project observations were deferred; showing the last recorded state.")
		if err != nil {
			summaries = append(summaries, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
			continue
		}
		project, err = db.ProjectByID(ctx.Context, project.ID)
		if err != nil {
			summaries = append(summaries, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
			continue
		}
		tasks, err := db.OpenTasks(ctx.Context, project.ID)
		if err != nil {
			summaries = append(summaries, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
			continue
		}
		notices, err := db.Notices(ctx.Context, project.ID, true)
		if err != nil {
			summaries = append(summaries, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
			continue
		}
		summary := summarizeProject(ctx.Context, project, cfg, tasks, len(notices), s.leadStatus(ctx.Context, project))
		home, homeErr := s.homePath()
		if homeErr == nil {
			summary.Watch = watchSummary(home, project)
		}
		summaries = append(summaries, summary)
	}
	update, _ := s.availableUpdate(ctx.Context, db, nil)
	if len(summaries) == 0 {
		return ctx.Print(addUpdateHelp(axi.Object{
			{Key: "projects", Value: []any{}},
			{Key: "state", Value: "No Projects registered"},
			{Key: "help", Value: []any{"Run `posse up` inside a Herdr pane to register the first Project"}},
		}, update))
	}
	return ctx.Print(addUpdateHelp(axi.Object{
		{Key: "projects", Value: summaries},
		{Key: "help", Value: []any{"Run `posse up` inside a Project to start its Lead", "Run `posse status --all` to see each Project's Tasks"}},
	}, update))
}

func (s *Service) printProjectHome(ctx *axi.Context, db *store.DB, project store.Project, full bool) error {
	cfg, err := s.prepareProject(store.WithDeferrableWrites(ctx.Context), db, project)
	err = deferObservationContention(ctx, err, "Project observations were deferred; showing the last recorded state.")
	if err != nil {
		return err
	}
	project, err = db.ProjectByID(ctx.Context, project.ID)
	if err != nil {
		return err
	}
	tasks, err := db.OpenTasks(ctx.Context, project.ID)
	if err != nil {
		return err
	}
	openNotices, err := db.Notices(ctx.Context, project.ID, true)
	if err != nil {
		return err
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	decisions, err := pendingDecisionsByTask(ctx.Context, db, project.ID)
	if err != nil {
		return err
	}
	now := time.Now()
	idleSlots, err := idleSlotReasons(ctx.Context, db, project.ID, cfg, now)
	if err != nil {
		return err
	}
	taskRows := make([]taskSummary, 0, len(tasks))
	needsYou := make([]taskSummary, 0)
	var workerSnapshot *herdr.Snapshot
	if s.Herdr != nil {
		if snapshot, snapshotErr := s.snapshot(ctx.Context); snapshotErr == nil {
			workerSnapshot = &snapshot
		}
	}
	for _, task := range tasks {
		row := taskSummary{ID: taskIDString(task.Seq), Type: task.Type, State: string(task.State), Declared: task.Declared, CloseReason: task.CloseReason, DoneRefused: task.DoneRefused, Title: task.Title, Name: taskDisplayName(task)}
		row.Agent = task.AgentStatus
		if workerSnapshot != nil && task.State == store.StateActive {
			if pane, found := findTaskPane(workerSnapshot.Panes, task); found && isLegacyWorkerWorkspace(*workerSnapshot, project, task, pane) {
				row.WorkerWorkspaceLayout = "legacy-worktree-open"
			}
		}
		if task.PRURL != "" {
			_, row.PRState, err = pullRequestDisplay(ctx.Context, db, task)
			if err != nil {
				return err
			}
		}
		if full {
			if err := addTaskDetails(ctx.Context, db, home, project, cfg, task, now, &row); err != nil {
				return err
			}
		}
		if taskWaitsOnUser(task, decisions, idleSlots) {
			row.Reason, err = taskFailureReason(ctx.Context, db, task)
			if err != nil {
				return err
			}
			if idle, ok := idleSlots[task.ID]; ok {
				row.Reason = idle
			}
			row.Decisions = decisions[task.ID]
			needsYou = append(needsYou, row)
		} else {
			taskRows = append(taskRows, row)
		}
	}
	noticeRows := make([]noticeSummary, 0, len(openNotices))
	for _, notice := range openNotices {
		noticeRows = append(noticeRows, noticeSummary{ID: notice.ID, Task: noticeTaskID(ctx.Context, db, project.ID, notice.TaskID), Name: noticeTaskName(ctx.Context, db, project.ID, notice.TaskID), Kind: notice.Kind, Summary: notice.Summary})
	}
	help := homeHelp(project, tasks, openNotices)
	result := axi.Object{
		{Key: "project", Value: summarizeHomeProject(ctx.Context, project, cfg, s.leadStatus(ctx.Context, project))},
		{Key: "watch", Value: watchRow(home, project)},
	}
	if project.Kind == store.ProjectKindWorkspace {
		targets, err := projectTargets(ctx.Context, db, project)
		if err != nil {
			return err
		}
		names := make([]any, 0, len(targets))
		for _, target := range targets {
			names = append(names, target.Name)
		}
		result = append(result, axi.Field{Key: "repos", Value: names})
	}
	if full {
		used, err := db.ActiveWorkerCount(ctx.Context, project.ID)
		if err != nil {
			return err
		}
		result = append(result, axi.Field{Key: "pool", Value: axi.Row{{Key: "used", Value: used}, {Key: "max", Value: cfg.Defaults.MaxWorkers}}})
	}
	result = append(result, axi.Field{Key: "notices", Value: noticeRows}, axi.Field{Key: "tasks", Value: taskRows}, axi.Field{Key: "needs_you", Value: needsYou})
	if !ctx.JSON && !full {
		active := make([]activeTaskSummary, 0, len(tasks))
		attention := make([]taskSummary, 0)
		for _, task := range tasks {
			if taskWaitsOnUser(task, decisions, idleSlots) {
				reason, reasonErr := taskFailureReason(ctx.Context, db, task)
				if reasonErr != nil {
					return reasonErr
				}
				if idle, ok := idleSlots[task.ID]; ok {
					reason = idle
				}
				row := taskSummary{ID: taskIDString(task.Seq), Name: taskDisplayName(task), State: string(task.State), Declared: task.Declared, Reason: reason, Decisions: decisions[task.ID]}
				row.Agent = task.AgentStatus
				attention = append(attention, row)
			} else {
				row := activeTaskSummary{ID: taskIDString(task.Seq), Name: taskDisplayName(task), State: string(task.State), Declared: task.Declared}
				row.Agent = task.AgentStatus
				active = append(active, row)
			}
		}
		pending, _, _, err := db.UnclaimedInbox(ctx.Context, project.ID)
		if err != nil {
			return err
		}
		result = axi.Object{{Key: "project", Value: project.Name}, {Key: "watch", Value: watchRow(home, project)}, {Key: "tasks", Value: active}, {Key: "needs_you", Value: attention}, {Key: "undelivered_notices", Value: pending}, {Key: "next_action", Value: help[0]}}
	}
	if project.IsParked() {
		result = append(result, axi.Field{Key: "project_state", Value: "parked"}, axi.Field{Key: "reason", Value: projectParkReason()})
	}
	update, _ := s.availableUpdate(ctx.Context, db, &project)
	gaps, err := s.readiness(ctx.Context, db, project, cfg)
	if err != nil {
		return err
	}
	result = withReadiness(result, gaps)
	if ctx.JSON || full {
		result = append(result, axi.Field{Key: "help", Value: help})
		return ctx.Print(addUpdateHelp(result, update))
	}
	if update != nil {
		return ctx.Print(addUpdateHelp(result, update))
	}
	return ctx.PrintWithoutHelp(result)
}

func summarizeHomeProject(ctx context.Context, project store.Project, cfg config.Config, leadStatus string) axi.Row {
	autonomy := cfg.Autonomy
	if autonomy.Review == "" {
		autonomy.Review = "ask"
	}
	if autonomy.Merge == "" {
		autonomy.Merge = "ask"
	}
	if leadStatus == "" {
		leadStatus = "missing"
	}
	row := axi.Row{
		{Key: "name", Value: project.Name},
		{Key: "mode", Value: projectMergeMode(ctx, project, cfg)},
		{Key: "autonomy", Value: "review=" + autonomy.Review + " merge=" + autonomy.Merge},
		{Key: "lead", Value: leadStatus},
	}
	if project.IsParked() {
		row = append(row, axi.Field{Key: "reason", Value: projectParkReason()})
	}
	return row
}

func homeHelp(project store.Project, tasks []store.Task, notices []store.Notice) []any {
	var show, merge, recovery, report string
	for _, task := range tasks {
		if show == "" && task.Declared == "ask" {
			show = taskCLIName(task)
		}
		if recovery == "" && taskNeedsUser(task) {
			recovery = taskCLIName(task)
		}
		if merge == "" && task.Type == "change" && task.Done() {
			merge = taskCLIName(task)
		}
		if report == "" && reportedTask(task) {
			report = taskCLIName(task)
		}
	}
	if show == "" {
		show = recovery
	}
	if show == "" && len(tasks) > 0 {
		show = taskCLIName(tasks[0])
	}
	help := []any{}
	if show != "" {
		if show == recovery {
			help = append(help, "Run `posse relaunch "+recovery+"`, or close it with `posse close "+recovery+" --discard`")
		} else {
			help = append(help, "Run `posse status "+show+"` to inspect this Task")
		}
	} else if project.IsDirectory() {
		help = append(help, "This Directory Project admits no Tasks")
	} else {
		help = append(help, "Run `posse start - --name <short> < brief.md` to delegate a Task")
	}
	if report != "" {
		help = append(help, "Run `posse close "+report+"` to finish this reported Research or Review Task")
	}
	if merge != "" {
		help = append(help, "Run `posse merge "+merge+"` to Merge this completed Change Task")
	} else {
		help = append(help, "Run `posse status` to inspect Worker progress")
	}
	if len(notices) > 0 {
		help = append(help, "Run `posse inbox` to read new Notices")
	} else if project.IsDirectory() {
		help = append(help, "Directory Projects support exploration and planning only")
	}
	return help
}

func summarizeProject(ctx context.Context, project store.Project, cfg config.Config, tasks []store.Task, noticeCount int, leadStatus string) projectSummary {
	autonomy := cfg.Autonomy
	if autonomy.Review == "" {
		autonomy.Review = "ask"
	}
	if autonomy.Merge == "" {
		autonomy.Merge = "ask"
	}
	lead := leadStatus
	if lead == "" {
		lead = "missing"
	}
	rows := make([]activeTaskSummary, 0, len(tasks))
	for _, task := range tasks {
		row := activeTaskSummary{ID: project.Name + "/" + taskIDString(task.Seq), Name: taskDisplayName(task), State: string(task.State), Declared: task.Declared}
		row.Agent = task.AgentStatus
		rows = append(rows, row)
	}
	summary := projectSummary{Name: project.Name, Mode: projectMergeMode(ctx, project, cfg), Autonomy: "review=" + autonomy.Review + " merge=" + autonomy.Merge, Lead: lead, OpenTasks: len(tasks), Tasks: rows, OpenNotices: noticeCount}
	if project.IsParked() {
		summary.Reason = projectParkReason()
	}
	return summary
}

func (s *Service) projectStatus(ctx *axi.Context, parsed parsedArgs) error {
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if parsed.Bool("all") {
		projects, err := db.Projects(ctx.Context)
		if err != nil {
			return err
		}
		var rows []projectSummary
		for _, project := range projects {
			projectName := project.Name
			cfg, err := s.prepareProject(store.WithDeferrableWrites(ctx.Context), db, project)
			err = deferObservationContention(ctx, err, "Project observations were deferred; showing the last recorded state.")
			if err != nil {
				rows = append(rows, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
				continue
			}
			project, err = db.ProjectByID(ctx.Context, project.ID)
			if err != nil {
				rows = append(rows, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
				continue
			}
			tasks, err := db.OpenTasks(ctx.Context, project.ID)
			if err != nil {
				rows = append(rows, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
				continue
			}
			notices, err := db.Notices(ctx.Context, project.ID, true)
			if err != nil {
				rows = append(rows, projectSummary{Name: projectName, Lead: "error", Error: err.Error()})
				continue
			}
			rows = append(rows, summarizeProject(ctx.Context, project, cfg, tasks, len(notices), s.leadStatus(ctx.Context, project)))
		}
		if len(rows) == 0 {
			return ctx.Print(axi.Object{{Key: "projects", Value: []any{}}, {Key: "state", Value: "No Projects registered"}, {Key: "help", Value: []any{"Run `posse up` inside a Herdr pane to register the first Project"}}})
		}
		return ctx.Print(axi.Object{{Key: "projects", Value: rows}, {Key: "help", Value: []any{"Run `posse up` inside a Project to start its Lead", "Run `posse status` to inspect Project Tasks"}}})
	}
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	cfg, err := s.prepareProject(store.WithDeferrableWrites(ctx.Context), db, project)
	if err = deferObservationContention(ctx, err, "Some Task observations were deferred; showing their last recorded state."); err != nil {
		return err
	}
	tasks, err := db.OpenTasks(ctx.Context, project.ID)
	if err != nil {
		return err
	}
	rows := make([]taskSummary, 0, len(tasks))
	var herdrSnapshot *herdr.Snapshot
	if s.Herdr != nil {
		if snapshot, snapshotErr := s.snapshot(ctx.Context); snapshotErr == nil {
			herdrSnapshot = &snapshot
		}
	}
	for _, task := range tasks {
		row := taskSummary{ID: taskIDString(task.Seq), Type: task.Type, State: string(task.State), Declared: task.Declared, CloseReason: task.CloseReason, DoneRefused: task.DoneRefused, Title: task.Title, Name: taskDisplayName(task), Profile: task.Profile, Harness: task.Harness, Model: task.Model}
		row.Agent = task.AgentStatus
		if herdrSnapshot != nil && task.State == store.StateActive {
			if pane, found := findTaskPane(herdrSnapshot.Panes, task); found && isLegacyWorkerWorkspace(*herdrSnapshot, project, task, pane) {
				row.WorkerWorkspaceLayout = "legacy-worktree-open"
			}
		}
		if task.State == store.StateActive && (task.Declared == "" || task.Declared == "fail") {
			row.Reason, err = taskFailureReason(ctx.Context, db, task)
			if err != nil {
				return err
			}
		} else if task.State == store.StateQueued {
			row.Reason, err = queuedTaskWaitReason(ctx.Context, db, project, task, cfg)
			if err != nil {
				return err
			}
		}
		if task.PRURL != "" {
			_, row.PRState, err = pullRequestDisplay(ctx.Context, db, task)
			if err != nil {
				return err
			}
		}
		if parsed.Bool("full") {
			row.Issues, row.Refs, err = taskIssueReferences(home, project, task)
			if err != nil {
				return err
			}
			if task.Branch != store.TaskBranchName(task.Seq) {
				row.Branch = task.Branch
			}
		}
		rows = append(rows, row)
	}
	pending, err := db.PendingDecisions(ctx.Context, project.ID)
	if err != nil {
		return err
	}
	decisions := make([]any, 0, len(pending))
	for _, d := range pending {
		decisions = append(decisions, decisionOutput(ctx.Context, db, project.ID, d))
	}
	result := axi.Object{{Key: "project", Value: project.Name}, {Key: "tasks", Value: rows}, {Key: "decisions", Value: decisions}}
	help := "Run `posse start - --name <short> < brief.md` to delegate a Task"
	if len(rows) == 0 {
		result = append(result, axi.Field{Key: "state", Value: "0 open Tasks"})
	} else {
		help = "Run `posse status " + taskCLIName(tasks[0]) + "` to inspect a Task"
	}
	return ctx.Print(append(result, axi.Field{Key: "help", Value: []any{help}}))
}

func (s *Service) writeTaskFile(ctx *axi.Context, taskName, path string) error {
	db, _, workerReadOnly, err := s.openInspectionDB(ctx.Context)
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if !workerReadOnly {
		if err := s.requireLead(ctx.Context, db, project); err != nil {
			return err
		}
	}
	task, err := s.currentTask(ctx.Context, db, project, taskName)
	if err != nil {
		return err
	}
	if workerReadOnly {
		worker, err := s.workerTask(ctx.Context, db)
		if err != nil {
			return err
		}
		if worker.ID != task.ID {
			return axi.Usage("a Worker may inspect only its own status")
		}
	}
	files, err := db.TaskFiles(ctx.Context, task.ID)
	if err != nil {
		return err
	}
	contents, ok := files[path]
	if !ok {
		paths := make([]string, 0, len(files))
		for name := range files {
			paths = append(paths, name)
		}
		sort.Strings(paths)
		return cli.Fail("task_file_not_found", fmt.Sprintf("saved file %q is not listed for %s", path, taskIDString(task.Seq)), "Listed files: "+strings.Join(paths, ", "))
	}
	if file, ok := ctx.Out.(*os.File); ok && isatty.IsTerminal(file.Fd()) && (!utf8.Valid(contents) || bytes.IndexByte(contents, 0) >= 0) {
		return cli.Fail("binary_file_terminal", fmt.Sprintf("saved file %q is binary", path), "Redirect the output to a file instead of writing it to a terminal")
	}
	_, err = io.Copy(ctx.Out, bytes.NewReader(contents))
	return err
}

func queuedTaskWaitReason(ctx context.Context, db *store.DB, project store.Project, task store.Task, cfg config.Config) (string, error) {
	plan, err := task.AdmittedBrief()
	if err != nil {
		return "", admittedPlanFailure(err)
	}
	if plan != nil && len(plan.Dependencies) > 0 {
		unmet, err := db.UnmetTaskDependencies(ctx, project.ID, plan.Dependencies)
		if err != nil {
			return "", err
		}
		if len(unmet) > 0 {
			return "waiting for " + strings.Join(unmet, ", "), nil
		}
	}
	if plan != nil {
		command := agentCLIName(task.Harness)
		if _, err := lookPathOutsidePrivateHomes(command, filepath.Dir(db.Path)); err != nil {
			return fmt.Sprintf("waiting for required harness unavailable: %s is not installed on the recorded User shell PATH or service PATH", command), nil
		}
	}
	var conflict string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT summary FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_extract(data_json,'$.once_key')='branch_conflict' LIMIT 1),'')`, task.ID).Scan(&conflict); err != nil {
		return "", err
	}
	if conflict != "" {
		return "waiting for " + conflict, nil
	}
	active, err := db.ActiveWorkerCount(ctx, project.ID)
	if err != nil {
		return "", err
	}
	if active >= cfg.Defaults.MaxWorkers {
		return fmt.Sprintf("waiting for a Worker slot: %d in use (max_workers=%d)", active, cfg.Defaults.MaxWorkers), nil
	}
	retry, err := db.LaunchRetry(ctx, task.ID)
	if err != nil {
		return "", err
	}
	if retry.Failures > 0 {
		return fmt.Sprintf("waiting to retry; failed starts: %d; next try at %s; last error: %s", retry.Failures, retry.At.Format(time.TimeOnly), retry.Cause), nil
	}
	return "waiting for admission: " + strconv.Itoa(cfg.Defaults.MaxWorkers-active) + " of " + strconv.Itoa(cfg.Defaults.MaxWorkers) + " Worker slots are free", nil
}

func addTaskDetails(ctx context.Context, db *store.DB, home string, project store.Project, cfg config.Config, task store.Task, now time.Time, row *taskSummary) error {
	row.Profile = task.Profile
	if task.CreatedAt > 0 {
		created := time.UnixMilli(task.CreatedAt)
		row.CreatedAt = created.UTC().Format(time.RFC3339)
		row.Age = now.Sub(created).Round(time.Second).String()
	}
	if task.State == store.StateQueued {
		reason, err := queuedTaskWaitReason(ctx, db, project, task, cfg)
		if err != nil {
			return err
		}
		row.WaitReason = reason
	}
	brief, err := readTaskBrief(home, project, task)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if err == nil {
		for _, dependency := range brief.After {
			row.After = append(row.After, dependency.TaskID+":"+dependency.Milestone)
		}
		if brief.Ticket != nil {
			row.Ticket = brief.Ticket.String()
		}
		row.Intent = briefSection(brief.Body, "Intent")
	}
	if task.PRURL != "" {
		row.PRURL = task.PRURL
		observation, err := db.LatestPRObservation(ctx, task.ID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			row.CI = "pending"
		case err != nil:
			return err
		default:
			row.CI = strings.ToLower(decodeChecks(observation.Checks).State)
		}
	}
	signals, err := db.TaskSignals(ctx, task.ID, 1)
	if err != nil {
		return err
	}
	if len(signals) == 1 {
		row.LastSignal = signals[0].Verb + ": " + signals[0].Note
	}
	return nil
}

func briefSection(body, heading string) string {
	var section []string
	inside := false
	for _, line := range strings.Split(body, "\n") {
		if title, found := strings.CutPrefix(line, "## "); found {
			inside = strings.TrimSpace(title) == heading
			continue
		}
		if inside {
			section = append(section, line)
		}
	}
	return strings.TrimSpace(strings.Join(section, "\n"))
}

func (s *Service) taskStatus(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("status", args, map[string]flagSpec{"all": {boolean: true}, "file": {}, "full": {boolean: true}})
	if err != nil {
		return err
	}
	_, fileRequested := parsed.Flags["file"]
	if len(parsed.Positionals) == 0 {
		if fileRequested {
			return axi.Usage("status --file requires a Task id")
		}
		return s.projectStatus(ctx, parsed)
	}
	if len(parsed.Positionals) != 1 || parsed.Bool("all") {
		return axi.Usage("status accepts one Task id or --all", "Run `posse status` to list Tasks")
	}
	if fileRequested {
		if parsed.Flags["file"] == "" {
			return axi.Usage("status --file requires a saved file path")
		}
		return s.writeTaskFile(ctx, parsed.Positionals[0], parsed.Flags["file"])
	}
	db, home, workerReadOnly, err := s.openInspectionDB(ctx.Context)
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if !workerReadOnly {
		if err := s.requireLead(ctx.Context, db, project); err != nil {
			return err
		}
	}
	task, err := s.currentTask(ctx.Context, db, project, parsed.Positionals[0])
	if err != nil {
		return err
	}
	loadConfig := config.Load
	if workerReadOnly {
		loadConfig = config.LoadReadOnly
	}
	cfg, err := loadConfig(home, project.Name)
	if err != nil {
		return configError(err)
	}
	var preparationErr error
	if !workerReadOnly && project.Kind == store.ProjectKindWorkspace {
		_, preparationErr = s.prepareProjectObservation(store.WithDeferrableWrites(ctx.Context), db, project)
	} else if !workerReadOnly {
		_, preparationErr = s.prepareTaskProjectInspection(store.WithDeferrableWrites(ctx.Context), db, project, task.ID)
	}
	if err := deferObservationContention(ctx, preparationErr, "Project observations were deferred; showing the last recorded state."); err != nil {
		return err
	}
	if !workerReadOnly {
		if task, err = s.currentTask(ctx.Context, db, project, parsed.Positionals[0]); err != nil {
			return err
		}
	}
	id := taskIDString(task.Seq)
	view := map[string]any{"id": id, "type": task.Type, "state": string(task.State), "title": task.Title, "name": taskDisplayName(task), "profile": task.Profile, "harness": task.Harness, "model": task.Model}
	for key, value := range map[string]string{"declared": task.Declared, "close_reason": task.CloseReason, "done_refused": task.DoneRefused} {
		if value != "" {
			view[key] = value
		}
	}
	view["agent"] = task.AgentStatus
	if task.AgentStatus == "" {
		view["events"] = "partial"
	}
	plan, err := task.AdmittedPlan()
	if err != nil {
		return admittedPlanFailure(err)
	}
	projectMergeAuthority := cfg.Autonomy.Merge
	if projectMergeAuthority == "" {
		projectMergeAuthority = "ask"
	}
	effectiveMergeAuthority := "ask"
	if cfg.Autonomy.Merge == "auto" {
		effectiveMergeAuthority = "auto"
	}
	if effectiveMergeAuthority != projectMergeAuthority {
		view["merge_authority"] = map[string]string{"value": effectiveMergeAuthority, "source": currentConfigSource}
	}
	view["admission"] = "legacy"
	if plan != nil {
		view["admission"] = "admitted"
		view["execution_mode"] = plan.Execution.Mode
		if task.State == store.StateQueued {
			waitReason, err := queuedTaskWaitReason(ctx.Context, db, project, task, cfg)
			if err != nil {
				return err
			}
			view["wait_reason"] = waitReason
		}
		view["plan"] = plan
		if !ctx.JSON {
			readable, err := planWithTextInputs(plan)
			if err != nil {
				return err
			}
			view["plan"] = readable
		}
	}
	if taskNeedsUser(task) {
		reason, err := taskFailureReason(ctx.Context, db, task)
		if err != nil {
			return err
		}
		if reason != "" {
			view["reason"] = reason
		}
	}
	if task.Type == "research" {
		view["report_digest"] = task.ReportDigest
		if task.ReportKind != "" {
			view["report_kind"] = task.ReportKind
		}
	}
	if task.Type != "change" {
		files, err := db.TaskFiles(ctx.Context, task.ID)
		if err != nil {
			return err
		}
		if report, ok := files["report.md"]; ok {
			view["report"] = string(report)
		} else {
			reportPath := filepath.Join(home, "projects", project.Name, "tasks", id, "report.md")
			if report, err := os.ReadFile(reportPath); err == nil {
				view["report"] = string(report)
			} else if !os.IsNotExist(err) {
				return err
			}
		}
	}
	if task.Type == "review" {
		if verdict, err := db.ReviewVerdict(ctx.Context, task.ID); err == nil {
			current := false
			if verdicts, verdictsErr := db.ReviewVerdictsFor(ctx.Context, task.ReviewsTaskID); verdictsErr == nil {
				for _, newer := range verdicts {
					if newer.Verdict != store.ReviewInconclusive {
						current = newer.TaskID == verdict.TaskID
						break
					}
				}
			}
			view["review_verdict"] = reviewVerdictView(verdict, current)
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	if err := taskSkillUseView(ctx.Context, db, home, project, task, view); err != nil {
		return err
	}
	issues, refs, err := taskIssueReferences(home, project, task)
	if err != nil {
		return err
	}
	if len(issues) > 0 {
		view["issues"] = issues
	}
	if len(refs) > 0 {
		view["refs"] = refs
	}
	if task.Type != "change" {
		home, err := s.homePath()
		if err != nil {
			return err
		}
		attachments, err := reportAttachments(ctx.Context, db, home, project, task)
		if err != nil {
			return err
		}
		view["attachments"] = attachments
	}
	if task.PRURL != "" {
		pr, _, err := pullRequestDisplay(ctx.Context, db, task)
		if err != nil {
			return err
		}
		view["pr"] = pr
	}
	bypasses, err := db.UsedGreenhouseBypasses(ctx.Context, task.ID)
	if err != nil {
		return err
	}
	if len(bypasses) > 0 {
		rows := make([]any, 0, len(bypasses))
		for _, d := range bypasses {
			rows = append(rows, axi.Object{{Key: "decision", Value: d.ID}, {Key: "why", Value: d.Question}, {Key: "user_quote", Value: d.UserQuote}})
		}
		view["greenhouse_bypass"] = rows
	}
	if project.Kind == store.ProjectKindWorkspace {
		repos, err := db.TaskRepos(ctx.Context, task.ID)
		if err != nil {
			return err
		}
		rows := make([]any, 0, len(repos))
		for _, repo := range repos {
			row := axi.Object{{Key: "repo", Value: repo.Repo}, {Key: "mode", Value: repo.MergeMode}, {Key: "state", Value: repo.State}, {Key: "pr_url", Value: repo.PRURL}, {Key: "pr_state", Value: ""}, {Key: "gated_sha", Value: repo.GatedSHA}, {Key: "pr_head", Value: ""}, {Key: "target_branch", Value: repo.TargetBranch}}
			if repo.PRURL != "" {
				if observation, err := db.LatestMemberPRObservation(ctx.Context, task.ID, repo.Repo); err == nil {
					row[4].Value = observation.State
					if observation.PRURL == repo.PRURL {
						row[6].Value = observation.HeadSHA
						if observation.State == "MERGED" {
							row = append(row, axi.Field{Key: "merged_into", Value: observation.MergedInto})
						}
					}
				} else if !store.IsNotFound(err) {
					return err
				}
			}
			rows = append(rows, row)
		}
		view["repos"] = rows
	}
	commandName := taskCLIName(task)
	help := []any{"Run `posse inbox` to read new Notices"}
	undeliveredMessages, err := db.UndeliveredTaskMessages(ctx.Context, task.ID)
	if err != nil {
		return err
	}
	if len(undeliveredMessages) > 0 {
		rows := make([]any, 0, len(undeliveredMessages))
		hasQueuedMessages := false
		hasUndeliverableMessages := false
		hasHistoricalMessages := false
		queuedAt := currentTime()
		for _, message := range undeliveredMessages {
			row := map[string]any{"id": message.ID, "status": message.Status, "instruction": message.Body}
			if message.Status == "queued" {
				age := time.Duration(max(int64(0), queuedAt-message.CreatedAt)) * time.Millisecond
				row["queued_for"] = age.Round(time.Second).String()
			}
			hasQueuedMessages = hasQueuedMessages || message.Status == "queued"
			hasUndeliverableMessages = hasUndeliverableMessages || message.Status == "undeliverable"
			hasHistoricalMessages = hasHistoricalMessages || message.Status == "undeliverable" || message.Status == "withdrawn"
			if message.Status == "undeliverable" || message.Status == "withdrawn" {
				row["history"] = true
				row["blocks_sends"] = false
			}
			rows = append(rows, row)
		}
		view["undelivered_messages"] = rows
		switch {
		case taskNeedsUser(task):
			help = append(help, "Relaunch with `posse relaunch "+commandName+"`; the relaunched Worker receives each undeliverable instruction in its relaunch prompt")
		case task.State == store.StateClosed || task.Merged() || reportedTask(task):
			help = append(help, "Create a new Change Task, then resend each undeliverable instruction with `posse send <task> <message>`")
		default:
			if hasUndeliverableMessages {
				help = append(help, "Undeliverable instructions are not retried automatically; resend each with `posse send "+commandName+" <message>`")
			}
			if hasQueuedMessages {
				help = append(help, "Queued instructions will be delivered when the Worker is ready and unfocused")
			}
		}
		if hasHistoricalMessages {
			help = append(help, "Undeliverable and withdrawn messages are history, not pending deliveries; they do not block new sends when this Task accepts instructions")
		}
	}
	if task.Type == "change" && task.Done() && !task.Merged() {
		noChange := false
		if project.Kind == store.ProjectKindRepo {
			work, err := s.unmergedWork(ctx.Context, project, task)
			if err != nil {
				return err
			}
			noChange = work == ""
		}
		if noChange {
			help = append(help, "Run `posse close "+commandName+"` to finish this Task; it has no change to deliver")
		} else {
			help = append(help, "Run `posse merge "+commandName+"` to record the merge head and check delivery readiness")
		}
	}
	if reportedTask(task) {
		help = append(help, "Run `posse close "+commandName+"` to finish this reported Research or Review Task")
	}
	if task.State == store.StateClosed && task.CloseReason == string(store.ClosedDiscarded) {
		files, err := db.TaskFiles(ctx.Context, task.ID)
		if err != nil {
			return err
		}
		if command := discardRecoveryCommand(task, project, files); command != "" {
			help = append(help, "Restore discarded work with `"+command+"`")
		}
	}
	if task.Declared == "ask" {
		help = append(help, "Run `posse send "+commandName+" <message>` to answer or steer this Worker")
	}
	uncertainMessages, err := db.UncertainTaskMessages(ctx.Context, project.ID, task.ID, currentTime()-deliveryClaimTimeout.Milliseconds())
	if err != nil {
		return err
	}
	if len(uncertainMessages) > 0 {
		rows := make([]any, 0, len(uncertainMessages))
		for _, message := range uncertainMessages {
			rows = append(rows, map[string]any{
				"id": message.ID, "status": "uncertain", "instruction": message.Body,
				"help": "Inspect `posse status " + commandName + "`; send a replacement only if the instruction is absent",
			})
		}
		view["uncertain_messages"] = rows
		help = append(help, "Inspect uncertain instructions with `posse status "+commandName+"`; send a replacement only if the instruction is absent")
	}
	signals, err := db.TaskSignals(ctx.Context, task.ID, 5)
	if err != nil {
		return err
	}
	view["signals"] = taskSignalRows(task, signals)
	view["profile"] = task.Profile
	view["launches"] = task.Launches
	launchIdentities, err := db.TaskLaunchIdentities(ctx.Context, task.ID)
	if err != nil {
		return err
	}
	view["launch_identities"] = identityViews(launchIdentities)
	view["launch_identity_history_known"] = launchHistoryComplete(task, launchIdentities)
	view["dispatch_rule"] = task.DispatchRule
	view["delivery"] = task.MergeMode
	if task.Type == "change" && project.Kind == store.ProjectKindRepo {
		view["target_branch"] = taskTargetBranch(project, task)
	}
	if task.Branch != "" && task.Branch != store.TaskBranchName(task.Seq) {
		view["branch"] = task.Branch
	}
	if task.BaseRef != "" && task.BaseRef != store.TaskBranchName(task.Seq) {
		view["base_ref"] = task.BaseRef
	}
	view["worktree_path"] = task.WorktreePath
	view["herdr_workspace_id"] = task.HerdrWorkspaceID
	view["pane_id"] = task.PaneID
	view["pr_url"] = task.PRURL
	view["help"] = help
	if err := ctx.Print(view); err != nil {
		return err
	}
	if workerReadOnly {
		for _, message := range undeliveredMessages {
			if message.Status == "queued" {
				if _, err := db.ExecContext(ctx.Context, `UPDATE messages SET status='delivered', delivered_at=? WHERE id=? AND status='queued'`, currentTime(), message.ID); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func noticeTaskID(ctx context.Context, db *store.DB, projectID, id int64) string {
	if id == 0 {
		return ""
	}
	task, err := db.TaskByID(ctx, projectID, id)
	if err != nil {
		return ""
	}
	return taskIDString(task.Seq)
}

func noticeTaskName(ctx context.Context, db *store.DB, projectID, id int64) string {
	if id == 0 {
		return ""
	}
	task, err := db.TaskByID(ctx, projectID, id)
	if err != nil {
		return ""
	}
	return taskDisplayName(task)
}

// planWithTextInputs renders each frozen input as text so `status <task>` is
// readable; input bytes that are not valid UTF-8 stay base64 under bytes_base64.
func planWithTextInputs(plan *store.Plan) (any, error) {
	encoded, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	view, err := axi.ParseOrderedJSON(bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	root, ok := view.(axi.Object)
	if !ok {
		return view, nil
	}
	for _, field := range root {
		inputs, ok := field.Value.([]any)
		if field.Key != "inputs" || !ok {
			continue
		}
		for _, item := range inputs {
			input, ok := item.(axi.Object)
			if !ok {
				continue
			}
			for index, entry := range input {
				if entry.Key != "bytes" {
					continue
				}
				encoded, _ := entry.Value.(string)
				raw, err := base64.StdEncoding.DecodeString(encoded)
				if err != nil {
					continue
				}
				if utf8.Valid(raw) {
					input[index] = axi.Field{Key: "text", Value: string(raw)}
				} else {
					input[index] = axi.Field{Key: "bytes_base64", Value: encoded}
				}
			}
		}
	}
	return root, nil
}

func taskNeedsUser(task store.Task) bool {
	return task.State == store.StateActive && (task.Declared == "fail" || task.Declared == "" && task.AgentAbsentSince != 0)
}

// taskWaitsOnUser reports whether needs_you lists the Task: it failed, was
// lost, asked a question, has a pending Decision, or holds a Pool slot idle
// while another Task waits for one.
func taskWaitsOnUser(task store.Task, decisions map[int64][]int64, idleSlots map[int64]string) bool {
	_, idle := idleSlots[task.ID]
	return taskNeedsUser(task) || task.Declared == "ask" || len(decisions[task.ID]) > 0 || idle
}

// idleSlotReasons maps each Task that holds a Pool slot with nothing pending,
// past defaults.stall_after, to the reason needs_you shows for it.
func idleSlotReasons(ctx context.Context, db *store.DB, projectID int64, cfg config.Config, now time.Time) (map[int64]string, error) {
	idleFor := duration(cfg.Defaults.StallAfter)
	if idleFor <= 0 {
		return nil, nil
	}
	idle, waiting, err := db.IdleSlotTasks(ctx, projectID, idleFor, now)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(waiting))
	for i, task := range waiting {
		names[i] = taskIDString(task.Seq)
	}
	reasons := make(map[int64]string, len(idle))
	for _, task := range idle {
		reasons[task.ID] = "Holds a Pool slot with nothing pending while " + strings.Join(names, ", ") + " wait for a slot"
	}
	return reasons, nil
}

// pendingDecisionsByTask maps each Task ID to its pending Decision IDs.
func pendingDecisionsByTask(ctx context.Context, db *store.DB, projectID int64) (map[int64][]int64, error) {
	decisions, err := db.PendingDecisions(ctx, projectID)
	if err != nil {
		return nil, err
	}
	byTask := map[int64][]int64{}
	for _, decision := range decisions {
		byTask[decision.TaskID] = append(byTask[decision.TaskID], decision.ID)
	}
	return byTask, nil
}

func taskFailureReason(ctx context.Context, db *store.DB, task store.Task) (string, error) {
	var reason string
	query, arg := `SELECT COALESCE(json_extract(data_json,'$.note'),'') FROM events WHERE task_id=? AND kind=? ORDER BY id DESC LIMIT 1`, any(task.Declared)
	if task.Declared == "" {
		query, arg = `SELECT summary FROM inbox WHERE task_id=? AND kind=? AND created_at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=inbox.task_id AND kind IN ('launch','relaunch')),0) ORDER BY id DESC LIMIT 1`, "task_exited"
	}
	err := db.QueryRowContext(ctx, query, task.ID, arg).Scan(&reason)
	if err != nil && err != sql.ErrNoRows {
		return "", err
	}
	return reason, nil
}

func taskSignalRows(task store.Task, signals []store.Signal) []any {
	rows := make([]any, 0, len(signals))
	for _, signal := range signals {
		rows = append(rows, map[string]any{"id": signal.ID, "task_id": taskIDString(task.Seq), "verb": signal.Verb, "note": signal.Note, "data_json": signal.DataJSON, "at": signal.At})
	}
	return rows
}

func taskDisplayName(task store.Task) string {
	if task.ShortName != "" && !taskIDNamePattern.MatchString(task.ShortName) {
		return task.ShortName
	}
	return task.Title
}

func taskCLIName(task store.Task) string { return taskIDString(task.Seq) }

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit] + "..."
}

func currentTime() int64 { return time.Now().UnixMilli() }

func writeFile(path string, contents []byte) error {
	return atomicfile.Write(path, contents, 0o600)
}

func oneOfString(value string, items ...string) bool {
	for _, item := range items {
		if value == item {
			return true
		}
	}
	return false
}
