package app

import (
	"context"
	"time"

	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

const projectParkGrace = time.Hour

// parkDeletedProject parks a Project whose folder is gone once no Worker is
// busy. It reconciles first, or a finished Worker would stay "working" for ever.
func (s *Service) parkDeletedProject(ctx context.Context, db *store.DB, project store.Project) (bool, error) {
	_, _ = runtime.Run(ctx, db, s.Herdr, project.ID, time.Now())
	parked, err := db.ParkProjectIfIdle(ctx, project, time.Now(), 0, true)
	if !parked {
		return false, err
	}
	_, _ = s.herdrCall(ctx, "notification.show", map[string]any{"title": "Posse parked " + project.Name, "body": project.Root + " is gone, so Posse stopped serving this Project. Run `posse up` in the folder when it is back."})
	return true, nil
}

func projectParkReason() string {
	return "The Project folder or its Lead is missing and no Worker is active; its Watch is paused. Run `posse up` in the Project folder to resume it."
}
