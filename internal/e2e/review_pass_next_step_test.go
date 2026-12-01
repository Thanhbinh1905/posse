//go:build e2e

package e2e

import (
	"context"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// requireReviewPassNextStep asserts that a passing Review Round of a done
// full-pipeline Change Task queued its Worker the validate-then-publish step
// and raised a Notice, then delivers it with one Watch poll.
func requireReviewPassNextStep(t *testing.T, f *prLifecycleFixture, leadEnv []string, dir string, change store.Task, want ...string) {
	t.Helper()
	ctx := context.Background()
	var messageID int64
	var body string
	if err := f.db.QueryRowContext(ctx, `SELECT id,body FROM messages WHERE task_id=? ORDER BY id DESC LIMIT 1`, change.ID).Scan(&messageID, &body); err != nil {
		t.Fatalf("no instruction reached Change Task %s after its Review Round passed: %v", taskIDOf(change), err)
	}
	for _, text := range append([]string{"posse validate test", "posse validate docs", "posse validate lint", "posse publish"}, want...) {
		if !strings.Contains(body, text) {
			t.Fatalf("next-step instruction lacks %q:\n%s", text, body)
		}
	}
	var notices int
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='candidate_validation_queued' AND json_extract(data_json,'$.message_id')=?`, change.ID, messageID).Scan(&notices); err != nil || notices != 1 {
		t.Fatalf("candidate_validation_queued Notices = %d, %v; want 1", notices, err)
	}
	deliverQueuedInstruction(t, f, leadEnv, dir, change, messageID)
}

// deliverQueuedInstruction delivers a queued instruction to the idle Worker of
// change with one Watch poll.
func deliverQueuedInstruction(t *testing.T, f *prLifecycleFixture, leadEnv []string, dir string, change store.Task, messageID int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := herdr.NewWithEnv("herdr", f.env).Run(ctx, "pane", "report-agent", change.PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
		t.Fatal(err)
	}
	if code, output := runReleaseCLI(t, f.binary, dir, setEnv(leadEnv, "POSSE_WATCH_TOKEN", ""), "watch", "--poll-only", "--timeout", "2500"); code != 0 {
		t.Fatalf("posse watch --poll-only: %d %s", code, output)
	}
	var status string
	if err := f.db.QueryRowContext(ctx, `SELECT status FROM messages WHERE id=?`, messageID).Scan(&status); err != nil || status != "delivered" {
		t.Fatalf("message %d is %q (%v) after one Watch poll, want delivered", messageID, status, err)
	}
}

// deliverReviewPassNextStep delivers the instruction the last passing Review
// Round queued to change, as the Watch does for an idle done Worker.
func deliverReviewPassNextStep(t *testing.T, f *prLifecycleFixture, leadEnv []string, dir string, change store.Task) {
	t.Helper()
	var messageID int64
	if err := f.db.QueryRowContext(context.Background(), `SELECT CAST(json_extract(data_json,'$.message_id') AS INTEGER) FROM notices WHERE task_id=? AND kind='candidate_validation_queued' ORDER BY id DESC LIMIT 1`, change.ID).Scan(&messageID); err != nil {
		t.Fatalf("no candidate_validation_queued Notice for %s: %v", taskIDOf(change), err)
	}
	deliverQueuedInstruction(t, f, leadEnv, dir, change, messageID)
}
