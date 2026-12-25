package app

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/store"
)

// A Claude limit that names no model covers every model on the account.
var claudeAccountLimit = regexp.MustCompile(`(?i)hit your (?:(?:session|5-hour|weekly|usage) )?limit`)

func (s *Service) raiseQuotaNotice(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, row store.PostureRow, refused refusals) error {
	key := fmt.Sprint(row.LimitID)
	if exists, err := db.NoticeOnceExists(ctx, row.ID, "task_quota", key); err != nil || exists {
		return err
	}
	pending, err := db.ActionByTask(ctx, row.ID)
	if err != nil && !store.IsNotFound(err) || err == nil && refused.recent(key) {
		return err
	}
	task, err := db.TaskByID(ctx, project.ID, row.ID)
	if err != nil || task.Launches != row.Launches || task.State != store.StateActive || task.Declared == "ask" || task.Declared == "paused" {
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
	// Profile arguments are the only per-Profile way to reach another Claude account.
	sameAccount := row.LimitSource == "claude" && claudeAccountLimit.MatchString(line) && cfg.Profiles[fallback].Kind == "claude" && slices.Equal(cfg.Profiles[fallback].Args, cfg.Profiles[task.Profile].Args)
	switch {
	case fallback == "":
		reached += "; it has no fallback Profile"
	case sameAccount:
		// Claude Code continues at the reset by itself only while this process lives,
		// and not from its limit menu, which it opens for a reset over a day away.
		reached += fmt.Sprintf("; fallback Profile %s uses the same Claude account, so it was not started and the Worker keeps its pane. Claude Code continues there by itself shortly after the reset; if the pane shows Claude's limit menu instead, choose \"Wait here, then continue automatically\". After you switch the Claude account, or if it has not continued, run `posse relaunch %s`", fallback, taskIDString(task.Seq))
	case pending.ID != 0:
		reached += fmt.Sprintf("; fallback Profile %s could not start, because %s is still running. After it ends, run `posse relaunch %s --profile %s`", fallback, pending.Command, taskIDString(task.Seq), fallback)
	default:
		home, err := s.homePath()
		if err != nil {
			return err
		}
		relaunched, err := s.relaunchTaskAttempt(ctx, db, home, project, cfg, task, fallback, true, row.LimitID, 0)
		switch {
		case (cli.Is(err, "intent_active", "store_busy") || errors.Is(err, store.ErrStateRace)) && refused.recent(key):
			return nil
		case err != nil:
			data["relaunch_error"] = err.Error()
			reached += fmt.Sprintf("; relaunch with fallback Profile %s failed: %s", fallback, err)
		default:
			kind = "quota_fallback"
			data["worker"] = relaunched.Worker
			reached += fmt.Sprintf("; relaunched with fallback Profile %s in the same Sandbox", fallback)
		}
	}
	if pending.ID != 0 && (fallback == "" || sameAccount) {
		reached += "; " + pending.Command + " is still running"
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	notice := store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: kind, Summary: task.Title + ": " + reached, DataJSON: marshalJSON(data), CreatedAt: time.Now().UnixMilli()}
	_, err = db.RaiseNotice(finishCtx, notice, key)
	return err
}
