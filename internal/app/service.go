package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

type Service struct {
	Home                 string
	Version              string
	BuildRevision        string
	BuildCommit          string
	storeBusyTimeout     time.Duration
	updateURL            string
	updateClient         *http.Client
	updateCheckAttempt   time.Time
	Herdr                herdr.Adapter
	Progress             runtime.ProgressSource
	herdrContext         func() bool
	removeSandbox        func(context.Context, string, string) error
	pendingLead          *leadExecPlan
	confirm              confirmFunc
	updateConfirm        confirmFunc
	reexecUpdate         func(string, []string, []string) error
	updateSetup          func(context.Context, string, string) ([]byte, error)
	maintenanceMu        sync.Mutex
	maintenance          map[string]bool
	maintenanceCancels   map[string]context.CancelFunc
	prPolledAt           map[string]time.Time
	syncLockSkips        map[string]*syncLockSkip
	maintenanceWG        sync.WaitGroup
	teardownMu           sync.Mutex
	teardowns            map[string]chan struct{}
	unreportedPi         sync.Map // pane ID to the readiness limit Pi missed
	refused              sync.Map // step and Project ID to when each refusal was first seen
	taskContainmentSetup func(context.Context, store.Task, string) error
	checkQueuedBranch    func(context.Context, *store.DB, store.Project, string, []taskMember) error
	// DetachQueuedLaunch runs each queued Task start in its own session. The
	// posse binary sets it; unit tests keep the start in-process.
	DetachQueuedLaunch bool
	// ConfineWorkers launches Worker harnesses under Landlock. The posse binary
	// sets it; unit tests launch fake Workers unconfined.
	ConfineWorkers bool
}

func New(home string, adapter herdr.Adapter) *Service {
	return &Service{
		Home: home, Herdr: adapter, Progress: runtime.SystemProgress{}, herdrContext: insideHerdr,
		removeSandbox: func(ctx context.Context, root, path string) error {
			_, err := gitOutput(ctx, root, "worktree", "remove", path)
			return err
		},
	}
}

func (s *Service) CLI() *axi.App {
	if isUserCommandEntry() {
		recordUserShellPath(os.Getenv("PATH"))
	}
	root := s.commands()
	s.structureStoreErrors(root)
	return &axi.App{Name: "posse", Root: root}
}

// Apply storage error classification at every command boundary, including
// reconcile failures from preparation and failures after a Signal is recorded.
func (s *Service) structureStoreErrors(command *axi.Command) {
	if command.Handler != nil {
		handler := command.Handler
		command.Handler = func(ctx *axi.Context, args []string) error {
			ctx.Context = withObservationWarningWriter(ctx.Context, ctx.ErrOut)
			err := normalizeCommandError(handler(ctx, args))
			if err == nil {
				flushDeferredProjectObservation(ctx.Context)
			}
			return err
		}
	}
	for _, subcommand := range command.Subcommands {
		s.structureStoreErrors(subcommand)
	}
}

func normalizeCommandError(err error) error {
	var structured *axi.Error
	if errors.As(err, &structured) || !store.IsBusy(err) {
		return err
	}
	return cli.Fail("store_busy", err.Error()).WithRetry(true)
}

func deferObservationContention(ctx *axi.Context, err error, message string) error {
	// File-lock waits guard maintenance state, so keep them visible to callers.
	var lockWait *fileLockWaitError
	if err == nil || (!store.IsOnlyBusy(err) && !isOnlyStateRace(err)) || errors.As(err, &lockWait) {
		return err
	}
	fmt.Fprintln(ctx.ErrOut, message)
	return nil
}

func isOnlyStateRace(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return false
		}
		for _, cause := range causes {
			if !isOnlyStateRace(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return isOnlyStateRace(wrapped.Unwrap())
	}
	return err == store.ErrStateRace
}

func (s *Service) commands() *axi.Command {
	root := &axi.Command{HumanOutput: true, Usage: "$ [--full] [--json] [--format human|toon|json]", Summary: "A local-first Lead and Worker CLI for Herdr. `posse --full` prints the full Project dashboard."}
	root.Handler = s.home
	root.Subcommands = []*axi.Command{
		{Name: "up", HumanOutput: true, Usage: "$ up [--<kind>] [--replace [--quote <User's words>]] [--name <n>] [--yes] | up --instructions [--replace --quote <User's words>]", Summary: "Open the agent in this pane, after one confirmation for a new folder; in the agent, --instructions sets up the Lead and restarts Workers that a Herdr restart stopped.", Handler: s.up},
		{Name: "down", HumanOutput: true, Usage: "$ down [--plan | --execute --user-approved <quote>]", Summary: "Stop this Project's Lead and Watch; nothing restarts them until `posse up`. --plan previews tearing down every Task; --execute does it.", Handler: s.down},
		{Name: "decide", Usage: "$ decide <decision> <answer> [--quote <text>] [--pause]", Summary: "Answer a merge, discard or question Decision.", Handler: s.decide},
		{Name: "start", Usage: "$ start <brief.md|-> [--name <short>] [--profile p] [--user-approved <quote>] [--queue]", Summary: "Start a Worker from a Brief with an optional display name. Use `-` to read the Brief from stdin; positional paths and `--brief <file>` are accepted. `--user-approved` scopes consent to explicit Brief preferences; `--queue` admits it durably until prerequisites and capacity permit dispatch.", Handler: s.spawn},
		{Name: "signal", Usage: "$ signal <done|ask|fail> <note>|--note-file <path|-> [--pr <url>|--pr <member>=<url>]... [--verdict <verdict>] [--findings <file>] [--report <file>] [--file <file-or-directory>]...", Summary: "Declare a Worker's done, ask or fail; done records facts such as no_pr and requires each configured skill to be read and invoked once. If a skill does not apply, state why you stopped in the done summary. --file keeps evidence such as screenshots after the Task closes, up to 32 MiB per done; `posse status <task> --file <path>` prints a kept file.", Handler: s.signal},
		{Name: "publish", Usage: "$ publish [--repo <member>] [--rewrite --user-approved <User's words>] [<summary>|--summary-file <path|->] [--verify <command -> result>]... [--verify-file <path|->]... [--proof <markdown>]... [--proof-file <path|->]... [--risk <markdown>]... [--risk-file <path|->]...", Summary: "Publish this PR-mode Change Task. Reuse sets the title only the first time, so a later edit stays, prints a notice with the kept title, and replaces the body text between " + publishBodyStart + " and " + publishBodyEnd + ", keeping the rest; a body without exactly one such pair stays unchanged. Write `- [x] <command>: <result>` for each passed check. Repeated --verify, --proof and --risk values are retained in order. Risk must state how to roll back, for example a `Rollback: <how to revert>` line.", Handler: s.publish},
		{Name: "brief", Summary: "Reprint this Worker's launch Brief.", Handler: s.brief},
		{Name: "status", Usage: "$ status [<task>] [--file <path>] [--full] | status --all | status --context", Summary: "Inspect Tasks and Decisions, one Task and its Brief (--full adds the frozen plan), or this Worker's Task.", Handler: s.status},
		{Name: "send", Usage: "$ send <task> <message> [--queue] [--pause] [--reason <text>] | send <task> --file <path.md> [--queue] [--pause] [--reason <text>] | send <task> --interrupt <message> [--pause] [--reason <text>]", Summary: "Send a message or a Markdown instruction file, optionally queueing it or interrupting and redirecting a busy Worker.", Handler: s.send},
		{Name: "relaunch", Usage: "$ relaunch <task> [--profile <name>]", Summary: "Restart the Worker in the same execution root, optionally with another Profile.", Handler: s.relaunch},
		{Name: "merge", Usage: "$ merge <task> [--execute] [--user-approved <quote>]", Summary: "Merge a completed Change Task; PR merges require the recorded head to include the target branch.", Handler: s.merge},
		{Name: "close", Usage: "$ close <task> [--discard --quote <text>] [--keep-branch]", Summary: "Close a finished Task or discard with recorded User approval.", Handler: s.closeTask},
		{Name: "inbox", Usage: "$ inbox [--wait]", Summary: "Claim and print new Notices for the Lead; --wait blocks until one exists.", Handler: s.inbox},
		{Name: "config", Summary: "Inspect and update schema-validated configuration, preferences and knowledge.", Subcommands: []*axi.Command{
			{Name: "schema", Summary: "List config keys, types, defaults and meanings.", Handler: s.configSchema},
			{Name: "show", Usage: "$ config show [--project <n>] [--effective]", Summary: "Show config or merged effective values.", Handler: s.configShow, Subcommands: []*axi.Command{
				{Name: "knowledge", Usage: "$ config show knowledge [<id>] [--project <name>|--user]", Summary: "Show knowledge entries with provenance and the startup budget, or one entry.", Handler: s.knowledgeShow},
				{Name: "preferences", Usage: "$ config show preferences [--path <lead|worker>] [--project <name>]", Summary: "Show effective Lead and Worker preferences with their sources.", Handler: s.preferencesShow},
			}},
			{Name: "set", Usage: "$ config set <key> <value> [--project <n>] [--user-approved <quote>]", Summary: "Set one validated config value. For dispatch_rules, pass TOML inline tables in an array, such as '[{type=\"change\", when=\"...\", use=\"profile\"}]'. Lead needs a User quote for user-only keys.", Handler: s.configSet, Subcommands: []*axi.Command{
				{Name: "knowledge", Usage: "$ config set knowledge <id> --file <file> --source <user|report:<task>|ref:<reference>> [--when <condition>] [--verified <YYYY-MM-DD>] [--replaces <revision>] [--project <name>|--user]", Summary: "Write one knowledge entry; `shorten` in the output says how to bring a full layer under its limit. --replaces refuses the write if the entry changed after that revision. Workers cannot write.", Handler: s.knowledgeSet},
				{Name: "preferences", Usage: "$ config set preferences <lead|worker> [--file <file>] [--project <name>|--user] [--replaces <revision>] [--user-approved <quote>]", Summary: "Write preferences atomically; defaults to the User scope outside a Project and the current Project inside one. Pass --user to select the User scope. --replaces refuses the write if the file changed after that revision, and lets a Lead shorten a full layer without a quote.", Handler: s.preferencesSet},
			}},
			{Name: "unset", Usage: "$ config unset <key> [--project <n>] [--user-approved <quote>]", Summary: "Remove one config value; Lead needs a User quote for user-only keys.", Handler: s.configUnset, Subcommands: []*axi.Command{
				{Name: "knowledge", Usage: "$ config unset knowledge <id> --reason <why> [--replaces <revision>] [--project <name>|--user]", Summary: "Move an entry to the never-loaded archive with provenance.", Handler: s.knowledgeArchive},
			}},
		}},
		{Name: "update", HumanOutput: true, Usage: "$ update [--check] [--version vX.Y.Z] [--force] | update --integrations [--check | --uninstall]", Summary: "Check or install a verified GitHub release, or refresh hooks and skills with --integrations.", Handler: s.update},
		{Name: "_update-preflight", Hidden: true, MachineJSONCompatibility: true, Handler: s.updatePreflight},
		{Name: "_home", Summary: "Print or save the posse data folder for install.sh.", Hidden: true, Handler: s.homeCommand},
		{Name: "_watch-pass", Summary: "Ask the Posse daemon for one Watch pass and wait for it to finish.", Hidden: true, Handler: s.watchPass},
		{Name: "_event", Summary: "Receive a harness or Herdr event."},
		{Name: "_daemon", Summary: "Run the Posse daemon of this home.", Handler: s.runDaemon},
		{Name: "_confine", Summary: "Run a Worker under its confinement policy."},
		{Name: "_context", Summary: "Print Lead or Worker context inside a posse pane.", Hidden: true, Handler: s.context},
		{Name: "_guard", Hidden: true, Handler: func(*axi.Context, []string) error { return nil }}, // Hooks installed by v0.34.0 and earlier still call it.
		{Name: "_pi-lead", Summary: "Write the Pi Lead Notice receiver of this binary and print its path; without --launched, only in a Pi Lead pane whose Notices use the Pi extension.", Hidden: true, Handler: s.piLead},
		{Name: "_adapter", Hidden: true, Subcommands: []*axi.Command{
			{Name: "dashboard", Hidden: true, MachineJSON: true, Handler: s.adapterDashboard},
		}},
	}
	return root
}

func (s *Service) beginMaintenance(key string) bool {
	s.maintenanceMu.Lock()
	defer s.maintenanceMu.Unlock()
	if s.maintenance == nil {
		s.maintenance = make(map[string]bool)
	}
	if s.maintenance[key] {
		return false
	}
	s.maintenance[key] = true
	s.maintenanceWG.Add(1)
	return true
}

func (s *Service) beginMaintenanceContext(key string, parent context.Context) (context.Context, bool) {
	ctx, cancel := context.WithCancel(parent)
	if !s.beginMaintenance(key) {
		cancel()
		return nil, false
	}
	s.maintenanceMu.Lock()
	if s.maintenanceCancels == nil {
		s.maintenanceCancels = make(map[string]context.CancelFunc)
	}
	s.maintenanceCancels[key] = cancel
	s.maintenanceMu.Unlock()
	return ctx, true
}

func (s *Service) endMaintenance(key string) {
	s.maintenanceMu.Lock()
	delete(s.maintenance, key)
	cancel := s.maintenanceCancels[key]
	delete(s.maintenanceCancels, key)
	s.maintenanceMu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.maintenanceWG.Done()
}

func (s *Service) cancelWatchMaintenance() {
	s.maintenanceMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.maintenanceCancels))
	for _, cancel := range s.maintenanceCancels {
		cancels = append(cancels, cancel)
	}
	s.maintenanceMu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Service) stopWatchMaintenance(timeout time.Duration) bool {
	s.cancelWatchMaintenance()
	return s.waitForWatchMaintenance(timeout)
}

func (s *Service) waitForWatchMaintenance(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.maintenanceWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func (s *Service) homePath() (string, error) {
	if s.Home != "" {
		return filepath.Clean(s.Home), nil
	}
	return config.DefaultHome()
}

func (s *Service) openDB() (*store.DB, string, error) {
	home, err := s.homePath()
	if err != nil {
		return nil, "", err
	}
	var db *store.DB
	if s.storeBusyTimeout > 0 {
		db, err = store.OpenWithBusyTimeout(home, s.storeBusyTimeout)
	} else {
		db, err = store.Open(home)
	}
	if err != nil && db != nil {
		_ = db.Close()
	}
	return db, home, schemaFailure(err, home)
}

// may change the Posse home only through its database. Such a command skips
// Project maintenance and generated files; Watch does that work.

func (s *Service) projectForCWD(ctx context.Context, db *store.DB) (store.Project, error) {
	project, err := s.recordedProjectForCWD(ctx, db)
	if err == nil {
		// A folder that cannot be read as a repository stays a Directory Project.
		project, _ = promoteDirectoryProject(ctx, db, project)
	}
	return project, err
}

func (s *Service) recordedProjectForCWD(ctx context.Context, db *store.DB) (store.Project, error) {
	dir, err := currentDir()
	if err != nil {
		return store.Project{}, err
	}
	project, found, err := registeredProjectFor(ctx, db, dir)
	if err != nil || found {
		return project, err
	}
	if task, taskErr := s.callerTask(ctx, db); taskErr == nil {
		return db.ProjectByID(ctx, task.ProjectID)
	}
	if project, found, err := s.projectForHomeFolder(ctx, db, dir); err != nil || found {
		return project, err
	}
	home, err := s.homePath()
	if err != nil {
		return store.Project{}, err
	}
	projectHome := filepath.Join(resolvedPath(home), "projects", "<name>")
	return store.Project{}, cli.Fail("project_not_found", "this folder is not registered as a Project", "Run the command from the Project root or from its Posse home folder (`"+projectHome+"`)", "Run `posse up` here to register it and start its Lead, for a Git repository or Workspace")
}

func (s *Service) projectForHomeFolder(ctx context.Context, db *store.DB, dir string) (store.Project, bool, error) {
	home, err := s.homePath()
	if err != nil {
		return store.Project{}, false, err
	}
	rel, err := filepath.Rel(filepath.Join(resolvedPath(home), "projects"), dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return store.Project{}, false, nil
	}
	project, err := db.ProjectByName(ctx, strings.SplitN(rel, string(filepath.Separator), 2)[0])
	if store.IsNotFound(err) {
		return store.Project{}, false, nil
	}
	return project, err == nil, err
}

func (s *Service) projectByName(ctx context.Context, db *store.DB, name string) (store.Project, error) {
	project, err := db.ProjectByName(ctx, name)
	if store.IsNotFound(err) {
		return store.Project{}, cli.Fail("project_not_found", fmt.Sprintf("unknown Project %q", name), "Run `posse` to list registered Projects", "Run `posse up` in its folder to register it")
	}
	return project, err
}

func (s *Service) reconcileProject(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) (runtime.RunResult, error) {
	result, err := runtime.Run(ctx, db, s.Herdr, project.ID, time.Now())
	if err == nil {
		err = observeLeadAgent(ctx, db, project, result.Snapshot)
	}
	if err == nil {
		err = s.retryPendingLaunches(ctx, db, project, cfg, result.Snapshot)
	}
	return result, err
}

func (s *Service) prepareProject(ctx context.Context, db *store.DB, project store.Project) (config.Config, error) {
	return s.prepareProjectMode(ctx, db, project, true, true)
}

func (s *Service) prepareTaskProject(ctx context.Context, db *store.DB, project store.Project, taskID int64) (config.Config, error) {
	return s.prepareProjectWithOptions(ctx, db, project, projectPreparationOptions{allowRecovery: true, pollRepositories: true, allowRunningLeadNetworkRecovery: true, deliverMessages: true, teardownTask: &taskID})
}

func (s *Service) prepareTaskProjectInspection(ctx context.Context, db *store.DB, project store.Project, taskID int64) (config.Config, error) {
	return s.prepareProjectWithOptions(ctx, db, project, projectPreparationOptions{pollRepositories: true, allowRunningLeadNetworkRecovery: true, deliverMessages: true, teardownTask: &taskID})
}

func (s *Service) prepareProjectForTask(ctx context.Context, db *store.DB, project store.Project) (config.Config, error) {
	return s.prepareProjectMode(ctx, db, project, true, false)
}

// Notice and inspection commands reconcile observations, but never start a
// Worker, retry a launch Brief, or wait for a launch-capable recovery owner.
func (s *Service) prepareProjectObservation(ctx context.Context, db *store.DB, project store.Project) (config.Config, error) {
	return s.prepareProjectMode(ctx, db, project, false, false)
}

func leadAgentStarted(project store.Project, snapshot herdr.Snapshot) bool {
	if project.LeadPaneID == "" {
		return false
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID == project.LeadPaneID && pane.WorkspaceID == project.HerdrWorkspaceID && pane.Agent != "" && pane.AgentStatus != "" && pane.AgentStatus != "unknown" && pane.AgentStatus != "exited" && pane.AgentStatus != "stopped" {
			return true
		}
	}
	return false
}

func (s *Service) prepareProjectMode(ctx context.Context, db *store.DB, project store.Project, allowRecovery, pollRepositories bool) (config.Config, error) {
	return s.prepareProjectModeWithRecoveryPolicy(ctx, db, project, allowRecovery, pollRepositories, true)
}

func (s *Service) prepareProjectModeWithRecoveryPolicy(ctx context.Context, db *store.DB, project store.Project, allowRecovery, pollRepositories, allowRunningLeadNetworkRecovery bool) (config.Config, error) {
	return s.prepareProjectModeWithMessageDelivery(ctx, db, project, allowRecovery, pollRepositories, allowRunningLeadNetworkRecovery, true)
}

type projectPreparationOptions struct {
	allowRecovery                   bool
	pollRepositories                bool
	allowRunningLeadNetworkRecovery bool
	deliverMessages                 bool
	watchObservation                bool
	teardownTask                    *int64
	closesTeardownTask              bool
	// admitted is set once the watch pass finished its queue refill or moved a
	// queued Task out of the queue.
	admitted *bool
}

func (s *Service) prepareProjectModeWithMessageDelivery(ctx context.Context, db *store.DB, project store.Project, allowRecovery, pollRepositories, allowRunningLeadNetworkRecovery, deliverMessages bool) (config.Config, error) {
	return s.prepareProjectWithOptions(ctx, db, project, projectPreparationOptions{
		allowRecovery:                   allowRecovery,
		pollRepositories:                pollRepositories,
		allowRunningLeadNetworkRecovery: allowRunningLeadNetworkRecovery,
		deliverMessages:                 deliverMessages,
	})
}

// The detached watch may deliver queued instructions and Notices when no
// extension or live Lead watch owns Notice delivery, and admits queued Tasks
// into free Worker slots. Command boundaries recover interrupted intents. A
// pass that a held, deferred or unavailable observation skipped returns why.
// blocked is the error that kept the pass from admitting queued Tasks; a
// failure after admission is returned only as err.
func (s *Service) prepareProjectWatchObservation(ctx context.Context, db *store.DB, project store.Project) (cfg config.Config, blocked error, err error) {
	admitted := false
	cfg, err = s.prepareProjectWithOptions(ctx, db, project, projectPreparationOptions{deliverMessages: true, watchObservation: true, admitted: &admitted})
	if admitted {
		return cfg, nil, err
	}
	return cfg, err, err
}

type observationWarningWriterKey struct{}

type observationWarningState struct {
	mu       sync.Mutex
	writer   io.Writer
	deferred bool
}

const deferredProjectObservationWarning = "Project reconciliation was deferred due to database contention; the displayed state may be stale."

func withObservationWarningWriter(ctx context.Context, writer io.Writer) context.Context {
	state := &observationWarningState{writer: writer}
	return context.WithValue(ctx, observationWarningWriterKey{}, state)
}

func warnDeferredProjectObservation(ctx context.Context) {
	state, ok := ctx.Value(observationWarningWriterKey{}).(*observationWarningState)
	if !ok || state == nil {
		return
	}
	state.mu.Lock()
	state.deferred = true
	state.mu.Unlock()
}

func flushDeferredProjectObservation(ctx context.Context) {
	state, ok := ctx.Value(observationWarningWriterKey{}).(*observationWarningState)
	if !ok || state == nil {
		return
	}
	state.mu.Lock()
	deferred, writer := state.deferred, state.writer
	state.deferred = false
	state.mu.Unlock()
	if deferred && writer != nil {
		fmt.Fprintln(writer, deferredProjectObservationWarning)
	}
}

func (s *Service) prepareProjectWithOptions(ctx context.Context, db *store.DB, project store.Project, options projectPreparationOptions) (config.Config, error) {
	// A parked Project stays listed with its reason when its folder is gone.
	if _, err := os.Stat(project.Root); err != nil && !project.IsParked() {
		if options.watchObservation && s.Herdr != nil && os.IsNotExist(err) {
			// Reconcile first, or a closed Worker pane would stay "working".
			_, _ = runtime.Run(ctx, db, s.Herdr, project.ID, time.Now())
			if parked, err := db.ParkProjectIfIdle(ctx, project, time.Now(), 0, true); parked || err != nil {
				return config.Config{}, err
			}
		}
		_ = db.UpdateProjectStatus(ctx, project.ID, "missing")
		if !options.watchObservation {
			_ = s.regenerateProjects(ctx, db)
		}
		return config.Config{}, cli.Fail("project_not_found", fmt.Sprintf("Project %s path no longer exists: %s", project.Name, project.Root), "Restore the Project root before retrying")
	}
	home, err := s.homePath()
	if err != nil {
		return config.Config{}, err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return config.Config{}, configError(err)
	}
	if project.IsParked() || store.ConfinedHome(home) {
		return cfg, nil
	}
	if _, err := s.raiseExpiredMessageDeliveryNotices(ctx, db, project); err != nil {
		return cfg, err
	}
	herdrReady := false
	var skipped error
	if s.Herdr != nil {
		if err := s.Herdr.CheckProtocol(ctx); err != nil {
			if !isHerdrUnavailable(err) {
				return cfg, herdrError(err)
			}
			skipped = err
		} else {
			var result runtime.RunResult
			var runErr error
			if options.allowRecovery {
				result, runErr = s.reconcileProject(ctx, db, project, cfg)
			} else {
				result, runErr = runtime.Run(ctx, db, s.Herdr, project.ID, time.Now())
				if runErr == nil {
					runErr = observeLeadAgent(ctx, db, project, result.Snapshot)
				}
			}
			if runErr != nil {
				if store.IsOnlyBusy(runErr) {
					if options.watchObservation {
						return cfg, runErr
					}
					warnDeferredProjectObservation(ctx)
				} else if !isHerdrUnavailable(runErr) {
					return cfg, herdrError(runErr)
				}
				skipped = runErr
			} else {
				herdrReady = true
				count, failures := 0, make([]error, 1)
				if options.watchObservation {
					if err := s.recoverWorkers(ctx, db, home, project, cfg, result.Snapshot); err != nil {
						return cfg, herdrError(err)
					}
					s.reportResumeCommands(ctx, project, result.Snapshot)
					count, failures[0] = s.refillQueuedTasks(ctx, db, project, cfg, true)
					skipped = failures[0]
					if options.admitted != nil {
						*options.admitted = failures[0] == nil || count > 0
					}
				}
				fresh, err := db.ProjectByID(ctx, project.ID)
				if err != nil {
					return cfg, err
				}
				s.relabelProjectTabs(ctx, db, fresh)
				if options.deliverMessages {
					failures = append(failures, s.deliverQueuedMessagesWithConfig(ctx, db, fresh, result.Snapshot, cfg))
				}
				if options.watchObservation {
					failures = append(failures, s.reopenDoneWorkers(ctx, db, home, fresh, cfg))
					if !fresh.IsDown() {
						failures = append(failures, s.raisePostureNotices(ctx, db, fresh, cfg))
					}
				}
				if failed := slices.DeleteFunc(failures, func(err error) bool { return err == nil || isHerdrUnavailable(err) }); len(failed) > 0 {
					return cfg, herdrError(failed[0])
				}
				if options.watchObservation {
					lead, found := findAppPane(result.Snapshot.Panes, fresh.LeadPaneID, fresh.LeadLabel)
					if !found || lead.Agent == "" {
						observed, err := db.ProjectByID(ctx, project.ID)
						if err != nil {
							return cfg, err
						}
						parked, err := db.ParkProjectIfIdle(ctx, observed, time.Now(), projectParkGrace, false)
						if err != nil {
							return cfg, err
						}
						if parked {
							return cfg, nil
						}
					}
				}
				if !options.watchObservation {
					if err := s.regenerateProjects(ctx, db); err != nil {
						return cfg, err
					}
				}
			}
		}
	}
	if options.pollRepositories {
		if err := s.pollProjectPullRequests(ctx, db, project, cfg, false); err != nil {
			return cfg, err
		}
	}
	if err := s.raiseNoticeDecisions(ctx, db, project); err != nil {
		return cfg, err
	}
	if options.pollRepositories {
		if err := s.syncTaskRepositories(ctx, db, project, cfg); err != nil {
			return cfg, err
		}
		_, _ = s.availableUpdate(ctx, db, &project)
	}
	if herdrReady {
		if options.pollRepositories {
			var skipTaskID int64
			if options.closesTeardownTask {
				skipTaskID = *options.teardownTask
			}
			if err := s.autoTeardownMergedTasks(ctx, db, project, cfg, skipTaskID); err != nil {
				return cfg, err
			}
			if err := waitForTaskTeardown(ctx, db, project.ID, options.teardownTask); err != nil {
				return cfg, err
			}
		}
		if !options.watchObservation {
			if err := s.regenerateProjects(ctx, db); err != nil {
				return cfg, err
			}
		}
	}
	if options.watchObservation {
		return cfg, skipped
	}
	return cfg, nil
}

func (s *Service) requireLead(ctx context.Context, db *store.DB, project store.Project) error {
	actor := s.configCaller(ctx, db)
	if actor.role == "agent" || s.herdrContext != nil && s.herdrContext() {
		if actor.role != "lead" || actor.projectID != project.ID {
			return cli.Fail("lead_only", "this command must run from the Project Lead pane", "An agent that is not the Lead can only read, such as `posse status`. `posse up --instructions` shows who is the Lead", "Use `posse signal` from a Worker pane")
		}
	}
	if cwdInsideSandbox(ctx, db) {
		return cli.Fail("lead_only", "Lead-only commands cannot run from inside a Sandbox", "Use the Project Lead pane")
	}
	return nil
}

func insideHerdr() bool {
	return hasHerdrEnvironment() || hasHerdrAncestor(os.Getpid())
}

func hasHerdrEnvironment() bool {
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if ok && strings.HasPrefix(key, "HERDR_") {
			return true
		}
	}
	return false
}

func hasHerdrAncestor(pid int) bool {
	return hasHerdrAncestorAt("/proc", pid)
}

func hasHerdrAncestorAt(procRoot string, pid int) bool {
	for depth := 0; depth < 64 && pid > 1; depth++ {
		stat, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
		if err != nil {
			return false
		}
		end := strings.LastIndexByte(string(stat), ')')
		if end < 0 {
			return false
		}
		fields := strings.Fields(string(stat)[end+1:])
		if len(fields) < 2 {
			return false
		}
		parent, err := strconv.Atoi(fields[1])
		if err != nil || parent <= 1 {
			return false
		}
		processDir := filepath.Join(procRoot, strconv.Itoa(parent))
		if executable, err := os.Readlink(filepath.Join(processDir, "exe")); err == nil && strings.EqualFold(filepath.Base(strings.TrimSuffix(executable, " (deleted)")), "herdr") {
			return true
		}
		if name, err := os.ReadFile(filepath.Join(processDir, "comm")); err == nil && strings.EqualFold(strings.TrimSpace(string(name)), "herdr") {
			return true
		}
		pid = parent
	}
	return false
}

func (s *Service) currentTask(ctx context.Context, db *store.DB, project store.Project, identifier string) (store.Task, error) {
	task, err := db.Task(ctx, project.ID, identifier)
	var ambiguous *store.AmbiguousTaskName
	if errors.As(err, &ambiguous) {
		help := make([]string, 0, len(ambiguous.IDs))
		for _, id := range ambiguous.IDs {
			help = append(help, "Run `posse status "+id+"` to inspect this Task")
		}
		return store.Task{}, cli.Fail("task_not_found", err.Error(), help...)
	}
	if store.IsNotFound(err) {
		return store.Task{}, cli.Fail("task_not_found", fmt.Sprintf("unknown Task %q", identifier), "Run `posse status` to list Tasks")
	}
	return task, err
}

func gitTop(ctx context.Context, path string) (string, error) {
	args := []string{"rev-parse", "--show-toplevel"}
	if path != "" {
		args = append([]string{"-C", path}, args...)
	}
	output, err := commandOutputArgs(ctx, "", "git", args...)
	if err != nil {
		return "", cli.Fail("not_in_project", "current directory is not inside a Git repository", "Run this command from a Project checkout")
	}
	root, err := filepath.Abs(strings.TrimSpace(string(output)))
	if err != nil {
		return "", err
	}
	return filepath.Clean(root), nil
}

func gitStatusOutput(ctx context.Context, root string, args ...string) (string, error) {
	return gitOutput(ctx, root, append([]string{"--no-optional-locks", "status"}, args...)...)
}

func gitOutput(ctx context.Context, root string, args ...string) (string, error) {
	commandArgs := append([]string{"-C", root}, args...)
	output, err := commandStdoutArgs(ctx, "", "git", commandArgs...)
	if err != nil {
		if details := strings.TrimSpace(output); details != "" {
			err = fmt.Errorf("%w: %s", err, details)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(output), nil
}

func gitOutputRaw(ctx context.Context, root string, args ...string) (string, error) {
	commandArgs := append([]string{"-C", root}, args...)
	output, err := commandStdoutArgs(ctx, "", "git", commandArgs...)
	if err != nil {
		if details := strings.TrimSpace(output); details != "" {
			err = fmt.Errorf("%w: %s", err, details)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return output, nil
}

func defaultBranch(ctx context.Context, root string) (string, error) {
	branch, err := gitOutput(ctx, root, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD")
	if err == nil {
		return strings.TrimPrefix(branch, "origin/"), nil
	}
	branch, err = gitOutput(ctx, root, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	if branch == "" {
		return "", errors.New("cannot determine the Project default branch from a detached checkout")
	}
	return branch, nil
}

func configError(err error) error {
	if invalid, ok := errors.AsType[*config.InvalidError](err); ok {
		return cli.Fail("config_invalid", invalid.Error(), configRepairHelp(invalid)...)
	}
	return err
}

func configRepairHelp(invalid *config.InvalidError) []string {
	if _, ok := config.Lookup(invalid.Key); !ok {
		return []string{"Edit the named config file and retry"}
	}
	scope := ""
	projectDir := filepath.Dir(invalid.File)
	if filepath.Base(filepath.Dir(projectDir)) == "projects" {
		scope = " --project " + filepath.Base(projectDir)
	}
	key := invalid.Key
	if migration, ok := errors.AsType[*config.MigrationError](invalid); ok {
		return []string{"Run `posse config set " + key + " " + migration.Replacement + scope + "` in " + invalid.File, "Posse never changes config for this migration", "Run `posse update --integrations` after the config is valid"}
	}
	return []string{
		"Run `posse config set " + key + " <valid-value>" + scope + "` or `posse config unset " + key + scope + "`",
		"Run `posse update --integrations` after the config is valid",
	}
}

func herdrError(err error) error {
	if apiError, ok := errors.AsType[*herdr.Error](err); ok {
		message := apiError.Error()
		switch apiError.Code {
		case "agent_not_running":
			return cli.Fail("herdr_failed", message, "The agent exited; run `posse status <task>` to see why, such as a usage limit or a dialog")
		case "agent_pane_busy":
			return cli.Fail("agent_pane_busy", message).WithRetry(true)
		case "agent_blocked":
			return cli.Fail("agent_blocked", message)
		case "agent_prompt_stalled", "timeout":
			return cli.Fail("agent_timeout", message)
		case "not_found":
			return cli.Fail("herdr_not_found", message)
		case "agent_not_found", "agent_not_ready":
			return cli.Fail("agent_missing", message)
		case "herdr_unavailable":
			return cli.Fail("herdr_unavailable", message).WithRetry(true)
		case "tab_not_found", "workspace_not_found":
			return cli.Fail("pane_not_found", message)
		case "pane_not_found", "agent_pane_not_found":
			return cli.Fail("pane_not_found", message, "The pane may have closed during this command. Inspect the Task with `posse status <task>` and relaunch it if it still holds a Sandbox").WithRetry(true)
		}
		return cli.Fail("herdr_failed", message)
	}
	return err
}

func isHerdrUnavailable(err error) bool {
	if apiError, ok := errors.AsType[*herdr.Error](err); ok {
		return apiError.Code == "herdr_unavailable"
	}
	return cli.Is(err, "herdr_unavailable")
}

func duration(value string) time.Duration {
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0
	}
	return parsed
}

func resolvedProfileArgs(profile config.Profile, kind config.Kind) []string {
	args := make([]string, 0, len(profile.Args)+len(kind.ModelArgs)+len(kind.EffortArgs))
	args = append(args, profile.Args...)
	if profile.Model != "" {
		args = append(args, substituteArgument(kind.ModelArgs, "{model}", profile.Model)...)
	}
	if profile.Effort != "" {
		args = append(args, substituteArgument(kind.EffortArgs, "{effort}", profile.Effort)...)
	}
	return args
}

func substituteArgument(arguments []string, token, value string) []string {
	if value == "" {
		return nil
	}
	result := make([]string, len(arguments))
	for index, argument := range arguments {
		result[index] = strings.ReplaceAll(argument, token, value)
	}
	return result
}

var safeName = regexp.MustCompile(`[^a-z0-9_-]+`)

func projectName(value string) string {
	name := strings.ToLower(value)
	name = safeName.ReplaceAllString(name, "-")
	name = strings.Trim(name, "-_ ")
	if len(name) > 32 {
		name = name[:32]
	}
	return name
}
