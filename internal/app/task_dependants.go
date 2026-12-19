package app

import (
	"context"

	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/store"
)

func queuedTaskDependants(ctx context.Context, db *store.DB, projectID int64, predecessor store.Task) ([]store.Task, error) {
	tasks, err := db.Tasks(ctx, projectID, true)
	if err != nil {
		return nil, err
	}
	predecessorID := taskIDString(predecessor.Seq)
	dependants := make([]store.Task, 0)
	for _, task := range tasks {
		if task.State != store.StateQueued {
			continue
		}
		plan, err := task.AdmittedPlan()
		if err != nil {
			return nil, admittedPlanFailure(err)
		}
		if plan == nil {
			continue
		}
		for _, dependency := range plan.Dependencies {
			if dependency.TaskID != predecessorID {
				continue
			}
			unmet, err := db.UnmetTaskDependencies(ctx, projectID, []dispatch.Dependency{dependency})
			if err != nil {
				return nil, err
			}
			if len(unmet) > 0 {
				dependants = append(dependants, task)
				break
			}
		}
	}
	return dependants, nil
}

func (s *Service) holdQueuedDependants(ctx context.Context, db *store.DB, project store.Project, predecessor store.Task) ([]string, error) {
	dependants, err := queuedTaskDependants(ctx, db, project.ID, predecessor)
	ids := make([]string, 0, len(dependants))
	for _, dependant := range dependants {
		ids = append(ids, taskIDString(dependant.Seq))
	}
	return ids, err
}
