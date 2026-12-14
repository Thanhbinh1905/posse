package app

import (
	"context"
	"encoding/json"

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
		if (task.State == store.StateDone && task.Type != "change") || task.State == store.StateFailed || task.State == store.StateLost {
			continue
		}
		pane, found := findAppPane(snapshot.Panes, task.PaneID, task.PaneLabel)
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

// relaunchInProgress reports a live relaunch of the Task. Its new agent can
// look idle before the relaunch prompt is typed, and a message typed then would
// interleave with that prompt.
func relaunchInProgress(ctx context.Context, db *store.DB, taskID int64) (bool, error) {
	intent, err := db.IntentByTask(ctx, taskID)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return intent.Command == "relaunch" && intentProcessAlive(intent), nil
}

func noticeIDs(notices []store.Notice) []int64 {
	ids := make([]int64, len(notices))
	for i, notice := range notices {
		ids[i] = notice.ID
	}
	return ids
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
