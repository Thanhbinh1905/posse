package app

import (
	"context"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
)

func queueDeliveredValidationFix(t *testing.T, fixture *prMergeFixture) {
	t.Helper()
	result, err := fixture.db.QueueValidationFixInstruction(context.Background(), fixture.task.ID, "gate", fixture.headSHA, "gate:continuity", "Fix the failed Gate")
	if err != nil || !result.Queued {
		t.Fatalf("queue fix instruction = %#v, %v", result, err)
	}
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE messages SET status='delivered',delivered_at=created_at WHERE id=?`, result.MessageID); err != nil {
		t.Fatal(err)
	}
}

func TestGateAndCIFailuresForOneHeadDeliverAsOneInstruction(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", stateWorking)
	ctx := context.Background()
	gate, err := fixture.db.QueueValidationFixInstruction(ctx, fixture.task.ID, "gate", fixture.headSHA, "gate:1", "Gate command failed with exit 1")
	if err != nil || !gate.Queued {
		t.Fatalf("queue Gate fix = %#v, %v", gate, err)
	}
	ci, err := fixture.db.QueueValidationFixInstruction(ctx, fixture.task.ID, "ci", fixture.headSHA, "ci:unit", "CI check unit failed")
	if err != nil || !ci.Queued || !ci.Coalesced || ci.MessageID != gate.MessageID {
		t.Fatalf("queue CI fix = %#v, %v", ci, err)
	}
	fake := fixture.service.Herdr.(*herdr.Fake)
	if err := fixture.service.deliverQueuedMessages(ctx, fixture.db, fixture.project, fake.SnapshotValue); err != nil {
		t.Fatalf("deliver coalesced instruction: %v", err)
	}
	var messageCount int
	var body, status, deliveredText string
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*),MIN(body),MIN(status) FROM messages WHERE task_id=?`, fixture.task.ID).Scan(&messageCount, &body, &status); err != nil {
		t.Fatal(err)
	}
	for _, call := range fake.Calls {
		if call.Method == "agent.prompt" {
			deliveredText, _ = call.Params["text"].(string)
		}
	}
	if messageCount != 1 || status != "delivered" || fake.CallCount("agent.prompt") != 1 || !strings.Contains(body, "Gate command failed") || !strings.Contains(body, "CI check unit failed") || !strings.Contains(deliveredText, "Gate command failed") || !strings.Contains(deliveredText, "CI check unit failed") {
		t.Fatalf("Gate and CI were not delivered together: messages=%d status=%q prompts=%d body=%q delivered=%q", messageCount, status, fake.CallCount("agent.prompt"), body, deliveredText)
	}
}
