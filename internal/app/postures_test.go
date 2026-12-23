package app

import (
	"context"
	"errors"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestApprovalPromptDecision(t *testing.T) {
	for _, tc := range []struct {
		text                 string
		fail, open, readable bool
	}{
		{"Hooks need review", false, true, true}, {"Working", false, false, true}, {"", true, false, false},
	} {
		fake := herdr.NewFake()
		fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "p", Agent: "codex"}}}
		fake.Results["pane.read"] = []byte(`{"read":{"text":"` + tc.text + `"}}`)
		if tc.fail {
			fake.Errors["pane.read"] = errors.New("pane read failed")
		}
		service := &Service{Herdr: fake}
		if open, readable := service.codexHookReviewPrompt(context.Background(), "p"); open != tc.open || readable != tc.readable || service.approvalPromptResolved(context.Background(), store.PostureRow{Task: store.Task{Harness: "codex", PaneID: "p"}, LastData: `{"screen":"codex_hook_review"}`}, fake.SnapshotValue, nil) != (!open && readable) {
			t.Fatalf("open=%t readable=%t", open, readable)
		}
	}
}
