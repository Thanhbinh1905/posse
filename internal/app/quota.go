package app

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

type quotaExhaustion struct {
	Line   string
	Resets string
}

func (q quotaExhaustion) limit() string {
	if q.Resets != "" {
		return "resetting"
	}
	return "hard"
}

func (s *Service) handleTaskQuotaExhaustion(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, quota quotaExhaustion) (*store.Notice, error) {
	if task.Launches < 1 || !store.QuotaDecisionState(task.State) || task.State == store.StateNeedsDecision {
		return nil, nil
	}
	kind := taskKind(cfg, task)
	if _, err := db.TaskQuotaExhaustion(ctx, task.ID, task.Launches); err == nil {
		return nil, nil
	} else if !store.IsNotFound(err) {
		return nil, err
	}
	// A relaunch or teardown in flight owns the Task.
	if _, err := db.ActionByTask(ctx, task.ID); err == nil {
		return nil, nil
	} else if !store.IsNotFound(err) {
		return nil, err
	}
	record := store.QuotaExhaustion{TaskID: task.ID, Launch: task.Launches, Agent: kind, Profile: task.Profile, Line: quota.Line, Resets: quota.Resets}
	claimed, err := db.ClaimQuotaExhaustion(ctx, record, os.Getpid(), processAlive)
	if err != nil || !claimed {
		return nil, err
	}
	home, err := s.homePath()
	if err != nil {
		return nil, err
	}
	fallback := ""
	if profile, ok := cfg.Profiles[task.Profile]; ok {
		fallback = profile.Fallback
	}
	data := map[string]any{"launch": task.Launches, "agent": kind, "profile": task.Profile, "limit": quota.limit(), "line": quota.Line, "resets": quota.Resets, "fallback": fallback}
	reached := quotaReachedText(task.Profile, quota)
	// The outcome is recorded even when the relaunch consumed or canceled ctx.
	finish := func(status, detail string, notice store.Notice) (*store.Notice, error) {
		finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return db.FinishQuotaExhaustion(finishCtx, task.ID, task.Launches, os.Getpid(), status, fallback, detail, notice)
	}
	if fallback != "" {
		relaunched, relaunchErr := s.relaunchTaskAttempt(ctx, db, home, project, cfg, task, fallback, true)
		if relaunchErr == nil {
			data["worker"] = relaunched.Worker
			detail := fmt.Sprintf("%s; relaunched with fallback Profile %s in the same Sandbox", reached, fallback)
			notice := store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_quota", Summary: task.Title + ": " + detail, DataJSON: marshalJSON(data)}
			return finish("fallback", detail, notice)
		}
		data["relaunch_error"] = relaunchErr.Error()
		reached += fmt.Sprintf("; relaunch with fallback Profile %s failed: %v", fallback, relaunchErr)
	} else {
		reached += "; it has no fallback Profile"
	}
	notice := store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_quota", Summary: task.Title + ": " + reached, DataJSON: marshalJSON(data)}
	return finish("decision", reached, notice)
}

func quotaReachedText(profile string, quota quotaExhaustion) string {
	if quota.Resets != "" {
		return fmt.Sprintf("Profile %s hit a usage limit that resets %s (%q)", profile, quota.Resets, quota.Line)
	}
	return fmt.Sprintf("Profile %s ran out of quota (%q)", profile, quota.Line)
}
