package app

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

func discardedTaskRefNoLongerNeeded(ctx context.Context, db *store.DB, selected store.Task, cause error) (bool, error) {
	if !isMissingGitRef(cause) {
		return false, nil
	}
	current, err := db.TaskByID(ctx, selected.ProjectID, selected.ID)
	if err != nil {
		return false, err
	}
	if current.State == store.StateTornDown {
		return true, nil
	}
	intent, err := db.IntentByTask(ctx, selected.ID)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	step := strings.TrimPrefix(intent.Step, "resuming:")
	if intent.Command != "teardown" || (step != "in_progress:branch.remove" && step != "done:branch.remove" && step != "in_progress:task.torn_down") {
		return false, nil
	}
	var payload struct {
		Discard bool `json:"discard"`
	}
	if err := json.Unmarshal([]byte(intent.PayloadJSON), &payload); err != nil || !payload.Discard {
		return false, nil
	}
	approved, err := db.HasApproval(ctx, selected.ID, "discard")
	return approved, err
}
