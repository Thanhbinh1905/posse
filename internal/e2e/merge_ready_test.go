//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// A done whose PR checks turn green raises exactly one merge_ready, under
// either autonomy.merge value; under ask it also raises the merge Decision.
func TestDoneTurningGreenRaisesOneMergeReadyPerAutonomy(t *testing.T) {
	t.Parallel()
	for _, autonomy := range []string{"ask", "auto"} {
		t.Run(autonomy, func(t *testing.T) {
			t.Parallel()
			f := newContractFixture(t, "pr")
			f.ok(t, f.repo, f.env, "config", "set", "autonomy.merge", autonomy, "--project", "shop")
			task := f.start(t, "t1", "change", "")
			head := f.commit(t, task, "ready.txt")
			f.publish(t, task)
			f.done(t, task, "--pr", "https://github.com/acme/shop/pull/17")
			f.state(t, "t1", "done")

			f.pendingChecks(t, head)
			for range 3 {
				f.show(t, "t1")
			}
			if notices, _ := f.mergeReady(t); notices != 0 {
				t.Fatalf("merge_ready raised while checks are pending: %d", notices)
			}

			f.forge(t, "OPEN", head, "")
			if !waitForCondition(15*time.Second, func() bool {
				f.show(t, "t1")
				notices, _ := f.mergeReady(t)
				return notices > 0
			}) {
				t.Fatal("green checks raised no merge_ready")
			}
			for range 3 {
				f.show(t, "t1")
			}
			notices, decisions := f.mergeReady(t)
			wantDecisions := 0
			if autonomy == "ask" {
				wantDecisions = 1
			}
			if notices != 1 || decisions != wantDecisions {
				t.Fatalf("autonomy.merge=%s: merge_ready Notices=%d Decisions=%d, want 1 and %d", autonomy, notices, decisions, wantDecisions)
			}
		})
	}
}

func (f *contractFixture) pendingChecks(t *testing.T, head string) {
	t.Helper()
	pull := map[string]any{
		"url": "https://github.com/acme/shop/pull/17", "state": "OPEN", "headRefOid": head, "baseRefName": "main",
		"mergeable": "MERGEABLE", "reviewDecision": "APPROVED",
		"statusCheckRollup": map[string]any{"state": "PENDING", "contexts": map[string]any{"nodes": []any{}}},
	}
	data, err := json.Marshal(map[string]any{"data": map[string]any{"repo1": map[string]any{"pr1": pull}}})
	if err != nil {
		t.Fatal(err)
	}
	contractWrite(t, f.ghState, string(data), 0600)
}

func (f *contractFixture) mergeReady(t *testing.T) (notices, decisions int) {
	t.Helper()
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE kind='merge_ready'`).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE kind='merge_ready' AND obsolete_at=0`).Scan(&decisions); err != nil {
		t.Fatal(err)
	}
	return notices, decisions
}
