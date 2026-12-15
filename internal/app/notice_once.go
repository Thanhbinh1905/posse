package app

import (
	"context"

	"github.com/thanhbinh1905/posse/internal/store"
)

func createNoticeOnce(ctx context.Context, db *store.DB, notice store.Notice) error {
	notices, err := db.Notices(ctx, notice.ProjectID, false)
	if err != nil {
		return err
	}
	for _, existing := range notices {
		if existing.Kind == notice.Kind && existing.TaskID == notice.TaskID && existing.Summary == notice.Summary {
			return nil
		}
	}
	_, err = db.CreateNotice(ctx, notice)
	return err
}
