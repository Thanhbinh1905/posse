package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

type upArgs struct {
	Name        string
	Kind        string
	Replace     bool
	Yes         bool
	Setup       bool
	Reopened    bool
	Quote       string
	Positionals []string
}

func parseUpArgs(args []string) (upArgs, error) {
	result := upArgs{}
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if arg == "--" {
			result.Positionals = append(result.Positionals, args[index+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "--") {
			result.Positionals = append(result.Positionals, arg)
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		switch name {
		case "name", "quote":
			if !hasValue {
				if index+1 >= len(args) || strings.HasPrefix(args[index+1], "--") {
					return upArgs{}, axi.Usage("--" + name + " requires a value")
				}
				index++
				value = args[index]
			}
			if name == "quote" {
				result.Quote = value
			} else {
				result.Name = value
			}
		case "replace":
			if hasValue {
				return upArgs{}, axi.Usage("--replace does not take a value")
			}
			result.Replace = true
		case "yes":
			if hasValue {
				return upArgs{}, axi.Usage("--yes does not take a value")
			}
			result.Yes = true
		case "reopened":
			result.Reopened = true
		case "instructions":
			if hasValue {
				return upArgs{}, axi.Usage("--instructions does not take a value")
			}
			result.Setup = true
		default:
			if name == "" {
				return upArgs{}, axi.Usage("up requires an agent kind flag such as --claude")
			}
			if hasValue {
				return upArgs{}, axi.Usage("agent kind flags do not take values")
			}
			if result.Kind != "" {
				return upArgs{}, axi.Usage("up accepts at most one kind flag")
			}
			result.Kind = name
		}
	}
	if result.Setup && (result.Kind != "" || result.Name != "" || result.Yes) {
		return upArgs{}, axi.Usage("up --instructions takes only --replace --quote \"<User's words>\"")
	}
	result.Quote = strings.TrimSpace(result.Quote)
	if result.Quote != "" && !result.Replace {
		return upArgs{}, axi.Usage("--quote needs --replace")
	}
	return result, nil
}

// leadPending is what a restarted Lead must pick up: pending Decision IDs,
// needs-decision Tasks, the unacked Notice count and the drafts folder.
func leadPending(ctx context.Context, db *store.DB, home string, project store.Project) (axi.Object, error) {
	decisions, err := db.PendingDecisions(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	decisionIDs := make([]int64, 0, len(decisions))
	for _, decision := range decisions {
		decisionIDs = append(decisionIDs, decision.ID)
	}
	tasks, err := db.Tasks(ctx, project.ID, false)
	if err != nil {
		return nil, err
	}
	waiting := []string{}
	for _, task := range tasks {
		if task.Declared == "ask" {
			waiting = append(waiting, taskIDString(task.Seq))
		}
	}
	notices, err := db.Notices(ctx, project.ID, true)
	if err != nil {
		return nil, err
	}
	return axi.Object{
		{Key: "decisions", Value: decisionIDs},
		{Key: "needs_decision", Value: waiting},
		{Key: "unacked_notices", Value: len(notices)},
		{Key: "drafts", Value: filepath.Join(home, "projects", project.Name, "drafts")},
		{Key: "catch_up", Value: "Follow the `posse-catch-up` skill for details"},
	}, nil
}

func (s *Service) currentLeadKind(ctx context.Context, project store.Project, cfg config.Config, fallback string) string {
	if s.Herdr != nil {
		if snapshot, err := s.Herdr.Snapshot(ctx); err == nil {
			for _, pane := range snapshot.Panes {
				if pane.PaneID != project.LeadPaneID && !(project.LeadLabel != "" && pane.Label == project.LeadLabel) {
					continue
				}
				for _, agent := range snapshot.Agents {
					if agent.PaneID == pane.PaneID && agent.Kind != "" {
						return agent.Kind
					}
				}
				if pane.Agent != "" {
					return pane.Agent
				}
			}
		}
	}
	if _, exists := cfg.Kinds[fallback]; exists {
		return fallback
	}
	available := s.availableLeadKinds(ctx, cfg)
	if len(available) == 1 {
		return available[0]
	}
	return ""
}

// Leads show the resolved kind before start and detection afterward.
func leadDisplayMetadata(project store.Project, paneID, detectedAgent, expectedAgent string) map[string]any {
	metadata := map[string]any{
		"pane_id": paneID, "source": "posse", "title": "Lead: " + project.Name,
	}
	displayAgent := detectedAgent
	if displayAgent == "" {
		displayAgent = expectedAgent
	}
	if displayAgent != "" {
		metadata["display_agent"] = displayAgent
	} else {
		metadata["clear_display_agent"] = true
	}
	return metadata
}

func (s *Service) availableLeadKinds(ctx context.Context, cfg config.Config) []string {
	available := []string{}
	if s.Herdr != nil {
		if manifests, err := s.herdrCall(ctx, "server.agent_manifests", map[string]any{}); err == nil {
			available = availableAgentKinds(manifests)
		}
	}
	if len(available) == 0 {
		for kind := range cfg.Kinds {
			if _, err := exec.LookPath(agentCLIName(kind)); err == nil {
				available = append(available, kind)
			}
		}
		sort.Strings(available)
	}
	return available
}

func refuseWorkerPaneCaller(snapshot herdr.Snapshot, callerPaneID string) error {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == callerPaneID && pane.Tokens[taskPaneOwnershipTokenKey] != "" {
			return cli.Fail("lead_only", "posse up cannot run from a Worker pane", "Run `posse up` from another pane or workspace")
		}
	}
	return nil
}

func refuseForeignLeadWorkspace(snapshot herdr.Snapshot, project store.Project, callerPaneID, workspaceID string) error {
	ownLabel := leadPaneLabel(project.Name)
	recovery := "Open a new Herdr workspace for this Project, then run `posse up` there"
	for _, pane := range snapshot.Panes {
		if pane.Label == ownLabel || !isLeadLabel(pane.Label) || !hasLiveAgent(pane) {
			continue
		}
		other := strings.TrimSuffix(strings.TrimPrefix(pane.Label, "posse:"), ":lead")
		if pane.PaneID == callerPaneID {
			// The agent here may be that Lead, or one opened by hand after it ended.
			recovery := "Exit this agent, then run `posse up` in this pane. To keep a running " + other + " Lead, run it in a new Herdr workspace instead"
			return cli.Fail("lead_workspace_conflict", fmt.Sprintf("cannot start Project %s from Project %s's Lead pane in Herdr workspace %s. %s", project.Name, other, pane.WorkspaceID, recovery), recovery)
		}
		if pane.WorkspaceID == workspaceID {
			return cli.Fail("lead_workspace_conflict", fmt.Sprintf("Herdr workspace %s contains the Lead pane for Project %s. %s", workspaceID, other, recovery), recovery)
		}
	}
	return nil
}

func warnConfig(ctx *axi.Context, cfg config.Config) {
	if len(cfg.Warnings) > 0 {
		_, _ = fmt.Fprintln(ctx.ErrOut, "warning:", strings.Join(cfg.Warnings, "; "))
	}
}

func leadPaneLabel(project string) string { return "posse:" + project + ":lead" }

func isLeadLabel(label string) bool {
	return strings.HasPrefix(label, "posse:") && strings.HasSuffix(label, ":lead")
}

// liveLead is the pane whose agent holds the Project's Lead, other than the
// caller's. Herdr keeps pane labels across a restart and may reuse a pane id,
// so the recorded id counts only for a pane without a label on the same server.
func liveLead(snapshot herdr.Snapshot, project store.Project, callerPaneID string) (herdr.Pane, bool) {
	for _, pane := range snapshot.Panes {
		recorded := isRecordedLeadPane(snapshot, project, pane) && pane.WorkspaceID == project.HerdrWorkspaceID
		if pane.PaneID != callerPaneID && (pane.Label == leadPaneLabel(project.Name) || recorded) &&
			hasLiveAgent(pane) {
			return pane, true
		}
	}
	return herdr.Pane{}, false
}

func isRecordedLeadPane(snapshot herdr.Snapshot, project store.Project, pane herdr.Pane) bool {
	return pane.Label == "" && pane.PaneID == snapshot.RecordedPane(project.LeadPaneID, project.LeadLabel, project.LeadServer)
}

func hasLiveAgent(pane herdr.Pane) bool {
	return pane.Agent != "" && pane.AgentStatus != "exited" && pane.AgentStatus != "stopped"
}

// upCore checks only what the agent needs to open, then plans its start in
// this pane. It makes no network call and waits for no lock: the agent sets up
// the Lead with `posse up --instructions` and reports every problem itself.
func (s *Service) upCore(ctx *axi.Context, parsed upArgs) error {
	callerPaneID, callerWorkspaceID := os.Getenv("HERDR_PANE_ID"), os.Getenv("HERDR_WORKSPACE_ID")
	if s.herdrContext == nil || !s.herdrContext() || callerPaneID == "" || callerWorkspaceID == "" {
		return cli.Fail("herdr_unavailable", "posse up must run from a Herdr pane", "Open a shell pane in Herdr and run `posse up`")
	}
	if s.Herdr == nil {
		return cli.Fail("herdr_unavailable", "").WithRetry(true)
	}
	if err := s.Herdr.CheckProtocol(ctx.Context); err != nil {
		return herdrError(err)
	}
	snapshot, err := s.Herdr.Snapshot(ctx.Context)
	if err != nil {
		return herdrError(err)
	}
	for _, warning := range oldHerdrWarnings(snapshot.Version) {
		_, _ = fmt.Fprintln(ctx.ErrOut, "warning:", warning)
	}
	inheritedPaneID := callerPaneID
	callerPaneID = s.callerPane(ctx.Context)
	for _, pane := range snapshot.Panes {
		if pane.PaneID == callerPaneID {
			callerWorkspaceID = pane.WorkspaceID
		}
	}
	if err := refuseWorkerPaneCaller(snapshot, callerPaneID); err != nil {
		return err
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	dir, err := currentDir()
	if err != nil {
		return err
	}
	project, recorded, registered, dbErr := s.upProject(ctx.Context, home, dir)
	// The first process after a crash locks the database while it recovers it.
	for deadline := time.Now().Add(leadDetectWait); parsed.Reopened && store.IsBusy(dbErr) && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		project, recorded, registered, dbErr = s.upProject(ctx.Context, home, dir)
	}
	if _, refused := errors.AsType[*axi.Error](dbErr); refused {
		return dbErr
	}
	if parsed.Replace && parsed.Quote == "" && !s.typedInShell(ctx.Context, snapshot) {
		return cli.Fail("user_only", "an agent cannot approve `posse up --replace` for the User", takeoverHelp, "A User who sees this in a shell runs `posse up --replace --quote \"<their words>\"`")
	}
	if leadSetupFromEnv().PaneID == inheritedPaneID {
		return cli.Fail("lead_exists", "`posse up` already opened the agent in this pane")
	}
	setup := leadSetup{PaneID: inheritedPaneID, StartedAt: time.Now().UnixMilli()}
	if registered && project.IsDirectory() {
		// Best effort: the setup inside the agent tries again.
		if db, err := store.OpenWithBusyTimeout(home, 200*time.Millisecond); err == nil {
			project, _ = promoteDirectoryProject(ctx.Context, db, project)
			db.Close()
		}
	}
	var detected detectedProject
	if registered {
		if parsed.Name != "" && project.Name != projectName(parsed.Name) {
			return cli.Fail("usage", fmt.Sprintf("this folder is already registered as Project %q", project.Name), "Use its existing name")
		}
	} else {
		detected, err = detectProject(ctx.Context, dir)
		if err != nil {
			return err
		}
		if err := applyProjectName(&detected, parsed.Name); err != nil {
			return err
		}
		project = store.Project{Name: detected.Name, Kind: detected.Kind, Root: detected.Root}
	}
	endedPaneID := ""
	if parsed.Reopened {
		if dbErr != nil {
			return dbErr
		}
		if !projectUp(project) {
			return cli.Fail("lead_missing", "Project "+project.Name+" is stopped", "Run `posse up` to start it")
		}
		// The User may have moved the Lead next to another Project's Lead. Herdr
		// still lists the agent of the earlier server in this pane.
		callerWorkspaceID, endedPaneID = "", callerPaneID
	}
	if err := refuseForeignLeadWorkspace(snapshot, project, callerPaneID, callerWorkspaceID); err != nil {
		return err
	}
	if !registered && dbErr != nil && parsed.Yes {
		setup.Register = detected.Name
	}
	if !registered && dbErr == nil {
		cfg, _ := loadConfigOrDefault(home, "")
		if err := s.confirmRegistration(ctx, detected, cfg, parsed.Yes, "posse up"); err != nil {
			return err
		}
		if err := s.registerProject(ctx.Context, home, detected); cli.Is(err, "usage") {
			return err
		} else if err != nil {
			setup.Register = detected.Name
		}
	}
	lead, running := liveLead(snapshot, project, endedPaneID)
	if running && lead.PaneID == callerPaneID && !parsed.Replace {
		return cli.Fail("lead_exists", fmt.Sprintf("Project %s already has a %s Lead running in this pane", project.Name, lead.Agent))
	}
	cfg, cfgErr := loadConfigOrDefault(home, project.Name)
	warnConfig(ctx, cfg)
	kind, kindSource, err := s.upKind(ctx.Context, cfg, parsed.Kind, recorded.Kind, cfgErr != nil)
	if err != nil {
		return err
	}
	binary, err := directAgentCommand(kind)
	if err != nil {
		return cli.Fail("config_invalid", "could not start Lead agent "+kind+": "+err.Error())
	}
	launch, err := s.prepareLeadLaunch(home, project, cfg, kind)
	if cfgErr != nil || err != nil {
		cause := cfgErr
		if cause == nil {
			cause = err
		}
		if launch, err = s.prepareBareLeadLaunch(home, project, kind, cause); err != nil {
			return err
		}
	}
	if parsed.Replace && running {
		command := "posse up --instructions --replace"
		if parsed.Quote == "" {
			setup.Replaces = lead.PaneID
		} else {
			command += " --quote " + shellQuote(parsed.Quote)
		}
		launch.Opening[len(launch.Opening)-1] = "Run `" + command + "`: the User approved replacing the running Lead. Then follow what it prints."
	}
	// The recorded conversation belongs to the running Lead if there is one.
	if !running && kind == recorded.Kind {
		launch = launch.withResume(kind, cfg.Kinds[kind], recorded.Session)
	}
	// A foreign label that passed the guard above names an ended Lead, and the
	// new agent's setup would count that agent as it. Only setup may give the
	// pane a Lead label, and an empty one still matches the recorded pane id.
	for _, pane := range snapshot.Panes {
		if pane.PaneID == callerPaneID && isLeadLabel(pane.Label) && pane.Label != leadPaneLabel(project.Name) {
			if _, err := s.herdrCall(ctx.Context, "pane.rename", map[string]any{"pane_id": pane.PaneID, "label": "posse:former-lead"}); err != nil {
				return herdrError(err)
			}
		}
	}
	launch.Env[leadSetupEnv] = setup.String()
	s.pendingLead = &leadExecPlan{Binary: binary, Args: append(launch.Args, launch.Opening...), Env: launch.Env}
	return ctx.Print(axi.Object{
		{Key: "project", Value: project.Name},
		{Key: "lead", Value: "starting"},
		{Key: "kind", Value: kind},
		{Key: "kind_source", Value: kindSource},
		{Key: "pane", Value: callerPaneID},
		{Key: "capabilities", Value: projectCapabilities(project.Kind)},
		{Key: "help", Value: []any{"The agent opens in this pane and sets up the Lead."}},
	})
}

// upProject reads what `posse up` needs from the database without waiting for
// it. A refusal is an *axi.Error; any other error means the database could not
// be read, which the setup inside the agent reports.
func (s *Service) upProject(ctx context.Context, home, dir string) (project store.Project, recorded store.LeadAgent, registered bool, err error) {
	db, err := store.OpenReadOnly(home)
	if errors.Is(err, os.ErrNotExist) {
		return project, recorded, false, nil
	}
	if err != nil {
		return project, recorded, false, err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=200`); err != nil {
		return project, recorded, false, err
	}
	if version, err := db.SchemaVersion(ctx); err == nil && store.PreBaseline(version) {
		return project, recorded, false, schemaFailure(&store.LegacySchemaError{Version: version}, home)
	}
	if _, err := db.Projects(ctx); err != nil {
		if pathWithin(filepath.Join(resolvedPath(home), "tasks"), resolvedPath(dir)) {
			err = cli.Fail("lead_only", "posse up cannot run inside a Worker Sandbox", "Run `posse up` in the Project folder")
		}
		return project, recorded, false, err
	}
	if os.Getenv(workerHomeEnv) != "" || cwdInsideSandbox(ctx, db) {
		return project, recorded, false, cli.Fail("lead_only", "posse up cannot run from a Worker pane or Sandbox", "Run `posse up` from a User shell in the Project folder")
	}
	if project, registered, err = registeredProjectFor(ctx, db, dir); err == nil && registered {
		recorded, err = db.ProjectLeadAgent(ctx, project.ID)
	}
	return project, recorded, registered, err
}

func (s *Service) registerProject(ctx context.Context, home string, detected detectedProject) error {
	db, err := store.OpenWithBusyTimeout(home, 200*time.Millisecond)
	if err != nil {
		return schemaFailure(err, home)
	}
	defer db.Close()
	_, err = registerDetected(ctx, db, detected)
	return err
}

func loadConfigOrDefault(home, project string) (config.Config, error) {
	cfg, err := config.Load(home, project)
	if err != nil {
		cfg, _ = config.Default()
	}
	return cfg, err
}

func (s *Service) upKind(ctx context.Context, cfg config.Config, requested, recorded string, broken bool) (kind, source string, err error) {
	_, known := cfg.Kinds[recorded]
	switch {
	case requested != "":
		kind, source = requested, "flag"
	case known:
		return recorded, "recorded Lead", nil
	case cfg.Lead.Kind != "":
		kind, source = cfg.Lead.Kind, "lead.harness"
	default:
		available := s.availableLeadKinds(ctx, cfg)
		if len(available) != 1 && (!broken || len(available) == 0) {
			return "", "", cli.Fail("config_invalid", "choose a Lead agent kind", "Pass `posse up --<kind>` or set `lead.harness`. Available kinds: "+strings.Join(available, ", "))
		}
		return available[0], "only available kind", nil
	}
	if _, known := cfg.Kinds[kind]; !known {
		return "", "", cli.Fail("config_invalid", "unknown Lead agent kind "+kind, "Choose a configured kind from `posse config show --effective`")
	}
	return kind, source, nil
}

func agentName(project string, sequence, launch int) string {
	return namedAgent("posse", project, "-t"+fmt.Sprint(sequence)+"-"+fmt.Sprint(launch))
}

func leadAgentName(project string, launch int) string {
	return namedAgent("posse", project, "-lead-"+fmt.Sprint(launch))
}

func namedAgent(prefix, project, suffix string) string {
	sanitize := func(value string) string {
		value = strings.ToLower(value)
		value = safeName.ReplaceAllString(value, "-")
		value = strings.Trim(value, "-_ ")
		return value
	}
	if prefix == "" {
		prefix = "posse"
	}
	base := sanitize(prefix) + "-" + sanitize(project)
	if len(base)+len(suffix) > 32 {
		base = strings.TrimRight(base[:max(1, 32-len(suffix))], "-_")
	}
	name := base + suffix
	if len(name) > 32 {
		name = name[:32]
	}
	if name[0] < 'a' || name[0] > 'z' {
		name = "w" + name[:31]
	}
	return name
}
