package runtime

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/sessionref"
	"github.com/thanhbinh1905/posse/internal/store"
)

const ReconcileBudget = store.ObservationWriteBudget
const AgentAbsentGrace = 2 * time.Minute

type RunResult struct {
	Snapshot           herdr.Snapshot
	GenerationMismatch bool
}

type ProgressSource interface {
	ReadScreen(context.Context, herdr.Adapter, string) (string, error)
	WorktreeFingerprint(context.Context, string, bool) (string, error)
}

type SystemProgress struct{}

func Run(ctx context.Context, db *store.DB, adapter herdr.Adapter, projectID int64, now time.Time, usageRecorders ...func(context.Context, store.Task) error) (result RunResult, returnedErr error) {
	budgetCtx, cancel := context.WithTimeout(ctx, ReconcileBudget)
	defer cancel()
	defer func() { returnedErr = reconcileError(returnedErr) }()
	baselines := captureTurnEndBaselines(budgetCtx, db, projectID)
	snapshot, err := adapter.Snapshot(budgetCtx)
	if err != nil {
		return RunResult{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	result = RunResult{Snapshot: snapshot}
	// Recovery is the only operation that advances the recorded generation.
	// A plugin event may have captured a snapshot before a server restart and
	// resumed after recovery. Do not reconcile against that old layout.
	matches, err := snapshotMatchesProjectGeneration(budgetCtx, db, projectID, snapshot)
	if err != nil || !matches {
		result.GenerationMismatch = err == nil && !matches
		return result, err
	}
	if err := reconcileWorkDeferred(budgetCtx); err != nil {
		return result, err
	}
	if snapshot.ServerStartedAt != "" {
		writeCtx, cancelWrite := context.WithTimeout(budgetCtx, ReconcileBudget)
		err := db.RememberProjectServerStartedAt(writeCtx, projectID, snapshot.ServerStartedAt)
		cancelWrite()
		if err != nil {
			returnedErr = fmt.Errorf("remember Project server observation: %w", err)
		}
	}
	var usageRecorder func(context.Context, store.Task) error
	if len(usageRecorders) > 0 {
		usageRecorder = usageRecorders[0]
	}
	err = reconcileSnapshot(withTurnEndBaselines(budgetCtx, baselines), db, projectID, snapshot, now, usageRecorder)
	return result, errors.Join(returnedErr, err)
}

func snapshotMatchesProjectGeneration(ctx context.Context, db *store.DB, projectID int64, snapshot herdr.Snapshot) (bool, error) {
	generation, err := db.ProjectServerStartedAt(ctx, projectID)
	return generation == "" || snapshot.ServerStartedAt == "" || generation == snapshot.ServerStartedAt, err
}

func ReconcileSnapshot(ctx context.Context, db *store.DB, projectID int64, snapshot herdr.Snapshot, now time.Time) error {
	return reconcileSnapshot(ctx, db, projectID, snapshot, now, nil)
}

func reconcileSnapshot(ctx context.Context, db *store.DB, projectID int64, snapshot herdr.Snapshot, now time.Time, usageRecorder func(context.Context, store.Task) error) (returnedErr error) {
	defer func() { returnedErr = reconcileError(returnedErr) }()
	ctx, cancelBudget := context.WithTimeout(ctx, ReconcileBudget)
	defer cancelBudget()
	if now.IsZero() {
		now = time.Now()
	}
	project, err := db.ProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	previousServerStartedAt, err := db.ProjectServerStartedAt(ctx, projectID)
	if err != nil {
		return err
	}
	// A snapshot from another Herdr generation cannot identify current panes.
	// On a new restart, the startup recovery hook owns relaunch and advances
	// this generation; until then, do not overwrite recorded pane ids.
	if previousServerStartedAt != "" && snapshot.ServerStartedAt != "" && previousServerStartedAt != snapshot.ServerStartedAt {
		return nil
	}
	tasks, err := db.LiveTasks(ctx, projectID)
	if err != nil {
		return err
	}
	var failures []error
	if project.LeadPaneID != "" || project.LeadLabel != "" {
		if err := reconcileWorkDeferred(ctx); err != nil {
			return err
		}
		projectCtx, cancel := context.WithTimeout(ctx, ReconcileBudget)
		err := reconcileLeadObservation(projectCtx, db, project, snapshot, now)
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("update Project observation: %w", err))
		}
	}
	// Prefer observations left stale by the previous bounded pass.
	sort.SliceStable(tasks, func(i, j int) bool { return tasks[i].UpdatedAt < tasks[j].UpdatedAt })
	for _, task := range tasks {
		if err := reconcileWorkDeferred(ctx); err != nil {
			return errors.Join(append(failures, err)...)
		}
		// Each admitted Task gets a fresh short context. Never start work with
		// an expired pass context, or give it a budget beyond the pass deadline.
		taskCtx, cancel := context.WithTimeout(ctx, ReconcileBudget)
		err := reconcileTask(taskCtx, db, project, task, snapshot, now, usageRecorder)
		cancel()
		if err != nil && !isStateRace(err) {
			failures = append(failures, fmt.Errorf("reconcile Task %s: %w", taskID(task.Seq), err))
		}
	}
	// Task observation writes refresh only Task snapshots. Repair the Project
	// snapshot once per pass, in case an earlier write committed without it.
	if err := reconcileWorkDeferred(ctx); err != nil {
		return errors.Join(append(failures, err)...)
	}
	if err := db.PersistProject(ctx, projectID); err != nil {
		failures = append(failures, fmt.Errorf("persist Project snapshot: %w", err))
	}
	return errors.Join(failures...)
}

func reconcileError(err error) error {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		mapped := make([]error, len(causes))
		for index, cause := range causes {
			mapped[index] = reconcileError(cause)
		}
		return errors.Join(mapped...)
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		cause := wrapped.Unwrap()
		prefix := strings.TrimSuffix(err.Error(), cause.Error())
		return fmt.Errorf("%s%w", prefix, reconcileError(cause))
	}
	return fmt.Errorf("%w: reconciliation work deferred: %v", store.ErrBusy, err)
}

// Leave enough time for one SQLite lock wait and its cleanup. Work that does
// not fit is retried on the next pass rather than consuming an expired context.
func reconcileWorkDeferred(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return fmt.Errorf("%w: reconciliation budget spent; remaining work deferred", store.ErrBusy)
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < store.ObservationWriteBusyTimeout+25*time.Millisecond {
		return fmt.Errorf("%w: reconciliation budget spent; remaining work deferred", store.ErrBusy)
	}
	return nil
}

func reconcileTask(ctx context.Context, db *store.DB, project store.Project, task store.Task, snapshot herdr.Snapshot, now time.Time, usageRecorder func(context.Context, store.Task) error) error {
	if task.State == store.StateSpawning && task.PaneID == "" {
		return nil
	}
	observationFailure := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("update observation: %w", err)
	}
	pane, found := findPane(snapshot.Panes, task.PaneID, task.PaneLabel)
	status := task.AgentStatus
	current := func() (string, error) { return repositoryFingerprint(ctx, task.WorktreePath) }
	fingerprints := store.RepositoryFingerprints{TurnEnd: turnEndFingerprint(ctx, task, current), Current: current}
	resumed, err := db.ObserveCompletedWorkerState(ctx, task, pane.PaneID, snapshot.ServerStartedAt, status, fingerprints, now)
	if err != nil {
		return observationFailure(err)
	}
	if resumed {
		task.State = store.StateWorking
		task.IdleSince = 0
	}
	if !found {
		if usageRecorder != nil {
			if err := usageRecorder(ctx, task); err != nil {
				return err
			}
		}
		if task.State == store.StateDone || task.State == store.StateMerging {
			return nil
		}
		groupedWorker := !project.IsWorkspace() && project.HerdrWorkspaceID != "" && task.HerdrWorkspaceID != ""
		restartPending := task.AgentServerStartedAt != "" && snapshot.ServerStartedAt != "" && task.AgentServerStartedAt != snapshot.ServerStartedAt
		absentSince := task.AgentAbsentSince
		if absentSince == 0 {
			absentSince = now.UnixMilli()
		}
		if (!groupedWorker && !restartPending) || now.Sub(time.UnixMilli(absentSince)) >= AgentAbsentGrace {
			return markLost(ctx, db, task, "Worker pane and label are absent from the Herdr snapshot")
		}
		observation := task.Observation()
		observation.AgentSession = sessionref.Sanitize("", task.AgentSession)
		observation.AgentAbsentSince, observation.IdleSince = absentSince, 0
		observation.AgentStatus, observation.AgentStatusSince = store.AgentStatusNoPane, agentStatusSince(task, store.AgentStatusNoPane, now)
		return observationFailure(db.UpdateTaskObservation(ctx, task.ID, observation))
	}
	absentSince := task.AgentAbsentSince
	agentPresent := pane.Agent != "" || task.AgentStatus != "" && task.AgentStatus != store.AgentStatusNoAgent
	session := task.AgentSession
	sessionKind := task.AgentSessionKind
	// A session without an agent name has no safe owner kind to persist.
	if pane.Agent != "" {
		session = sessionref.Sanitize(pane.Agent, task.AgentSession)
		if len(pane.AgentSession) > 0 && string(pane.AgentSession) != "null" {
			if reported := sessionref.Sanitize(pane.Agent, string(pane.AgentSession)); reported != "" {
				session = reported
				sessionKind = sessionref.NormalizeKind(pane.Agent)
			}
		}
	}
	if !agentPresent {
		if absentSince == 0 {
			absentSince = now.UnixMilli()
		}
		resumePending := hasRecordedSession(task.AgentSession) && task.AgentServerStartedAt != "" && snapshot.ServerStartedAt != "" && task.AgentServerStartedAt != snapshot.ServerStartedAt
		if !resumePending && now.Sub(time.UnixMilli(absentSince)) >= AgentAbsentGrace {
			if task.State == store.StateDone || task.State == store.StateMerging {
				return nil
			}
			return markLost(ctx, db, task, "Worker has been absent for two minutes")
		}
	} else {
		absentSince = 0
	}
	serverStartedAt := task.AgentServerStartedAt
	if agentPresent && snapshot.ServerStartedAt != "" && (serverStartedAt == "" || serverStartedAt == snapshot.ServerStartedAt || task.AgentStatus == "working") {
		serverStartedAt = snapshot.ServerStartedAt
	}
	observation := store.TaskObservation{
		PaneID: pane.PaneID, WorkspaceID: pane.WorkspaceID, AgentSession: session, AgentSessionKind: sessionKind,
		AgentAbsentSince: absentSince, AgentServerStartedAt: serverStartedAt,
	}
	observation.AgentStatus, observation.AgentStatusSince = task.AgentStatus, task.AgentStatusSince
	if usageRecorder != nil {
		observedTask := task
		observedTask.AgentSession, observedTask.AgentSessionKind = observation.AgentSession, observation.AgentSessionKind
		if err := usageRecorder(ctx, observedTask); err != nil {
			return err
		}
	}
	if err := db.UpdateTaskObservation(ctx, task.ID, observation); err != nil {
		return observationFailure(err)
	}
	if task.State == store.StateBlocked {
		hadDependency, err := db.ReconcileDependencyWait(ctx, task.ID)
		if err != nil {
			return err
		}
		if !hadDependency && (task.AgentStatus == "working" || task.AgentStatus == "idle") && agentPresent {
			if err := db.Transition(ctx, task.ID, store.StateBlocked, store.StateWorking, "herdr", "Harness resumed"); err != nil {
				return err
			}
		}
	}
	return nil
}

// agentStatusSince keeps the time Posse first observed status while it holds.
// Herdr idle and done both mean the agent ended its turn, so a flip between
// them continues the same observation.
func agentStatusSince(task store.Task, status string, now time.Time) int64 {
	turnEnded := func(value string) bool { return value == "idle" || value == "done" }
	if task.AgentStatusSince > 0 && (task.AgentStatus == status || turnEnded(task.AgentStatus) && turnEnded(status)) {
		return task.AgentStatusSince
	}
	return now.UnixMilli()
}

func reconcileLeadObservation(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot, now time.Time) error {
	paneID, workspaceID := project.LeadPaneID, project.HerdrWorkspaceID
	absentSince := project.LeadAbsentSince
	pane, found := findPane(snapshot.Panes, project.LeadPaneID, project.LeadLabel)
	if found {
		paneID, workspaceID = pane.PaneID, pane.WorkspaceID
	}
	if found && pane.Agent != "" {
		absentSince = 0
	} else if absentSince == 0 {
		absentSince = now.UnixMilli()
	}
	return db.UpdateProjectObservation(ctx, project, paneID, workspaceID, absentSince)
}

func hasRecordedSession(session string) bool {
	return sessionref.Sanitize("", session) != ""
}

func findPane(panes []herdr.Pane, paneID, label string) (herdr.Pane, bool) {
	return herdr.FindPane(panes, paneID, label)
}

// markLost records the lost state; the exit event raises the Notice.
func markLost(ctx context.Context, db *store.DB, task store.Task, reason string) error {
	_, err := db.TransitionLostUnlessTeardownIntent(ctx, task.ID, task.State, "cli", reason)
	return err
}

func isStateRace(err error) bool {
	return errors.Is(err, store.ErrStateRace) || (err != nil && strings.Contains(err.Error(), "changed concurrently"))
}

func taskID(seq int) string { return fmt.Sprintf("t%d", seq) }
