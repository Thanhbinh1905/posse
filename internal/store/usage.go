package store

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"
)

type TaskLaunchUsage struct {
	TaskID      int64    `json:"task_id"`
	Launch      int      `json:"launch"`
	SessionID   string   `json:"session_id"`
	SessionKind string   `json:"session_kind"`
	Input       int64    `json:"input_tokens"`
	Output      int64    `json:"output_tokens"`
	CacheRead   int64    `json:"cache_read_tokens"`
	CacheWrite  int64    `json:"cache_write_tokens"`
	CostUSD     *float64 `json:"cost_usd"`
	Profile     string   `json:"profile"`
}

type TaskUsageTotal struct {
	Input      int64    `json:"input_tokens"`
	Output     int64    `json:"output_tokens"`
	CacheRead  int64    `json:"cache_read_tokens"`
	CacheWrite int64    `json:"cache_write_tokens"`
	CostUSD    *float64 `json:"cost_usd"`
	KnownCost  bool     `json:"known_cost"`
	Known      bool     `json:"known"`
}

func (db *DB) RecordTaskLaunchUsage(ctx context.Context, record TaskLaunchUsage) error {
	if record.TaskID < 1 || record.Launch < 1 || record.SessionID == "" || record.SessionKind == "" || record.Input < 0 || record.Output < 0 || record.CacheRead < 0 || record.CacheWrite < 0 || record.CostUSD != nil && (*record.CostUSD < 0 || math.IsNaN(*record.CostUSD) || math.IsInf(*record.CostUSD, 0)) {
		return fmt.Errorf("invalid Task launch usage")
	}
	result, err := db.ExecContext(ctx, `INSERT INTO task_launch_usage(task_id,launch,session_id,session_kind,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,cost_usd,profile,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(task_id,launch,session_id) DO UPDATE SET input_tokens=MAX(task_launch_usage.input_tokens,excluded.input_tokens),output_tokens=MAX(task_launch_usage.output_tokens,excluded.output_tokens),cache_read_tokens=MAX(task_launch_usage.cache_read_tokens,excluded.cache_read_tokens),cache_write_tokens=MAX(task_launch_usage.cache_write_tokens,excluded.cache_write_tokens),cost_usd=CASE WHEN excluded.cost_usd IS NULL THEN NULL ELSE MAX(COALESCE(task_launch_usage.cost_usd,0),excluded.cost_usd) END,profile=excluded.profile,updated_at=excluded.updated_at
		WHERE excluded.input_tokens>task_launch_usage.input_tokens OR excluded.output_tokens>task_launch_usage.output_tokens OR excluded.cache_read_tokens>task_launch_usage.cache_read_tokens OR excluded.cache_write_tokens>task_launch_usage.cache_write_tokens
			OR (CASE WHEN excluded.cost_usd IS NULL THEN NULL ELSE MAX(COALESCE(task_launch_usage.cost_usd,0),excluded.cost_usd) END) IS NOT task_launch_usage.cost_usd OR excluded.profile IS NOT task_launch_usage.profile`, record.TaskID, record.Launch, record.SessionID, record.SessionKind, record.Input, record.Output, record.CacheRead, record.CacheWrite, record.CostUSD, record.Profile, time.Now().UnixMilli())
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return err
	}
	return db.PersistTask(ctx, record.TaskID)
}

func (db *DB) TaskLaunchUsages(ctx context.Context, taskID int64) ([]TaskLaunchUsage, error) {
	rows, err := db.QueryContext(ctx, `SELECT task_id,launch,session_id,session_kind,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,cost_usd,profile FROM task_launch_usage WHERE task_id=? ORDER BY launch,session_id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []TaskLaunchUsage
	for rows.Next() {
		var row TaskLaunchUsage
		var cost sql.NullFloat64
		if err := rows.Scan(&row.TaskID, &row.Launch, &row.SessionID, &row.SessionKind, &row.Input, &row.Output, &row.CacheRead, &row.CacheWrite, &cost, &row.Profile); err != nil {
			return nil, err
		}
		if cost.Valid {
			row.CostUSD = &cost.Float64
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

func (db *DB) TaskUsageTotal(ctx context.Context, taskID int64) (TaskUsageTotal, error) {
	var total TaskUsageTotal
	var cost sql.NullFloat64
	var unknown, records int
	err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens),0),COALESCE(SUM(output_tokens),0),COALESCE(SUM(cache_read_tokens),0),COALESCE(SUM(cache_write_tokens),0),SUM(cost_usd),COALESCE(SUM(CASE WHEN cost_usd IS NULL THEN 1 ELSE 0 END),0),COUNT(*) FROM task_launch_usage WHERE task_id=?`, taskID).Scan(&total.Input, &total.Output, &total.CacheRead, &total.CacheWrite, &cost, &unknown, &records)
	if err != nil {
		return TaskUsageTotal{}, err
	}
	total.Known = records > 0
	if unknown == 0 && cost.Valid {
		total.CostUSD = &cost.Float64
		total.KnownCost = true
	}
	return total, nil
}
