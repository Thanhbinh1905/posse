package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// leadNoticeDelivery returns the Notice delivery mode of the Lead's running
// kind, or prompt when the config cannot be read.
func (s *Service) leadNoticeDelivery(project store.Project, kind string) string {
	home, err := s.homePath()
	if err != nil {
		return config.NoticeDeliveryPrompt
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return config.NoticeDeliveryPrompt
	}
	return noticeDelivery(cfg.Kinds[kind])
}

func (s *Service) deliverQueuedMessages(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot) error {
	home, err := s.homePath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return err
	}
	return s.deliverQueuedMessagesWithConfig(ctx, db, project, snapshot, cfg)
}

func (s *Service) deliverQueuedMessagesWithConfig(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot, cfg config.Config) error {
	if err := db.ReleaseExpiredDeliveryClaims(ctx, currentTime()-deliveryClaimTimeout.Milliseconds()); err != nil {
		return err
	}
	if _, err := s.raiseExpiredMessageDeliveryNotices(ctx, db, project); err != nil {
		return err
	}
	taskIDs, err := db.QueuedMessageTaskIDs(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, taskID := range taskIDs {
		active, err := db.HasDeliveryInProgress(ctx, taskID, currentTime()-deliveryClaimTimeout.Milliseconds())
		if err != nil {
			return err
		}
		if active {
			continue
		}
		if relaunching, err := relaunchInProgress(ctx, db, taskID); err != nil {
			return err
		} else if relaunching {
			continue
		}
		message, err := db.OldestQueuedMessage(ctx, taskID)
		if err == store.ErrNotFound {
			continue
		}
		if err != nil {
			return err
		}
		task, err := db.TaskByID(ctx, project.ID, taskID)
		if err != nil {
			return err
		}
		if task.Declared == "fail" {
			continue
		}
		pane, found, err := s.findTaskPane(ctx, snapshot, task)
		if err != nil {
			return err
		}
		if !found {
			continue
		}
		pane, _, err = s.piCompactingPane(ctx, pane)
		if err != nil {
			return err
		}
		if message.WaitForIdle && canSteerPane(task, pane, snapshot, cfg, false) {
			message, err = db.OldestSteerableQueuedMessage(ctx, task.ID)
			if store.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if queuedMessageReason(task, message, pane, snapshot, cfg, false) != "" {
			continue
		}
		if _, _, err := s.deliverClaimedMessage(ctx, db, task, message, pane.PaneID, cfg, false); err != nil {
			return err
		}
	}
	return nil
}

// refusalWait outlasts the daemon giving up on an abandoned command and is shorter than the default stall_after.
const reopenAttempts, refusalWait = 3, 10 * time.Minute

// refusals times the refusals of one kind of step. Each pass keeps only those
// it sees again, so any other outcome restarts their clock.
type refusals struct{ prior, seen map[string]int64 }

func (s *Service) refusalPass(kind string, projectID int64) refusals {
	seen := map[string]int64{}
	previous, _ := s.refused.Swap(fmt.Sprint(kind, projectID), seen)
	prior, _ := previous.(map[string]int64)
	return refusals{prior, seen}
}

func (r refusals) recent(refusal string) bool {
	r.seen[refusal] = cmp.Or(r.prior[refusal], currentTime())
	return currentTime()-r.seen[refusal] < refusalWait.Milliseconds()
}

// workerClosed reports a Task whose pane is gone or holds only its shell. Herdr
// can still name the agent of a pane after its process exits.
func (s *Service) workerClosed(ctx context.Context, snapshot herdr.Snapshot, task store.Task) (bool, error) {
	pane, found, err := s.findTaskPane(ctx, snapshot, task)
	if err != nil || !found {
		return err == nil, err
	}
	group, err := s.paneAgentGroup(ctx, pane.PaneID)
	return err == nil && group == 0, err
}

// reopenDoneWorkers brings back the closed Worker of a done Task that has a
// queued message, which the next pass delivers. A message gets a bounded number
// of attempts and then one Notice.
func (s *Service) reopenDoneWorkers(ctx context.Context, db *store.DB, home string, project store.Project, cfg config.Config) error {
	refused := s.refusalPass("reopen", project.ID)
	taskIDs, err := db.QueuedMessageTaskIDs(ctx, project.ID)
	if err != nil || project.IsDown() {
		return err
	}
	for _, taskID := range taskIDs {
		task, err := db.TaskByID(ctx, project.ID, taskID)
		if err != nil {
			return err
		}
		if !task.Done() || task.Merged() || task.ReportDigest != "" {
			continue
		}
		snapshot, err := s.snapshot(ctx)
		if err != nil {
			return err
		}
		if _, open := leadWorkspace(snapshot, project); !open {
			return nil
		}
		if pane, found := findTaskPane(snapshot.Panes, task); found && (pane.Focused || snapshot.FocusedPaneID == pane.PaneID) {
			continue
		}
		if closed, err := s.workerClosed(ctx, snapshot, task); err != nil {
			return err
		} else if !closed {
			continue
		}
		messageID, failures, err := db.ReopenAttempts(ctx, task.ID)
		if store.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		key := fmt.Sprintf("reopen_failed:%d", messageID)
		if raised, err := db.NoticeOnceExists(ctx, task.ID, "task_stuck", key); err != nil {
			return err
		} else if raised {
			continue
		}
		cause := errors.New("every attempt was interrupted")
		if failures < reopenAttempts {
			_, cause = s.relaunchTaskAttempt(ctx, db, home, project, cfg, task, "", false, 0, messageID)
			if cause == nil || ctx.Err() != nil {
				continue
			}
			// A refusal that clears by itself is quiet until passes have seen it unchanged for refusalWait.
			recent := refused.recent(key + cause.Error())
			if recent && (errors.Is(cause, store.ErrStateRace) || cli.Is(cause, "intent_active", "store_busy", "state_changed")) {
				continue
			}
			// A refusal before the relaunch began records no attempt.
			_, failed, err := db.ReopenAttempts(ctx, task.ID)
			if store.IsNotFound(err) || err == nil && (failed == failures && recent && store.IsOnlyBusy(cause) || failed > failures && failed < reopenAttempts) {
				continue
			}
			if err != nil {
				return err
			}
		}
		id := taskIDString(task.Seq)
		if _, err := db.RaiseNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_stuck", Summary: fmt.Sprintf("%s has a queued message, but Posse could not reopen its Worker: %v. Fix the cause, then run `posse relaunch %s`", id, cause, id), DataJSON: `{"posture":"message_delivery"}`, CreatedAt: currentTime()}, key); err != nil {
			return err
		}
	}
	return nil
}

// relaunchInProgress reports a live relaunch of the Task. Its new agent can
// look idle before the relaunch prompt is typed, and a message typed then would
// interleave with that prompt.
func relaunchInProgress(ctx context.Context, db *store.DB, taskID int64) (bool, error) {
	intent, err := db.ActionByTask(ctx, taskID)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return intent.Command == "relaunch" && intent.OwnerAlive(), nil
}

func noticeRows(ctx context.Context, db *store.DB, notices []store.Notice) []noticeSummary {
	rows := make([]noticeSummary, 0, len(notices))
	for _, notice := range notices {
		rows = append(rows, noticeSummary{ID: notice.ID, Task: noticeTaskID(ctx, db, notice.ProjectID, notice.TaskID), Name: noticeTaskName(ctx, db, notice.ProjectID, notice.TaskID), Kind: notice.Kind, Summary: notice.Summary})
	}
	return rows
}

func marshalJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(data)
}
