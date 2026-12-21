package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

var watchContentionObserved func(phase string)

func observeWatchContention(phase string) {
	if watchContentionObserved != nil {
		watchContentionObserved(phase)
	}
}

// lastFailures is keyed by phase: one persistent cause usually fails both
// phases, and alternating summaries must not raise a Notice every pass.
func recordWatchFailure(ctx *axi.Context, db *store.DB, projectID int64, lastFailures map[string]string, phase string, err error) {
	if store.IsOnlyBusy(err) {
		summary := "Watch " + phase + " deferred due to transient store contention"
		if cause := watchContentionCause(err); cause != "" {
			summary += " (" + cause + ")"
		}
		summary += "; will retry"
		if summary != lastFailures[phase] {
			fmt.Fprintln(ctx.ErrOut, summary)
			lastFailures[phase] = summary
		}
		observeWatchContention(phase)
		return
	}
	visible := store.WithoutBusy(err)
	if visible == nil {
		visible = err
	}
	summary := "Watch " + phase + " failed: " + truncate(visible.Error(), 240)
	if summary == lastFailures[phase] || daemonProcess && executableChanged() {
		return
	}
	var noticeID int64
	var previous string
	err = db.QueryRowContext(ctx.Context, `SELECT id,summary FROM inbox WHERE project_id=? AND task_id IS NULL AND kind='pr_watch_failing' AND summary LIKE ? ORDER BY id DESC LIMIT 1`, projectID, "Watch "+phase+" failed:%").Scan(&noticeID, &previous)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err == nil && previous == summary {
		var recovered bool
		data := watchRecoveryData(phase, noticeID)
		if db.QueryRowContext(ctx.Context, `SELECT EXISTS(SELECT 1 FROM events WHERE project_id=? AND kind='watch_phase_recovered' AND data_json=?)`, projectID, data).Scan(&recovered) == nil && !recovered {
			lastFailures[phase] = summary
			return
		}
	}
	if _, err := db.CreateNotice(ctx.Context, store.Notice{ProjectID: projectID, Kind: "pr_watch_failing", Summary: summary, DataJSON: `{}`}); err == nil {
		lastFailures[phase] = summary
	}
}

func recordWatchRecovery(ctx context.Context, db *store.DB, projectID int64, phase string) error {
	var noticeID int64
	err := db.QueryRowContext(ctx, `SELECT id FROM inbox WHERE project_id=? AND task_id IS NULL AND kind='pr_watch_failing' AND summary LIKE ? ORDER BY id DESC LIMIT 1`, projectID, "Watch "+phase+" failed:%").Scan(&noticeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var recovered bool
	data := watchRecoveryData(phase, noticeID)
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE project_id=? AND kind='watch_phase_recovered' AND data_json=?)`, projectID, data).Scan(&recovered); err != nil {
		return err
	}
	if recovered {
		return nil
	}
	_, err = db.ExecContext(ctx, `INSERT INTO events(source,kind,project_id,data_json,received_at) VALUES('posse','watch_phase_recovered',?,?,?)`, projectID, data, time.Now().UnixMilli())
	return err
}

func watchRecoveryData(phase string, noticeID int64) string {
	return fmt.Sprintf(`{"phase":%q,"failure_notice_id":%d}`, phase, noticeID)
}

func watchContentionCause(err error) string {
	var causes []string
	var lockWait *fileLockWaitError
	if errors.As(err, &lockWait) {
		causes = append(causes, "timed out waiting for "+filepath.Base(lockWait.path))
	}
	if store.IsSQLiteBusy(err) {
		causes = append(causes, "SQLite busy")
	}
	return strings.Join(causes, "; ")
}

// watchReconcileBlockNoticeAfter is how long the watch's reconcile pass may
// keep not completing before the User is told why. Queue refill and stall
// detection run only inside a completed pass.
var watchReconcileBlockNoticeAfter = 2 * time.Minute

// trackWatchReconcileBlock records why the reconcile pass did not complete and
// raises one reconcile_blocked Notice per episode; a completed pass ends it.
func trackWatchReconcileBlock(ctx *axi.Context, db *store.DB, project store.Project, state *watchPassState, err error) {
	if err == nil {
		state.blockedSince = 0
		state.blockRaised = false
		return
	}
	visible := store.WithoutBusy(err)
	if visible == nil {
		visible = err
	}
	cause := truncate(visible.Error(), 240)
	if store.IsOnlyBusy(err) {
		cause = "database contention: " + cause
	}
	now := currentTime()
	if state.blockedSince == 0 {
		state.blockedSince = now
	}
	blockedFor := time.Duration(now-state.blockedSince) * time.Millisecond
	if state.blockRaised || blockedFor < watchReconcileBlockNoticeAfter {
		return
	}
	summary := fmt.Sprintf("Project reconciliation has not completed for %s, so queued Tasks are not admitted: %s", blockedFor.Round(time.Second), cause)
	data := marshalJSON(map[string]any{"since": state.blockedSince, "cause": cause})
	if _, createErr := db.CreateNotice(ctx.Context, store.Notice{ProjectID: project.ID, Kind: "reconcile_blocked", Summary: summary, DataJSON: data}); createErr != nil {
		fmt.Fprintf(ctx.ErrOut, "Watch could not raise the reconcile_blocked Notice for %s: %v\n", project.Name, createErr)
	} else {
		state.blockRaised = true
	}
}
