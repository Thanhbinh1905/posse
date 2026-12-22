package app

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) raiseQuotaNotice(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, row store.PostureRow) error {
	key := fmt.Sprint(row.LimitID)
	if exists, err := db.NoticeOnceExists(ctx, row.ID, "task_quota", key); err != nil || exists {
		return err
	}
	if _, err := db.ActionByTask(ctx, row.ID); err == nil {
		return nil
	} else if !store.IsNotFound(err) {
		return err
	}
	task, err := db.TaskByID(ctx, project.ID, row.ID)
	if err != nil || task.Launches != row.Launches || task.State != store.StateActive || task.Declared == "ask" {
		return err
	}
	line, resets := harness.UsageLimit(row.LimitSource, row.LimitData)
	limit := "hard"
	reached := fmt.Sprintf("Profile %s ran out of quota (%q)", task.Profile, line)
	if resets != "" {
		limit = "resetting"
		reached = fmt.Sprintf("Profile %s hit a usage limit that resets %s (%q)", task.Profile, resets, line)
	}
	fallback := cfg.Profiles[task.Profile].Fallback
	data := map[string]any{"launch": task.Launches, "agent": taskKind(cfg, task), "profile": task.Profile, "limit": limit, "line": line, "resets": resets, "fallback": fallback}
	kind := "task_quota"
	if fallback == "" {
		reached += "; it has no fallback Profile"
	} else {
		home, err := s.homePath()
		if err != nil {
			return err
		}
		relaunched, err := s.relaunchTaskAttempt(ctx, db, home, project, cfg, task, fallback, true, row.LimitID, 0)
		switch {
		case cli.Is(err, "intent_active", "store_busy"), errors.Is(err, store.ErrStateRace):
			return nil
		case err != nil:
			data["relaunch_error"] = err.Error()
			reached += fmt.Sprintf("; relaunch with fallback Profile %s failed: %v", fallback, err)
		default:
			kind = "quota_fallback"
			data["worker"] = relaunched.Worker
			reached += fmt.Sprintf("; relaunched with fallback Profile %s in the same Sandbox", fallback)
		}
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	notice := store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: kind, Summary: task.Title + ": " + reached, DataJSON: marshalJSON(data), CreatedAt: time.Now().UnixMilli()}
	_, err = db.RaiseNotice(finishCtx, notice, key)
	return err
}
