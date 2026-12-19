package store

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// AdmittedPlan returns nil for a historical Task. Never reconstruct a missing
// plan from today's configuration or infer historical identity.
func (t Task) AdmittedPlan() (*Plan, error) {
	if t.planLoader != nil {
		return t.planLoader(t.PlanJSON, t.PlanRevision)
	}
	if t.PlanJSON == "" {
		return nil, nil
	}
	plan, err := Decode(t.PlanJSON)
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

func (db *DB) bindTaskPlan(task Task, sequence int) (string, error) {
	plan, err := task.AdmittedPlan()
	if err != nil || plan == nil {
		return "", err
	}
	if plan.Revision != 1 || plan.PreviousSHA256 != "" {
		return "", fmt.Errorf("new Task requires execution plan revision 1")
	}
	data, err := plan.Bind(fmt.Sprintf("t%d", sequence)).Encode()
	if err != nil {
		return "", err
	}
	return db.externalizePlanJSON(data)
}

// ReviseTaskPlan compares the admitted revision before recording an explicit
// plan change. It invalidates review evidence when review-relevant fields change.
func (db *DB) ReviseTaskPlan(ctx context.Context, task Task, plan Plan) error {
	return db.reviseTaskPlan(ctx, task, plan, nil)
}

func (db *DB) ReviseTaskPlanWithRepo(ctx context.Context, task Task, plan Plan, repo TaskRepo) error {
	return db.reviseTaskPlan(ctx, task, plan, &repo)
}

type TaskPlanRevision struct {
	Task Task
	Plan Plan
	Repo *TaskRepo
}

func (db *DB) reviseTaskPlan(ctx context.Context, task Task, plan Plan, repo *TaskRepo) error {
	return db.ReviseTaskPlans(ctx, []TaskPlanRevision{{Task: task, Plan: plan, Repo: repo}})
}

func (db *DB) ReviseTaskPlans(ctx context.Context, revisions []TaskPlanRevision) error {
	if len(revisions) == 0 {
		return nil
	}
	type preparedRevision struct {
		Task     Task
		Previous Plan
		Plan     Plan
		Data     string
		Repo     *TaskRepo
	}
	prepared := make([]preparedRevision, 0, len(revisions))
	for _, revision := range revisions {
		previous, err := revision.Task.AdmittedPlan()
		if err != nil {
			return err
		}
		if previous == nil || revision.Plan.Revision != previous.Revision+1 || revision.Plan.PreviousSHA256 != previous.SHA256() {
			return fmt.Errorf("execution plan revision does not extend the admitted plan")
		}
		plan := revision.Plan
		dependenciesChanged := !slices.Equal(plan.Dependencies, previous.Dependencies)
		if dependenciesChanged && revision.Task.State != StateQueued {
			return fmt.Errorf("Task prerequisites can only be revised while queued")
		}
		if !slices.Equal(plan.ScopeAmendments, previous.ScopeAmendments) {
			return fmt.Errorf("execution plan revision cannot alter the approved scope history")
		}
		plan.AdmittedSHA256 = ""
		data, err := plan.Encode()
		if err != nil {
			return err
		}
		data, err = db.externalizePlanJSON(data)
		if err != nil {
			return err
		}
		prepared = append(prepared, preparedRevision{Task: revision.Task, Previous: *previous, Plan: plan, Data: data, Repo: revision.Repo})
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, revision := range prepared {
		task, plan, data := revision.Task, revision.Plan, revision.Data
		if !slices.Equal(plan.Dependencies, revision.Previous.Dependencies) {
			if err := validateTaskDependenciesTx(ctx, tx.Tx, task.ProjectID, task.Seq, task.Type, data, revision.Previous.Dependencies); err != nil {
				return err
			}
		}
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET plan_json=?, profile=?, dispatch_rule=?, workflow_run_id=?, plan_revision=?, gated_sha=CASE WHEN EXISTS(SELECT 1 FROM tasks t WHERE t.id=tasks.id AND (`+mergingSQL+`)) THEN gated_sha ELSE '' END, updated_at=? WHERE id=? AND plan_json=? AND launches=? AND state=?`,
			data, plan.Launch.ProfileName, plan.Launch.DispatchRule, storedWorkflowRunID(data), storedPlanRevision(data), time.Now().UnixMilli(), task.ID, task.PlanJSON, task.Launches, task.State)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return ErrStateRace
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_repos SET gated_sha='' WHERE task_id=? AND NOT EXISTS(SELECT 1 FROM tasks t WHERE t.id=? AND (`+mergingSQL+`))`, task.ID, task.ID); err != nil {
			return err
		}
		if revision.Repo != nil {
			repo := revision.Repo
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_repos(task_id,repo,worktree_path,base_ref,target_branch,landing_mode,state,updated_at) VALUES(?,?,?,?,?,?,'open',?)`, task.ID, repo.Repo, repo.WorktreePath, repo.BaseRef, repo.TargetBranch, repo.MergeMode, time.Now().UnixMilli()); err != nil {
				return err
			}
		}
		changedFields := plan.ChangedFields(revision.Previous)
		reviewRelevant := false
		for _, field := range changedFields {
			switch field {
			case "review", "validation_loops", "inputs", "execution", "preferences", "grants", "user_choice", "member_admissions", "scope_amendments":
				reviewRelevant = true
			}
		}
		invalidateReview := reviewRelevant && !task.Merging
		if invalidateReview {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO branch_author_invalidated_verdicts(task_id,change_task_id,invalidated_at) SELECT v.task_id,t.reviews_task_id,? FROM review_verdicts v JOIN tasks t ON t.id=v.task_id WHERE t.reviews_task_id=?`, time.Now().UnixMilli(), task.ID); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, revision := range prepared {
		if err := db.PersistTask(ctx, revision.Task.ID); err != nil {
			return err
		}
	}
	return nil
}
