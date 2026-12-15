package app

import (
	"errors"
	"fmt"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

// watchPassState carries one Project's pass memory from one pass to the next.
type watchPassState struct {
	lastFailures    map[string]string
	nextIdlePass    time.Time
	promptedThrough int64
}

// watchProjectPass runs one Watch pass for project: it reconciles the Project,
// admits queued Tasks and polls its pull requests. It returns false when the
// Project is no longer up.
func (s *Service) watchProjectPass(ctx *axi.Context, db *store.DB, project store.Project, state *watchPassState) (bool, error) {
	if state.lastFailures == nil {
		state.lastFailures = map[string]string{}
	}
	fresh, err := db.ProjectByID(ctx.Context, project.ID)
	if err != nil {
		return true, err
	}
	if !projectUp(fresh) || fresh.Root != project.Root {
		return false, nil
	}
	_, blocked, err := s.prepareProjectWatchObservation(ctx.Context, db, fresh)
	if ctx.Context.Err() != nil {
		return true, ctx.Context.Err()
	}
	trackWatchReconcileBlock(ctx, db, fresh, blocked)
	if observed, readErr := db.ProjectByID(ctx.Context, project.ID); readErr == nil && observed.IsParked() {
		return false, nil
	}
	if err != nil && !errors.Is(err, errRecoveryHeld) && !errors.Is(err, errRecoveryDeferred) && !isHerdrUnavailable(err) {
		fmt.Fprintf(ctx.ErrOut, "Watch reconciliation failed for %s: %v\n", project.Name, err)
		recordWatchFailure(ctx, db, project.ID, state.lastFailures, "reconcile", err)
	}
	err = s.maintainProjectWatch(ctx.Context, db, fresh)
	if ctx.Context.Err() != nil {
		return true, ctx.Context.Err()
	}
	if err != nil {
		fmt.Fprintf(ctx.ErrOut, "Watch maintenance failed for %s: %v\n", project.Name, err)
		recordWatchFailure(ctx, db, project.ID, state.lastFailures, "maintenance", err)
	}
	return true, nil
}

// projectUp reports whether the daemon serves project.
func projectUp(project store.Project) bool {
	return !project.IsDown() && !project.IsParked() && project.HerdrWorkspaceID != ""
}
