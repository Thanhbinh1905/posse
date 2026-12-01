package app

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/usage"
)

type taskUsageObservation struct {
	kind      string
	sessionID string
	counts    usage.Counts
}

func taskUsageRecorder(db *store.DB, cfg config.Config) func(context.Context, store.Task) error {
	return func(ctx context.Context, task store.Task) error {
		_, err := recordTaskUsage(ctx, db, task, cfg)
		return err
	}
}

func recordTaskUsage(ctx context.Context, db *store.DB, task store.Task, cfg config.Config) (taskUsageObservation, error) {
	kind := task.AgentSessionKind
	if kind == "" {
		if plan, err := task.AdmittedPlan(); err == nil && plan != nil {
			kind = plan.Launch.Profile.Kind
		} else if profile, ok := cfg.Profiles[task.Profile]; ok {
			kind = profile.Kind
		}
	}
	sessionID := agentSessionID(kind, task.AgentSession)
	observation := taskUsageObservation{kind: kind, sessionID: sessionID}
	if sessionID == "" {
		return observation, nil
	}
	observation.counts = sessionTaskUsage(task, cfg)
	if !observation.counts.Known {
		return observation, nil
	}
	profileName := task.Profile
	identities, err := db.TaskLaunchIdentities(ctx, task.ID)
	if err != nil {
		return taskUsageObservation{}, err
	}
	for _, identity := range identities {
		if identity.LaunchNumber == max(task.Launches, 1) && identity.Profile != "" {
			profileName = identity.Profile
			break
		}
	}
	profile := cfg.Profiles[profileName]
	cost := observation.counts.CostUSD
	if kind != "pi" {
		cost = pricedCost(observation.counts, profile.Prices)
	}
	if err := db.RecordTaskLaunchUsage(ctx, store.TaskLaunchUsage{TaskID: task.ID, Launch: max(task.Launches, 1), SessionID: sessionID, SessionKind: kind, Input: observation.counts.Input, Output: observation.counts.Output, CacheRead: observation.counts.CacheRead, CacheWrite: observation.counts.CacheWrite, CostUSD: cost, Profile: profileName}); err != nil {
		return taskUsageObservation{}, err
	}
	return observation, nil
}

func (s *Service) evaluateBudgets(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	tasks, err := db.Tasks(ctx, project.ID, false)
	if err != nil {
		return err
	}
	localDay := time.Now().Format(time.DateOnly)
	for _, task := range tasks {
		plan, _ := task.AdmittedPlan()
		taskLimit := cfg.Budget.TaskTokens
		if plan != nil && plan.Version >= 7 {
			taskLimit = plan.BudgetTokens
		}
		observation, err := recordTaskUsage(ctx, db, task, cfg)
		if err != nil {
			return err
		}
		if observation.sessionID == "" || !observation.counts.Known || taskLimit <= 0 && cfg.Budget.DailyTokens <= 0 {
			continue
		}
		tokens := observation.counts.Input + observation.counts.Output + observation.counts.CacheRead + observation.counts.CacheWrite
		taskTotal, dailyTotal, err := db.RecordTaskBudgetUsage(ctx, project.ID, task.ID, max(task.Launches, 1), observation.sessionID, observation.kind, localDay, tokens)
		if err != nil {
			return err
		}
		if taskLimit > 0 && taskTotal > taskLimit {
			if err := recordBudgetCrossing(ctx, db, project, task, "task", fmt.Sprint(task.ID), taskTotal, taskLimit); err != nil {
				return err
			}
		}
		if cfg.Budget.DailyTokens > 0 && dailyTotal > cfg.Budget.DailyTokens {
			if err := recordBudgetCrossing(ctx, db, project, task, "daily", localDay, dailyTotal, cfg.Budget.DailyTokens); err != nil {
				return err
			}
		}
	}
	return nil
}

func pricedCost(counts usage.Counts, prices config.ModelPrices) *float64 {
	rates := []*float64{prices.InputPerMillion, prices.OutputPerMillion, prices.CacheReadPerMillion, prices.CacheWritePerMillion}
	for _, rate := range rates {
		if rate == nil || *rate < 0 {
			return nil
		}
	}
	cost := float64(counts.Input)*(*rates[0]) + float64(counts.Output)*(*rates[1]) + float64(counts.CacheRead)*(*rates[2]) + float64(counts.CacheWrite)*(*rates[3])
	cost /= 1_000_000
	return &cost
}

func recordBudgetCrossing(ctx context.Context, db *store.DB, project store.Project, task store.Task, scope, key string, usage, limit int64) error {
	data, err := json.Marshal(map[string]any{"scope": scope, "scope_key": key, "usage_tokens": usage, "limit_tokens": limit})
	if err != nil {
		return err
	}
	summary := fmt.Sprintf("Task %s exceeded its token budget (%d of %d tokens)", taskIDString(task.Seq), usage, limit)
	if scope == "daily" {
		summary = fmt.Sprintf("Project daily token budget exceeded (%d of %d tokens; observed while tracking Task %s)", usage, limit, taskIDString(task.Seq))
	}
	_, err = db.CreateBudgetCrossingNotice(ctx, project.ID, task.ID, scope, key, summary, string(data))
	return err
}
