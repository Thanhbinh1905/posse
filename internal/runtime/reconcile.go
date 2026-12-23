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

type RunResult struct {
	Snapshot herdr.Snapshot
}

type ProgressSource interface {
	ReadScreen(context.Context, herdr.Adapter, string) (string, error)
	WorktreeFingerprint(context.Context, string, bool) (string, error)
}

type SystemProgress struct{}

func Run(ctx context.Context, db *store.DB, adapter herdr.Adapter, projectID int64, now time.Time, observeTasks ...func(context.Context, store.Task) error) (result RunResult, returnedErr error) {
	budgetCtx, cancel := context.WithTimeout(ctx, ReconcileBudget)
	defer cancel()
	defer func() { returnedErr = reconcileError(returnedErr) }()
	// Read the records before the snapshot. A record that another process changes
	// after that no longer matches, so an older snapshot cannot overwrite it.
	project, err := db.ProjectByID(budgetCtx, projectID)
	if err != nil {
		return RunResult{}, err
	}
	tasks, err := db.LiveTasks(budgetCtx, projectID)
	if err != nil {
		return RunResult{}, err
	}
	snapshot, err := adapter.Snapshot(budgetCtx)
	if err != nil {
		return RunResult{}, err
	}
	if now.IsZero() {
		now = time.Now()
	}
	result = RunResult{Snapshot: snapshot}
	if err := reconcileWorkDeferred(budgetCtx); err != nil {
		return result, err
	}
	var observeTask func(context.Context, store.Task) error
	if len(observeTasks) > 0 {
		observeTask = observeTasks[0]
	}
	return result, reconcileSnapshot(budgetCtx, db, project, tasks, snapshot, now, observeTask)
}

func reconcileSnapshot(ctx context.Context, db *store.DB, project store.Project, tasks []store.Task, snapshot herdr.Snapshot, now time.Time, observeTask func(context.Context, store.Task) error) (returnedErr error) {
	defer func() { returnedErr = reconcileError(returnedErr) }()
	ctx, cancelBudget := context.WithTimeout(ctx, ReconcileBudget)
	defer cancelBudget()
	if now.IsZero() {
		now = time.Now()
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
		var err error
		if observeTask != nil {
			err = observeTask(taskCtx, task)
		}
		if err == nil {
			err = reconcileTask(taskCtx, db, project, task, snapshot, now)
		}
		cancel()
		if err != nil && !isStateRace(err) {
			failures = append(failures, fmt.Errorf("reconcile Task %s: %w", taskID(task.Seq), err))
		}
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

func reconcileTask(ctx context.Context, db *store.DB, project store.Project, task store.Task, snapshot herdr.Snapshot, now time.Time) error {
	if task.PaneID == "" {
		return nil
	}
	observationFailure := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("update observation: %w", err)
	}
	pane, found := findPane(snapshot.Panes, snapshot.RecordedPane(task.PaneID, task.PaneLabel, task.AgentServerStartedAt), task.PaneLabel)
	if !found {
		absentSince := task.AgentAbsentSince
		if absentSince == 0 {
			absentSince = now.UnixMilli()
		}
		observation := task.Observation()
		observation.AgentSession = task.SanitizeSession(project.Name, "", task.AgentSession)
		observation.AgentAbsentSince = absentSince
		observation.AgentStatus, observation.AgentStatusSince = store.AgentStatusNoPane, agentStatusSince(task, store.AgentStatusNoPane, now)
		return observationFailure(db.UpdateTaskObservation(ctx, task, observation))
	}
	absentSince := task.AgentAbsentSince
	agentPresent := pane.Agent != "" || task.AgentStatus != "" && task.AgentStatus != store.AgentStatusNoAgent
	session := task.AgentSession
	sessionKind := task.AgentSessionKind
	// A session without an agent name has no safe owner kind to persist.
	if pane.Agent != "" {
		session = task.SanitizeSession(project.Name, pane.Agent, task.AgentSession)
		if len(pane.AgentSession) > 0 && string(pane.AgentSession) != "null" {
			if reported := task.SanitizeSession(project.Name, pane.Agent, string(pane.AgentSession)); reported != "" {
				session = reported
				sessionKind = sessionref.NormalizeKind(pane.Agent)
			}
		}
	}
	if !agentPresent {
		if absentSince == 0 {
			absentSince = now.UnixMilli()
		}
	} else {
		absentSince = 0
	}
	serverStartedAt := task.AgentServerStartedAt
	if agentPresent && snapshot.ServerStartedAt != "" && (serverStartedAt == "" || serverStartedAt == snapshot.ServerStartedAt || pane.AgentStatus == "working") {
		serverStartedAt = snapshot.ServerStartedAt
	}
	observation := store.TaskObservation{
		PaneID: pane.PaneID, WorkspaceID: pane.WorkspaceID, AgentSession: session, AgentSessionKind: sessionKind,
		AgentAbsentSince: absentSince, AgentServerStartedAt: serverStartedAt,
	}
	observation.AgentStatus, observation.AgentStatusSince = task.AgentStatus, task.AgentStatusSince
	return observationFailure(db.UpdateTaskObservation(ctx, task, observation))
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
	paneID, workspaceID := snapshot.RecordedPane(project.LeadPaneID, project.LeadLabel, project.LeadServer), project.HerdrWorkspaceID
	absentSince := project.LeadAbsentSince
	pane, found := findPane(snapshot.Panes, paneID, project.LeadLabel)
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

func findPane(panes []herdr.Pane, paneID, label string) (herdr.Pane, bool) {
	return herdr.FindPane(panes, paneID, label)
}

func isStateRace(err error) bool {
	return errors.Is(err, store.ErrStateRace) || (err != nil && strings.Contains(err.Error(), "changed concurrently"))
}

func taskID(seq int) string { return fmt.Sprintf("t%d", seq) }
