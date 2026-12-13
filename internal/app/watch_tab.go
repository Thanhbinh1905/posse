package app

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

var watchContentionObserved func(phase string)
var watchReconcileRecovered func()
var watchBeforeHandoffClaim func(ids []int64)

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
	if summary != lastFailures[phase] {
		_, _ = db.CreateNotice(ctx.Context, store.Notice{ProjectID: projectID, Kind: "pr_watch_failing", Summary: summary, DataJSON: `{}`})
		lastFailures[phase] = summary
	}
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
func trackWatchReconcileBlock(ctx *axi.Context, db *store.DB, project store.Project, err error) {
	if err == nil {
		block, readErr := db.ReconcileBlock(ctx.Context, project.ID)
		if readErr == nil && block.Since != 0 {
			readErr = db.ClearReconcileBlock(ctx.Context, project.ID)
		}
		if readErr != nil && !store.IsOnlyBusy(readErr) {
			fmt.Fprintf(ctx.ErrOut, "Watch could not clear the reconcile block for %s: %v\n", project.Name, readErr)
		}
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
	block, recordErr := db.RecordReconcileBlock(ctx.Context, project.ID, cause, now)
	if recordErr != nil {
		if !store.IsOnlyBusy(recordErr) {
			fmt.Fprintf(ctx.ErrOut, "Watch could not record the reconcile block for %s: %v\n", project.Name, recordErr)
		}
		return
	}
	blockedFor := time.Duration(now-block.Since) * time.Millisecond
	if block.NoticeRaised || blockedFor < watchReconcileBlockNoticeAfter {
		return
	}
	claimed, claimErr := db.ClaimReconcileBlockNotice(ctx.Context, project.ID)
	if claimErr != nil || !claimed {
		return
	}
	summary := fmt.Sprintf("Project reconciliation has not completed for %s, so queued Tasks are not admitted: %s", blockedFor.Round(time.Second), cause)
	data := marshalJSON(map[string]any{"since": block.Since, "cause": cause})
	if _, createErr := db.CreateNotice(ctx.Context, store.Notice{ProjectID: project.ID, Kind: "reconcile_blocked", Summary: summary, DataJSON: data}); createErr != nil {
		_ = db.ReleaseReconcileBlockNotice(ctx.Context, project.ID)
		fmt.Fprintf(ctx.ErrOut, "Watch could not raise the reconcile_blocked Notice for %s: %v\n", project.Name, createErr)
	}
}
