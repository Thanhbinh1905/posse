package app

import (
	"context"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/usage"
)

func TestProfilePricesAreExposedBySchema(t *testing.T) {
	f := newPreferenceSetFixture(t)
	output := runPreferenceSetCLI(t, f.service, 0, "config", "schema")
	for _, key := range []string{"profiles.<profile>.prices.input_per_million", "profiles.<profile>.prices.output_per_million", "profiles.<profile>.prices.cache_read_per_million", "profiles.<profile>.prices.cache_write_per_million"} {
		if !strings.Contains(output, key) {
			t.Errorf("config schema omits %s: %s", key, output)
		}
	}
}

func TestPricedCostRequiresEveryRateAndIncludesCachedTokens(t *testing.T) {
	rate := 2.0
	prices := config.ModelPrices{InputPerMillion: &rate, OutputPerMillion: &rate, CacheReadPerMillion: &rate, CacheWritePerMillion: &rate}
	counts := usage.Counts{Input: 10, Output: 20, CacheRead: 30, CacheWrite: 40, Known: true}
	cost := pricedCost(counts, prices)
	if cost == nil || *cost != 0.0002 {
		t.Fatalf("priced cost = %v, want 0.0002", cost)
	}
	prices.CacheWritePerMillion = nil
	if cost := pricedCost(counts, prices); cost != nil {
		t.Fatalf("cost with unknown cache-write rate = %v, want unknown", *cost)
	}
}

func TestTaskUsageTotalsPersistAcrossLaunches(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(ctx, f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	firstCost, secondCost := 0.01, 0.02
	for _, record := range []store.TaskLaunchUsage{
		{TaskID: task.ID, Launch: 1, SessionID: "pi-one", SessionKind: "pi", Input: 10, Output: 5, CacheRead: 2, CacheWrite: 1, CostUSD: &firstCost, Profile: "primary"},
		{TaskID: task.ID, Launch: 2, SessionID: "codex-two", SessionKind: "codex", Input: 20, Output: 6, CacheRead: 3, CacheWrite: 2, CostUSD: &secondCost, Profile: "backup"},
	} {
		if err := db.RecordTaskLaunchUsage(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	total, err := db.TaskUsageTotal(ctx, task.ID)
	if err != nil || !total.Known || !total.KnownCost || total.Input != 30 || total.Output != 11 || total.CacheRead != 5 || total.CacheWrite != 3 || total.CostUSD == nil || *total.CostUSD != 0.03 {
		t.Fatalf("Task usage total = %+v, err=%v", total, err)
	}
	if err := db.RecordTaskLaunchUsage(ctx, store.TaskLaunchUsage{TaskID: task.ID, Launch: 1, SessionID: "pi-one", SessionKind: "pi", Input: 10, Output: 5, CacheRead: 2, CacheWrite: 1, Profile: "primary"}); err != nil {
		t.Fatal(err)
	}
	total, err = db.TaskUsageTotal(ctx, task.ID)
	if err != nil || !total.Known || total.KnownCost || total.CostUSD != nil {
		t.Fatalf("unknown revised launch cost did not clear the previous amount: %+v, err=%v", total, err)
	}
}

func TestRecordTaskLaunchUsageSkipsUnchangedObservation(t *testing.T) {
	f := newWorkerFixture(t)
	ctx := context.Background()
	db, err := store.Open(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(ctx, f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	record := store.TaskLaunchUsage{TaskID: task.ID, Launch: 1, SessionID: "pi-one", SessionKind: "pi", Input: 10, Output: 5, Profile: "primary"}
	if err := db.RecordTaskLaunchUsage(ctx, record); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE task_launch_usage SET updated_at=1 WHERE task_id=?`, task.ID); err != nil {
		t.Fatal(err)
	}
	updatedAt := func() int64 {
		var value int64
		if err := db.QueryRowContext(ctx, `SELECT updated_at FROM task_launch_usage WHERE task_id=?`, task.ID).Scan(&value); err != nil {
			t.Fatal(err)
		}
		return value
	}
	if err := db.RecordTaskLaunchUsage(ctx, record); err != nil {
		t.Fatal(err)
	}
	if got := updatedAt(); got != 1 {
		t.Fatalf("unchanged usage observation rewrote the row: updated_at=%d", got)
	}
	record.Output = 6
	if err := db.RecordTaskLaunchUsage(ctx, record); err != nil {
		t.Fatal(err)
	}
	if got := updatedAt(); got == 1 {
		t.Fatal("changed usage observation was not recorded")
	}
}
