package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/task"
)

const approvalWaitAfter = time.Minute

// raisePostureNotices is the daemon's Notice rule for active Tasks: it reads
// their postures and raises one Notice per fact. An exit is raised when its
// event is applied, so it only silences the other rules here.
func (s *Service) raisePostureNotices(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	rows, err := db.PostureRows(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.PaneID == "" {
			continue
		}
		var screen string
		switch row.Harness {
		case "codex":
			if open, readable := s.codexHookReviewPrompt(ctx, row.PaneID); open && readable {
				screen = "codex_hook_review"
			}
		case "claude":
			if !s.agentActive(ctx, row.PaneID) && s.claudeAccountPrompt(ctx, row.PaneID) {
				screen = "claude_account"
			}
		}
		if screen != "" {
			if err := db.RecordScreenWait(ctx, row.ID, row.PaneID, screen); err != nil {
				return err
			}
		}
	}
	rows, err = db.PostureRows(ctx, project.ID)
	if err != nil {
		return err
	}
	snapshot, snapshotErr := s.snapshot(ctx)
	now := time.Now()
	refused := s.refusalPass("quota", project.ID)
	failures := []error{raiseHungCommandNotices(ctx, db, project, duration(cfg.Defaults.StallAfter), now)}
	for _, row := range rows {
		// An unreadable worktree leaves the last change time in place.
		if err := s.refreshWorktreeChange(ctx, db, project, &row, now); errors.Is(err, context.DeadlineExceeded) {
			_ = s.recordWatchMaintenanceFailure(ctx, db, project, fmt.Errorf("reading the worktree of %s did not end within %s: %w", taskIDString(row.Seq), execgroup.Limit, err))
		}
		facts := task.Facts{
			Active: true, Reported: row.Declared != "", Done: row.Done(), Decision: row.Decision, Pending: row.Pending, Exited: row.Exited, UsageLimit: row.LimitID != 0,
			Turn: row.Turn, TurnAt: time.UnixMilli(row.TurnAt), Background: row.Turn == "turn_end" && harness.Background(row.TurnData),
			Last: row.Last, LastAt: time.UnixMilli(row.LastAt), WorktreeChangedAt: time.UnixMilli(row.LastProgressAt),
			StallAfter: duration(cfg.Defaults.StallAfter), IdleAfter: duration(cfg.Defaults.IdleAfter),
		}
		if err := s.raiseTaskPostureNotice(ctx, db, project, cfg, row, task.Postures(facts, now), snapshot, snapshotErr, now, refused); err != nil {
			failures = append(failures, fmt.Errorf("raise Notice for %s: %w", taskIDString(row.Seq), err))
		}
		if snapshotErr == nil {
			if err := s.raiseQueuedMessageNotice(ctx, db, project, row, snapshot, cfg, now); err != nil {
				failures = append(failures, fmt.Errorf("raise queued message Notice for %s: %w", taskIDString(row.Seq), err))
			}
		}
	}
	if snapshotErr != nil {
		failures = append(failures, fmt.Errorf("check queued message Notices: %w", snapshotErr))
	}
	return errors.Join(failures...)
}

func raiseHungCommandNotices(ctx context.Context, db *store.DB, project store.Project, stallAfter time.Duration, now time.Time) error {
	actions, err := db.Actions(ctx, project.ID)
	for _, action := range actions {
		quiet := now.Sub(time.UnixMilli(action.UpdatedAt)).Truncate(time.Second)
		if first, err := db.ActionByTask(ctx, action.TaskID); err != nil || first.ID != action.ID || quiet <= stallAfter || !action.OwnerAlive() {
			continue
		}
		id, command := noticeTaskID(ctx, db, project.ID, action.TaskID), strings.Replace(action.Command, "teardown", "close", 1)
		stop := fmt.Sprintf("end it with `kill %d` and it can run again", action.ProcessID)
		if action.ProcessID == os.Getpid() {
			stop = fmt.Sprintf("its process is the Posse daemon, which serves every Project: ask the User before you end it with `kill %d`, then start it with `posse up --instructions`", action.ProcessID)
		}
		_, raiseErr := db.RaiseNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: action.TaskID, Kind: "task_stuck", Summary: fmt.Sprintf("%s: `posse %s` has been running for %s without progress. Run `posse status %s`; if the command is stuck, %s", id, command, quiet, id, stop), DataJSON: `{"posture":"stalled"}`, CreatedAt: now.UnixMilli()}, fmt.Sprintf("command:%d:%d", action.ID, action.UpdatedAt))
		err = errors.Join(err, raiseErr)
	}
	return err
}

func (s *Service) approvalPromptResolved(ctx context.Context, row store.PostureRow, snapshot herdr.Snapshot, snapshotErr error) bool {
	if row.Harness == "codex" && row.LastData == `{"screen":"codex_hook_review"}` {
		open, readable := s.codexHookReviewPrompt(ctx, row.PaneID)
		return readable && !open
	}
	if snapshotErr != nil || row.PaneID == "" {
		return false
	}
	pane, found := paneByID(snapshot.Panes, row.PaneID)
	return found && pane.AgentStatus == "working"
}

func (s *Service) raiseTaskPostureNotice(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, row store.PostureRow, postures []string, snapshot herdr.Snapshot, snapshotErr error, now time.Time, refused refusals) error {
	notice := store.Notice{ProjectID: project.ID, TaskID: row.ID, CreatedAt: now.UnixMilli(), DataJSON: "{}"}
	var key string
	switch {
	case slices.Contains(postures, task.Exited):
		return nil
	case slices.Contains(postures, task.UsageLimited):
		// Pi and OpenCode may still retry inside an open turn, and Pi's error text
		// follows the bare 429. OpenCode also waits hours for a reset, which is no retry.
		retries := row.LimitSource == "pi" || row.LimitSource == "opencode" && harness.NextRetry(row.LimitData).Sub(now) <= duration(cfg.Defaults.StallAfter)
		if retries && row.Turn == "turn_start" && now.Sub(time.UnixMilli(row.LastAt)) <= duration(cfg.Defaults.StallAfter) {
			return nil
		}
		return s.raiseQuotaNotice(ctx, db, project, cfg, row, refused)
	case slices.Contains(postures, task.WaitingForUser):
		// An account or login screen never clears without the User.
		userOnly := strings.Contains(row.LastData, `"claude_`)
		if row.ApprovalID == 0 || !userOnly && now.Sub(time.UnixMilli(row.LastAt)) < approvalWaitAfter || s.approvalPromptResolved(ctx, row, snapshot, snapshotErr) {
			return nil
		}
		notice.Kind, notice.Summary, key = "task_approval_wait", row.Title+" waits for an approval in its pane", fmt.Sprint(row.ApprovalID)
		switch row.LastData {
		case `{"screen":"codex_hook_review"}`:
			notice.Summary = row.Title + " waits on Codex hook review in pane " + row.PaneID
		case `{"screen":"claude_login"}`:
			notice.Summary = row.Title + " cannot sign in to Claude in pane " + row.PaneID + ". Ask the User to run `/login`, then send the Worker a message"
		case `{"screen":"claude_account"}`:
			notice.Summary = row.Title + " is stopped on Claude's account prompt in pane " + row.PaneID + ". Run `posse relaunch " + taskIDString(row.Seq) + "`"
		}
	case slices.Contains(postures, task.Stalled):
		notice.Kind, notice.Summary, key = "task_stuck", row.Title+" is stalled: no event or worktree change for "+cfg.Defaults.StallAfter, fmt.Sprintf("%s:%d", task.Stalled, row.LastID)
		notice.DataJSON = `{"posture":"stalled"}`
	case slices.Contains(postures, task.IdleWithoutReport):
		notice.Kind, notice.Summary, key = "task_stuck", row.Title+" ended its turn without a done, ask or fail Signal", fmt.Sprintf("%s:%d", task.IdleWithoutReport, row.TurnID)
		notice.DataJSON = `{"posture":"idle_without_report"}`
	default:
		return nil
	}
	if row.ProviderError != "" && notice.Kind == "task_stuck" {
		notice.Summary += "; last provider error: " + row.ProviderError
	}
	_, err := db.RaiseNotice(ctx, notice, key)
	return err
}

func (s *Service) raiseQueuedMessageNotice(ctx context.Context, db *store.DB, project store.Project, row store.PostureRow, snapshot herdr.Snapshot, cfg config.Config, now time.Time) error {
	message, err := db.OldestQueuedMessage(ctx, row.ID)
	if store.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if now.Sub(time.UnixMilli(message.CreatedAt)) < duration(cfg.Defaults.StallAfter) {
		return nil
	}
	reported, err := db.HasMessageDeliveryNoticeSince(ctx, project.ID, row.ID, message.CreatedAt)
	if err != nil || reported {
		return err
	}
	task, err := db.TaskByID(ctx, project.ID, row.ID)
	if err != nil {
		return err
	}
	pane, found, err := s.findTaskPane(ctx, snapshot, task)
	if err != nil {
		return err
	}
	reason := "its Worker pane is missing"
	if found {
		if pane.AgentStatus != "idle" && pane.AgentStatus != "done" || pane.Focused || snapshot.FocusedPaneID == pane.PaneID {
			return nil
		}
		reason = "its Worker pane is idle and unfocused"
	}
	notice := store.Notice{ProjectID: project.ID, TaskID: row.ID, Kind: "task_stuck", Summary: fmt.Sprintf("%s has not received its message for %s: %s. Run `posse status %s --full` to inspect delivery", taskIDString(row.Seq), cfg.Defaults.StallAfter, reason, taskIDString(row.Seq)), DataJSON: `{"posture":"message_delivery"}`, CreatedAt: now.UnixMilli()}
	_, err = db.RaiseNotice(ctx, notice, fmt.Sprintf("message_delivery_wait:%d", message.ID))
	return err
}

func (s *Service) refreshWorktreeChange(ctx context.Context, db *store.DB, project store.Project, row *store.PostureRow, now time.Time) error {
	directory := project.IsDirectory()
	if !directory {
		members, err := db.TaskRepos(ctx, row.ID)
		if err != nil {
			return err
		}
		directory = len(members) == 0
	}
	ctx, cancel := context.WithTimeout(ctx, execgroup.Limit)
	defer cancel()
	state, err := s.Progress.WorktreeFingerprint(ctx, row.WorktreePath, directory)
	if err != nil {
		return err
	}
	if hash := fmt.Sprintf("%x", sha256.Sum256([]byte(state))); hash != row.LastWorktreeHash {
		row.LastWorktreeHash, row.LastProgressAt = hash, now.UnixMilli()
		return db.UpdateProgress(ctx, row.ID, hash, row.LastProgressAt)
	}
	return nil
}
