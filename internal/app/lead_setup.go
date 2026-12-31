package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/sessionref"
	"github.com/thanhbinh1905/posse/internal/store"
)

const (
	leadSetupEnv = "POSSE_LEAD_SETUP"
	takeoverHelp = "Ask the User, then run `posse up --instructions --replace --quote \"<User's words>\"`"
	// A setup that waits for recoveryWait holds the Lead lock for longer than this;
	// the waiting one then reports blocked and can run again.
	leadLockWait     = 15 * time.Second
	leadDetectWait   = 10 * time.Second
	recoveryWait     = time.Minute
	repositoryBudget = 10 * time.Second
)

// leadSetup is what `posse up` hands to the agent it opens: the pane, the time,
// the pane of the Lead that a typed `posse up --replace` may replace once, and
// the name of a new Project the User accepted but `posse up` could not save.
type leadSetup struct {
	PaneID    string
	StartedAt int64
	Replaces  string
	Register  string
}

func (setup leadSetup) String() string {
	return setup.PaneID + "," + strconv.FormatInt(setup.StartedAt, 10) + "," + setup.Replaces + "," + setup.Register
}

func leadSetupFromEnv() leadSetup {
	parts := strings.SplitN(os.Getenv(leadSetupEnv), ",", 4)
	if len(parts) != 4 || parts[0] == "" || parts[0] != os.Getenv("HERDR_PANE_ID") {
		return leadSetup{}
	}
	startedAt, _ := strconv.ParseInt(parts[1], 10, 64)
	return leadSetup{PaneID: parts[0], StartedAt: startedAt, Replaces: parts[2], Register: parts[3]}
}

// setUpLead is `posse up --instructions`: it makes the calling agent the Lead,
// or says why it is not. Running it again has the same result.
func (s *Service) setUpLead(ctx *axi.Context, parsed upArgs) error {
	setup := leadSetupFromEnv()
	if parsed.Replace && parsed.Quote == "" && setup.Replaces == "" {
		return takeoverRefused()
	}
	db, home, err := s.openDB()
	if err != nil {
		if _, explained := errors.AsType[*axi.Error](err); !explained && !store.IsBusy(err) {
			err = cli.Fail("store_error", "cannot open "+filepath.Join(home, "posse.db")+": "+err.Error())
		}
		return printLeadBlocked(ctx, err)
	}
	defer db.Close()
	project, err := s.setupProject(ctx.Context, db, setup)
	if err != nil {
		return blockedUnlessRefused(ctx, err)
	}
	if os.Getenv("HERDR_PANE_ID") == "" {
		if err := s.requireLead(ctx.Context, db, project); err != nil {
			return err
		}
		return s.printLeadInstructions(ctx, db, home, project, leadReport{})
	}
	if os.Getenv(workerHomeEnv) != "" || cwdInsideSandbox(ctx.Context, db) {
		return cli.Fail("lead_only", "a Worker cannot set up a Lead", "Use `posse signal` from a Worker pane")
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return printLeadBlocked(ctx, configError(err))
	}
	outcome, err := s.bindLead(ctx, db, home, project, setup, parsed)
	if err != nil {
		return blockedUnlessRefused(ctx, err)
	}
	if outcome.lead.PaneID != "" {
		// The running Lead needs the daemon too; its next setup reports a failure.
		_ = s.startDaemon(ctx.Context, db)
		return printLeadObserver(ctx, project, outcome.lead)
	}
	unreachable, err := s.checkRepositories(ctx, db, home, outcome.project, cfg)
	outcome.report.unreachable = unreachable
	outcome.report.add("check the repositories", err)
	return s.printLeadInstructions(ctx, db, home, outcome.project, outcome.report)
}

func takeoverRefused() error {
	return cli.Fail("user_only", "taking over from the running Lead needs the User's words", takeoverHelp)
}

// takeoverApproval returns the User's approval to replace the Lead in pane
// replaced. A typed `posse up --replace` approves that Lead only, and only once.
func takeoverApproval(ctx context.Context, db *store.DB, project store.Project, setup leadSetup, parsed upArgs, replaced string) (store.Takeover, error) {
	if parsed.Quote != "" {
		return store.Takeover{ReplacedPane: replaced, Quote: parsed.Quote, Approval: store.ApprovalUserWords}, nil
	}
	if setup.Replaces != replaced {
		return store.Takeover{}, takeoverRefused()
	}
	used, err := db.TypedTakeoverUsed(ctx, project.ID, replaced, setup.StartedAt)
	if err != nil {
		return store.Takeover{}, err
	}
	if used {
		return store.Takeover{}, takeoverRefused()
	}
	return store.Takeover{ReplacedPane: replaced, Quote: "posse up --replace", Approval: store.ApprovalTypedCommand}, nil
}

func (s *Service) setupProject(ctx context.Context, db *store.DB, setup leadSetup) (store.Project, error) {
	project, err := s.projectForCWD(ctx, db)
	if !cli.Is(err, "project_not_found") {
		return project, err
	}
	if setup.Register == "" {
		if setup.PaneID != "" {
			err = cli.Fail("project_not_found", "this folder is not registered as a Project", "Ask the User to end this agent and run `posse up` in this folder again; it asks whether to register the folder")
		}
		return project, err
	}
	dir, err := currentDir()
	if err != nil {
		return store.Project{}, err
	}
	detected, err := detectProject(ctx, dir)
	if err != nil {
		return store.Project{}, err
	}
	detected.Name = setup.Register
	return registerDetected(ctx, db, detected)
}

type leadReport struct {
	unreachable []any
	problems    []any
}

func (report *leadReport) add(step string, err error) {
	if err != nil {
		row := map[string]any{"step": step, "cause": err.Error()}
		if structured, ok := errors.AsType[*axi.Error](err); ok && len(structured.Help) > 0 {
			row["next"] = structured.Help[0]
		}
		report.problems = append(report.problems, row)
	}
}

type leadOutcome struct {
	project store.Project
	lead    herdr.Pane
	report  leadReport
}

func (s *Service) bindLead(ctx *axi.Context, db *store.DB, home string, project store.Project, setup leadSetup, parsed upArgs) (leadOutcome, error) {
	paneID := s.callerPane(ctx.Context)
	lock, err := acquireLeadLock(ctx.Context, home, project.Name)
	if errors.Is(err, store.ErrBusy) {
		if snapshot, err := s.snapshot(ctx.Context); err == nil && !parsed.Replace {
			if other, running := liveLead(snapshot, project, paneID); running {
				return leadOutcome{lead: other}, nil
			}
		}
		return leadOutcome{}, cli.Fail("lead_starting", "another agent is setting up the Lead of Project "+project.Name).WithRetry(true)
	}
	if err != nil {
		return leadOutcome{}, err
	}
	defer lock.Close()
	if project, err = db.ProjectByID(ctx.Context, project.ID); err != nil {
		return leadOutcome{}, err
	}
	pane, snapshot, err := s.leadCandidate(ctx.Context, db, project, setup, paneID)
	if err != nil {
		return leadOutcome{}, err
	}
	var takeover store.Takeover
	if other, running := liveLead(snapshot, project, paneID); running {
		if !parsed.Replace {
			// The record follows the running Lead when Herdr gave it a new pane
			// id, so a reused id never leaves this agent with the Lead's rights.
			if project.LeadPaneID != other.PaneID {
				err = db.BindLead(ctx.Context, project, store.LeadBinding{WorkspaceID: other.WorkspaceID, PaneID: other.PaneID, Label: leadPaneLabel(project.Name)})
			}
			return leadOutcome{lead: other}, err
		}
		if takeover, err = takeoverApproval(ctx.Context, db, project, setup, parsed, other.PaneID); err != nil {
			return leadOutcome{}, err
		}
		if err := s.stopLeadAgent(ctx.Context, other.PaneID, other.Agent); err != nil {
			return leadOutcome{}, err
		}
	} else if parsed.Replace && project.LeadPaneID != "" && project.LeadPaneID != paneID {
		// A setup that died after it stopped the old Lead left the approval
		// unrecorded. Nothing runs now, so a refusal only means nothing to record.
		takeover, err = takeoverApproval(ctx.Context, db, project, setup, parsed, project.LeadPaneID)
		if err != nil && !cli.Is(err, "user_only") {
			return leadOutcome{}, err
		}
	}
	bound := project.LeadPaneID == paneID && project.HerdrWorkspaceID == pane.WorkspaceID && project.LeadLabel == leadPaneLabel(project.Name) && !project.IsDown() && !project.IsParked()
	if !bound {
		kind := sessionref.NormalizeKind(pane.Agent)
		if err := db.BindLead(ctx.Context, project, store.LeadBinding{
			WorkspaceID: pane.WorkspaceID, PaneID: paneID, Label: leadPaneLabel(project.Name),
			Agent: store.LeadAgent{Kind: kind, Session: agentSessionID(kind, string(pane.AgentSession))}, Takeover: takeover,
		}); err != nil {
			return leadOutcome{}, err
		}
		if project, err = db.ProjectByID(ctx.Context, project.ID); err != nil {
			return leadOutcome{}, err
		}
	}
	outcome := leadOutcome{project: project}
	outcome.report.add("name the Lead pane", s.labelLead(ctx.Context, db, project, pane, snapshot))
	outcome.report.add("start the Posse daemon", s.startDaemon(ctx.Context, db))
	if !bound && !systemdUserManagerReachable(ctx.Context) {
		_, _ = fmt.Fprintln(ctx.ErrOut, taskScopeDegradedNotice)
	}
	if snapshot.ServerStartedAt != "" {
		awaitRecovery(ctx.Context, db, home, project, snapshot.ServerStartedAt)
		outcome.report.add("record the Herdr server", os.WriteFile(lock.Name(), []byte(snapshot.ServerStartedAt), 0o600))
	}
	return outcome, nil
}

// leadCandidate checks that the caller is an agent that may hold the Lead: one
// `posse up` opened, or the Lead that Herdr reopened, possibly in a new pane id.
func (s *Service) leadCandidate(ctx context.Context, db *store.DB, project store.Project, setup leadSetup, paneID string) (herdr.Pane, herdr.Snapshot, error) {
	openLead := "Ask the User to run `posse up` in the Project folder from a Herdr shell pane"
	if project.IsDown() && setup.StartedAt <= project.DownAt {
		return herdr.Pane{}, herdr.Snapshot{}, cli.Fail("lead_missing", "the User stopped Project "+project.Name+" with `posse down`", openLead)
	}
	if project.IsParked() && setup.PaneID == "" {
		return herdr.Pane{}, herdr.Snapshot{}, cli.Fail("lead_missing", "Project "+project.Name+" is parked", openLead)
	}
	deadline := time.Now().Add(leadDetectWait)
	for {
		snapshot, err := s.snapshot(ctx)
		if err != nil {
			return herdr.Pane{}, herdr.Snapshot{}, err
		}
		if err := refuseWorkerPaneCaller(snapshot, paneID); err != nil {
			return herdr.Pane{}, snapshot, err
		}
		var pane herdr.Pane
		for _, candidate := range snapshot.Panes {
			if candidate.PaneID == paneID {
				pane = candidate
			}
		}
		if pane.PaneID == "" {
			return pane, snapshot, cli.Fail("herdr_unavailable", "Herdr does not show this pane", "Run `posse up` from an active Herdr shell pane")
		}
		reopened := isLeadPane(ctx, db, project, pane) || isRecordedLeadPane(snapshot, project, pane)
		workspaceID := pane.WorkspaceID
		if reopened {
			// The User may move a running Lead next to another Project's Lead.
			workspaceID = ""
		}
		if err := refuseForeignLeadWorkspace(snapshot, project, paneID, workspaceID); err != nil {
			return pane, snapshot, err
		}
		if _, running := liveLead(snapshot, project, paneID); setup.PaneID == "" && !reopened && !running {
			return pane, snapshot, cli.Fail("lead_only", "`posse up` did not open this agent, so it cannot become the Lead", openLead)
		}
		// Other setups see a Lead only through its detected agent, so an
		// undetected one must not bind yet.
		if hasLiveAgent(pane) {
			return pane, snapshot, nil
		}
		if time.Now().After(deadline) {
			return pane, snapshot, cli.Fail("agent_missing", "Herdr does not detect an agent in pane "+paneID, "Run `posse up --instructions` from inside the agent")
		}
		select {
		case <-ctx.Done():
			return pane, snapshot, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// labelLead shows the binding in Herdr. The pane label also lets a later setup
// find this Lead after a Herdr restart changed its pane id.
func (s *Service) labelLead(ctx context.Context, db *store.DB, project store.Project, lead herdr.Pane, snapshot herdr.Snapshot) error {
	label := leadPaneLabel(project.Name)
	for _, pane := range snapshot.Panes {
		if pane.Label == label && pane.PaneID != lead.PaneID {
			if _, err := s.herdrCall(ctx, "pane.rename", map[string]any{"pane_id": pane.PaneID, "label": ""}); err != nil {
				return err
			}
			if _, err := s.herdrCall(ctx, "pane.report_metadata", map[string]any{"pane_id": pane.PaneID, "source": "posse", "clear_title": true, "clear_display_agent": true}); err != nil {
				return err
			}
		}
	}
	for _, call := range []struct {
		method string
		params map[string]any
	}{
		{"pane.rename", map[string]any{"pane_id": lead.PaneID, "label": label}},
		{"workspace.rename", map[string]any{"workspace_id": lead.WorkspaceID, "label": leadWorkspaceLabel(project)}},
		{"pane.report_metadata", leadDisplayMetadata(project, lead.PaneID, lead.Agent, "")},
		{"agent.rename", map[string]any{"target": lead.PaneID, "name": leadAgentName(project.Name, project.LeadLaunches)}},
	} {
		if _, err := s.herdrCall(ctx, call.method, call.params); err != nil {
			return err
		}
	}
	s.relabelProjectTabs(ctx, db, project)
	return s.regenerateProjects(ctx, db)
}

// awaitRecovery lets the daemon finish restoring the Workers, so that the
// instructions show them as they are and the Lead does not relaunch them too.
func awaitRecovery(ctx context.Context, db *store.DB, home string, project store.Project, server string) {
	deadline := time.Now().Add(recoveryWait)
	for time.Now().Before(deadline) && ctx.Err() == nil && daemon.Running(home) > 0 {
		recovered, _ := os.ReadFile(recoveryPath(home, project.Name))
		tasks, err := db.LiveTasks(ctx, project.ID)
		if strings.HasPrefix(string(recovered), server+" ") || err != nil || len(tasks) == 0 {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// checkRepositories asks every git server at once whether it answers. Starting
// a Task fetches for itself, so an unreachable server is only reported here.
func (s *Service) checkRepositories(ctx *axi.Context, db *store.DB, home string, project store.Project, cfg config.Config) ([]any, error) {
	targets, err := projectTargets(ctx.Context, db, project)
	if err != nil {
		return nil, err
	}
	causes, warnings := make([]error, len(targets)), make([]bytes.Buffer, len(targets))
	var group sync.WaitGroup
	for index, target := range targets {
		if originHost(ctx.Context, target.Root) == "" {
			continue
		}
		group.Go(func() {
			probe, cancel := context.WithTimeout(ctx.Context, repositoryBudget)
			defer cancel()
			_, causes[index] = gitOutput(probe, target.Root, "ls-remote", "origin", "HEAD")
			if probe.Err() != nil {
				causes[index] = fmt.Errorf("no answer within %s", repositoryBudget)
			}
			if causes[index] == nil {
				quiet := *ctx
				quiet.ErrOut = &warnings[index]
				warnUnprotectedBranch(&quiet, home, project, cfg, target, len(targets))
			}
		})
	}
	group.Wait()
	unreachable := []any{}
	for index, target := range targets {
		_, _ = warnings[index].WriteTo(ctx.ErrOut)
		if causes[index] != nil {
			unreachable = append(unreachable, map[string]any{"repo": target.Name, "cause": truncate(causes[index].Error(), 300)})
		}
	}
	return unreachable, nil
}

func (s *Service) printLeadInstructions(ctx *axi.Context, db *store.DB, home string, project store.Project, report leadReport) error {
	cfg, err := s.prepareProjectObservation(store.WithDeferrableWrites(ctx.Context), db, project)
	err = deferObservationContention(ctx, err, "Project observations were deferred; showing the last recorded state.")
	if err != nil {
		return err
	}
	kind := s.currentLeadKind(ctx.Context, project, cfg, cfg.Lead.Kind)
	gaps, err := s.readiness(ctx.Context, db, project, cfg)
	if err != nil {
		return err
	}
	instructions, err := renderLeadInstructions(home, project, cfg, kind)
	if err != nil {
		return err
	}
	pending, err := leadPending(ctx.Context, db, home, project)
	if err != nil {
		return err
	}
	help := []any{"Continue the Lead conversation with the User. For code changes, write a Brief and use `posse start`."}
	if project.IsDirectory() {
		help = []any{"Continue the Lead conversation with the User. This Directory Project supports exploration and planning only."}
	}
	result := axi.Object{
		{Key: "state", Value: "lead"},
		{Key: "capabilities", Value: projectCapabilities(project.Kind)},
		{Key: "instructions", Value: instructions},
		{Key: "pending", Value: pending},
	}
	for _, layer := range []store.Project{{}, project} {
		budget, err := noteLayerBudget(home, layer, cfg)
		if err != nil {
			return err
		}
		help = append(help, budget.shortenSteps()...)
	}
	warnings := partialLeadWarnings(home, project)
	if snapshot, err := s.snapshot(ctx.Context); err == nil {
		warnings = append(warnings, oldHerdrWarnings(snapshot.Version)...)
	}
	if len(warnings) > 0 {
		result = append(result, axi.Field{Key: "warnings", Value: warnings})
		help = append(help, "Tell the User each warning")
	}
	if len(report.unreachable) > 0 {
		result = append(result, axi.Field{Key: "unreachable", Value: report.unreachable})
		help = append(help, "Tell the User: \"I'm the Lead. I can't reach the git server of <repo>, so new Tasks there will wait.\" Everything else works")
	}
	if len(report.problems) > 0 {
		result = append(result, axi.Field{Key: "problems", Value: report.problems})
		help = append(help, "Tell the User about each problem, fix its cause, then run `posse up --instructions` again")
	}
	return ctx.Print(withReadiness(append(result, axi.Field{Key: "help", Value: help}), gaps))
}

func printLeadObserver(ctx *axi.Context, project store.Project, lead herdr.Pane) error {
	return ctx.Print(axi.Object{
		{Key: "state", Value: "observer"},
		{Key: "project", Value: project.Name},
		{Key: "lead", Value: map[string]any{"pane": lead.PaneID, "agent": lead.Agent, "status": lead.AgentStatus}},
		{Key: "help", Value: []any{
			"You are not the Lead and must not follow the Lead instructions: you can read with `posse status` and `posse status <task>`, and Posse refuses every change",
			"Tell the User: \"This Project already has a Lead in pane " + lead.PaneID + ". I can show you the status. Do you want me to take over?\"",
			"Only after the User says yes, run `posse up --instructions --replace --quote \"<User's words>\"`; it stops that Lead and makes you the Lead",
			"If that Lead ends by itself, run `posse up --instructions` again",
		}},
	})
}

// blockedUnlessRefused separates a refusal, which running the setup again
// cannot change, from a failure that leaves this agent blocked.
func blockedUnlessRefused(ctx *axi.Context, err error) error {
	if cli.Is(err, "usage", "user_only", "lead_only", "lead_missing", "lead_workspace_conflict", "project_not_found") {
		return err
	}
	return printLeadBlocked(ctx, err)
}

func printLeadBlocked(ctx *axi.Context, err error) error {
	var help []any
	if structured, ok := errors.AsType[*axi.Error](err); ok {
		for _, line := range structured.Help {
			help = append(help, line)
		}
	}
	if store.IsBusy(err) || cli.Is(err, "store_busy") {
		help = []any{"Another process holds the Posse database; wait for it to finish or ask the User to stop it"}
	}
	return ctx.Print(axi.Object{
		{Key: "state", Value: "blocked"},
		{Key: "cause", Value: err.Error()},
		{Key: "help", Value: append(help,
			"You are not the Lead yet and must not follow the Lead instructions. Tell the User this cause and its next step in plain words",
			"Then run the same command again; it makes you the Lead once the cause is gone")},
	})
}
