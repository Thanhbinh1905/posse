package store

import (
	"context"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/taskplan"
)

// AdmittedPlan returns nil for a historical Task. Never reconstruct a missing
// plan from today's configuration or infer historical identity.
func (t Task) AdmittedPlan() (*taskplan.Plan, error) {
	if t.PlanJSON == "" && t.PlanRevision < 1 && t.planLoader == nil {
		return nil, nil
	}
	if t.planLoader != nil {
		if t.PlanJSON != "" && t.planJSONFingerprintValid && sha256.Sum256([]byte(t.PlanJSON)) != t.planJSONFingerprint {
			plan, err := taskplan.Decode(t.PlanJSON)
			if err != nil {
				return nil, err
			}
			return &plan, nil
		}
		return t.planLoader(t.PlanJSON, t.PlanRevision)
	}
	if t.PlanJSON == "" {
		return nil, nil
	}
	plan, err := taskplan.Decode(t.PlanJSON)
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

func (db *DB) TaskPlanRevisions(ctx context.Context, taskID int64) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT plan_json FROM task_plan_revisions WHERE task_id=? ORDER BY revision`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var plans []string
	for rows.Next() {
		var plan string
		if err := rows.Scan(&plan); err != nil {
			return nil, err
		}
		plans = append(plans, plan)
	}
	return plans, rows.Err()
}

// ReviseTaskPlan compares the admitted revision before recording an explicit
// plan change. It invalidates review evidence when review-relevant fields change.
func (db *DB) ReviseTaskPlan(ctx context.Context, task Task, plan taskplan.Plan) error {
	return db.reviseTaskPlan(ctx, task, plan, nil)
}

func (db *DB) ReviseTaskPlanWithRepo(ctx context.Context, task Task, plan taskplan.Plan, repo TaskRepo) error {
	return db.reviseTaskPlan(ctx, task, plan, &repo)
}

type TaskPlanRevision struct {
	Task Task
	Plan taskplan.Plan
	Repo *TaskRepo
}

func (db *DB) reviseTaskPlan(ctx context.Context, task Task, plan taskplan.Plan, repo *TaskRepo) error {
	return db.ReviseTaskPlans(ctx, []TaskPlanRevision{{Task: task, Plan: plan, Repo: repo}})
}

func (db *DB) ReviseTaskPlans(ctx context.Context, revisions []TaskPlanRevision) error {
	if len(revisions) == 0 {
		return nil
	}
	type preparedRevision struct {
		Task     Task
		Previous taskplan.Plan
		Plan     taskplan.Plan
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
		count := len(previous.ScopeAmendments)
		if len(plan.ScopeAmendments) < count || !slices.Equal(plan.ScopeAmendments[:count], previous.ScopeAmendments) {
			return fmt.Errorf("execution plan revision cannot alter the approved scope history")
		}
		if len(plan.ScopeAmendments) > count {
			amendment := plan.ScopeAmendments[count]
			if len(plan.ScopeAmendments) != count+1 || amendment.Revision != plan.Revision || revision.Task.State != StateWorking || amendment.PRURL != revision.Task.PRURL || revision.Repo != nil || !slices.Equal(plan.ChangedFields(*previous), []string{"scope_amendments"}) {
				return fmt.Errorf("scope amendment must extend only the working Task's approved scope")
			}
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
		amendedRepository := ""
		if len(plan.ScopeAmendments) > len(revision.Previous.ScopeAmendments) {
			amendedRepository = plan.ScopeAmendments[len(plan.ScopeAmendments)-1].Repository
		}
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET plan_json=?, profile=?, dispatch_rule=?, workflow_run_id=?, plan_revision=?, gated_sha=CASE WHEN state='merging' THEN gated_sha ELSE '' END, updated_at=? WHERE id=? AND plan_json=? AND launches=? AND state=? AND (?='' OR (pr_url=? AND EXISTS(SELECT 1 FROM projects WHERE id=tasks.project_id AND name=?)))`,
			data, plan.Launch.ProfileName, plan.Launch.DispatchRule, storedWorkflowRunID(data), storedPlanRevision(data), time.Now().UnixMilli(), task.ID, task.PlanJSON, task.Launches, task.State,
			amendedRepository, task.PRURL, amendedRepository)
		if err != nil {
			return err
		}
		if count, err := result.RowsAffected(); err != nil {
			return err
		} else if count != 1 {
			return ErrStateRace
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,?,?)`, task.ID, plan.Revision, data); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE task_repos SET gated_sha='' WHERE task_id=? AND EXISTS(SELECT 1 FROM tasks WHERE id=? AND state<>'merging')`, task.ID, task.ID); err != nil {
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
		invalidateReview := reviewRelevant && task.State != StateMerging
		if invalidateReview {
			if _, err := tx.ExecContext(ctx, `UPDATE validation_candidates SET state='stale',observed_author_sha=submitted_sha,updated_at=? WHERE task_id=? AND state IN ('preparing','active')`, time.Now().UnixMilli(), task.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE validation_stage_results SET invalidated_from_status=status,status='invalidated',invalidated_by_sha=(SELECT candidate_sha FROM validation_candidates WHERE id=validation_stage_results.candidate_id) WHERE task_id=? AND status IN ('passed','failed')`, task.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO branch_author_invalidated_verdicts(task_id,change_task_id,invalidated_at) SELECT v.task_id,t.reviews_task_id,? FROM review_verdicts v JOIN tasks t ON t.id=v.task_id WHERE t.reviews_task_id=?`, time.Now().UnixMilli(), task.ID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE review_rounds SET status='void',verdict=NULL WHERE ship_task_id=? AND status IN ('admitted','verdict')`, task.ID); err != nil {
				return err
			}
		}
		note := fmt.Sprintf("Execution plan revised from %d to %d; changed fields: %s; prior revision evidence invalidated", revision.Previous.Revision, plan.Revision, strings.Join(changedFields, ", "))
		if invalidateReview {
			note += "; Review evidence invalidated because review-relevant fields changed"
		}
		if task.State == StateMerging {
			note = fmt.Sprintf("Execution plan revised from %d to %d; changed fields: %s; merge gate retained", revision.Previous.Revision, plan.Revision, strings.Join(changedFields, ", "))
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO transitions(task_id,from_state,to_state,source,note,at) VALUES(?,?,?,?,?,?)`, task.ID, task.State, task.State, "lead", note, time.Now().UnixMilli()); err != nil {
			return err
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
