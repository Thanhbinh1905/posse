package app

import (
	"context"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/usage"
)

func taskUsageRecorder(db *store.DB, cfg config.Config) func(context.Context, store.Task) error {
	return func(ctx context.Context, task store.Task) error {
		return recordTaskUsage(ctx, db, task, cfg)
	}
}

func recordTaskUsage(ctx context.Context, db *store.DB, task store.Task, cfg config.Config) error {
	kind := task.AgentSessionKind
	if kind == "" {
		if plan, err := task.AdmittedPlan(); err == nil && plan != nil {
			kind = plan.Launch.Profile.Kind
		} else if profile, ok := cfg.Profiles[task.Profile]; ok {
			kind = profile.Kind
		}
	}
	sessionID := agentSessionID(kind, task.AgentSession)
	if sessionID == "" {
		return nil
	}
	counts := sessionTaskUsage(task, cfg)
	if !counts.Known {
		return nil
	}
	profileName := task.Profile
	identities, err := db.TaskLaunchIdentities(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, identity := range identities {
		if identity.LaunchNumber == max(task.Launches, 1) && identity.Profile != "" {
			profileName = identity.Profile
			break
		}
	}
	profile := cfg.Profiles[profileName]
	cost := counts.CostUSD
	if kind != "pi" {
		cost = pricedCost(counts, profile.Prices)
	}
	return db.RecordTaskLaunchUsage(ctx, store.TaskLaunchUsage{TaskID: task.ID, Launch: max(task.Launches, 1), SessionID: sessionID, SessionKind: kind, Input: counts.Input, Output: counts.Output, CacheRead: counts.CacheRead, CacheWrite: counts.CacheWrite, CostUSD: cost, Profile: profileName})
}

func recordProjectUsage(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	tasks, err := db.Tasks(ctx, project.ID, false)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if err := recordTaskUsage(ctx, db, task, cfg); err != nil {
			return err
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
