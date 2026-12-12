package app

import (
	"context"
	"regexp"
	"strconv"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

var taskPaneLabel = regexp.MustCompile(`^posse:([a-z0-9_-]+):t([1-9][0-9]*)$`)

func (s *Service) reconcileTaskPanes(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot) error {
	for _, pane := range snapshot.Panes {
		match := taskPaneLabel.FindStringSubmatch(pane.Label)
		if len(match) != 3 || match[1] != project.Name {
			continue
		}
		sequence, err := strconv.Atoi(match[2])
		if err != nil {
			continue
		}
		task, err := db.TaskStateBySeq(ctx, project.ID, sequence)
		if store.IsNotFound(err) {
			if err := createNoticeOnce(ctx, db, store.Notice{ProjectID: project.ID, Kind: "orphan_pane", Summary: "Unknown Task pane needs inspection", DataJSON: marshalJSON(map[string]any{"pane_label": pane.Label})}); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if task.State != store.StateTornDown {
			continue
		}
		task, err = db.TaskByID(ctx, project.ID, task.ID)
		if err != nil {
			return err
		}
		if _, err := s.verifyTaskPanesGone(ctx, project, task); err != nil {
			if incompleteErr := s.recordTeardownIncomplete(ctx, db, project, task, err); incompleteErr != nil {
				return incompleteErr
			}
		}
	}
	return nil
}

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
