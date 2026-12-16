package app

import (
	"context"
	"fmt"

	"github.com/thanhbinh1905/posse/internal/store"
)

// recordBranchRewrite keeps the User-approved replacement of a published Task
// head. Notices are never deleted, so the record also serves as lineage.
func recordBranchRewrite(ctx context.Context, db *store.DB, project store.Project, task store.Task, repo, fromHead, toHead, quote string) error {
	summary := fmt.Sprintf("%s: published Task branch rewritten from %s to %s with User approval: %q", task.Title, shortSHA(fromHead), shortSHA(toHead), quote)
	data := marshalJSON(map[string]any{"repo": repo, "from_head": fromHead, "to_head": toHead, "user_quote": quote})
	_, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "branch_rewritten", Summary: summary, DataJSON: data})
	return err
}
