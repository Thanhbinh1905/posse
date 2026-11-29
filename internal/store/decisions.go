package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// DecisionRequest identifies one question by an origin unique within a Project.
// Repeating the same origin returns the original Decision, even after it is answered.
type DecisionRequest struct {
	ProjectID int64
	TaskID    int64
	Origin    string
	Kind      string
	Question  string
	Options   []string
	Evidence  []byte
}

// MergeGrantDecisionObsoleteReason identifies merge-ready Decisions retired by an active Project grant.
const MergeGrantDecisionObsoleteReason = "Current Project merge grant makes User approval unnecessary"

type Decision struct {
	ID             int64    `json:"id"`
	ProjectID      int64    `json:"project_id"`
	TaskID         int64    `json:"task_id"`
	Origin         string   `json:"origin"`
	Question       string   `json:"question"`
	Options        []string `json:"options"`
	Answer         string   `json:"answer"`
	UserQuote      string   `json:"user_quote"`
	AnswerActor    string   `json:"answer_actor"`
	AnswerReason   string   `json:"answer_reason"`
	CreatedAt      int64    `json:"created_at"`
	AnsweredAt     int64    `json:"answered_at"`
	Kind           string   `json:"kind"`
	TaskLaunches   int      `json:"task_launches"`
	ObsoleteAt     int64    `json:"obsolete_at"`
	ObsoleteReason string   `json:"obsolete_reason"`
	Evidence       []byte   `json:"evidence,omitempty"`
	EvidenceDigest string   `json:"evidence_digest,omitempty"`
}

func BudgetDecisionStaleReason(decision Decision, task Task, localDay string) string {
	if decision.Kind != "budget" {
		return ""
	}
	if task.Launches != decision.TaskLaunches {
		return "Worker launch changed"
	}
	if !oneOfState(task.State, StateSpawning, StateWorking, StateStalled, StateBlocked, StateNeedsDecision) {
		return "Task left its working state"
	}
	if day, ok := strings.CutPrefix(decision.Origin, "budget:daily:"); ok {
		if day != localDay {
			return "Project daily budget period ended"
		}
		return ""
	}
	if taskID, ok := strings.CutPrefix(decision.Origin, "budget:task:"); !ok || taskID != fmt.Sprint(task.ID) {
		return "Budget Decision scope changed"
	}
	return ""
}

func (db *DB) RaiseDecision(ctx context.Context, request DecisionRequest) (Decision, error) {
	if request.ProjectID < 1 || request.TaskID < 1 || strings.TrimSpace(request.Origin) == "" || strings.TrimSpace(request.Question) == "" || len(request.Options) < 1 {
		return Decision{}, fmt.Errorf("decision requires a Project, Task, origin, question and at least one option")
	}
	switch request.Kind {
	case "merge_ready", "recovery", "worker_exited", "review", "review_cap", "greenhouse_coverage", "worker_question", "orphan", "pr_closed", "dependency", "teardown_dependants", "quota", "budget", "review_dispute":
	default:
		return Decision{}, fmt.Errorf("invalid Decision kind %q", request.Kind)
	}
	if len(request.Evidence) > 64*1024 {
		return Decision{}, fmt.Errorf("decision evidence exceeds the 64 KiB limit")
	}
	if request.Kind == "review_dispute" && (len(request.Evidence) == 0 || !slices.Equal(request.Options, []string{"withdraw", "keep"})) {
		return Decision{}, fmt.Errorf("review dispute Decisions require evidence and the withdraw, keep options")
	}
	if request.Kind != "review_dispute" && len(request.Evidence) > 0 {
		return Decision{}, fmt.Errorf("evidence is supported only for review dispute Decisions")
	}
	evidenceDigest := ""
	if request.Evidence == nil {
		request.Evidence = []byte{}
	}
	if len(request.Evidence) > 0 {
		digest := sha256.Sum256(request.Evidence)
		evidenceDigest = hex.EncodeToString(digest[:])
	}
	seen := map[string]bool{}
	for _, option := range request.Options {
		if strings.TrimSpace(option) != option || option == "" || seen[option] {
			return Decision{}, fmt.Errorf("decision options must be distinct and non-empty")
		}
		seen[option] = true
	}
	options, err := json.Marshal(request.Options)
	if err != nil {
		return Decision{}, err
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Decision{}, err
	}
	defer tx.Rollback()
	if original, err := decisionRow(tx.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND origin=?`, request.ProjectID, request.Origin)); err == nil {
		// A dependency question names the prerequisite's current state, which
		// may move (failed, then torn-down) under the same origin.
		if original.Kind == "review_cap" && request.Kind == "review_cap" && original.TaskID == request.TaskID && original.Question == request.Question && original.AnsweredAt == 0 && original.ObsoleteAt == 0 {
			if !slices.Equal(original.Options, request.Options) {
				if _, err := tx.ExecContext(ctx, `UPDATE decisions SET options_json=? WHERE id=?`, string(options), original.ID); err != nil {
					return Decision{}, err
				}
				if err := tx.Commit(); err != nil {
					return Decision{}, err
				}
				if err := db.PersistProject(ctx, request.ProjectID); err != nil {
					return Decision{}, err
				}
				original.Options = request.Options
			}
			return original, nil
		}
		if original.Kind == "dependency" && request.Kind == "dependency" && original.TaskID == request.TaskID && original.Question != request.Question && slices.Equal(original.Options, request.Options) {
			if original.AnsweredAt != 0 || original.ObsoleteAt != 0 {
				return original, nil
			}
			if _, err := tx.ExecContext(ctx, `UPDATE decisions SET question=? WHERE id=?`, request.Question, original.ID); err != nil {
				return Decision{}, err
			}
			if err := tx.Commit(); err != nil {
				return Decision{}, err
			}
			if err := db.PersistProject(ctx, request.ProjectID); err != nil {
				return Decision{}, err
			}
			original.Question = request.Question
			return original, nil
		}
		if original.TaskID != request.TaskID || original.Kind != request.Kind || original.Question != request.Question || !slices.Equal(original.Options, request.Options) || !slices.Equal(original.Evidence, request.Evidence) {
			return Decision{}, fmt.Errorf("decision origin %q already belongs to another question", request.Origin)
		}
		return original, nil
	} else if !errors.Is(err, ErrNotFound) {
		return Decision{}, err
	}
	if request.Kind == "recovery" {
		var existingID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM decisions WHERE task_id=? AND kind='recovery' AND answered_at=0 AND obsolete_at=0`, request.TaskID).Scan(&existingID)
		if err == nil {
			return decisionRow(tx.QueryRowContext(ctx, decisionSelect+` WHERE id=?`, existingID))
		}
		if !errors.Is(err, ErrNotFound) {
			return Decision{}, err
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO decisions(project_id,task_id,origin,question,options_json,created_at,kind,task_launches)
		SELECT ?,?,?,?,?,?,?,launches FROM tasks WHERE id=? AND project_id=?
		ON CONFLICT(project_id,origin) DO NOTHING`, request.ProjectID, request.TaskID, request.Origin, request.Question, string(options), time.Now().UnixMilli(), request.Kind, request.TaskID, request.ProjectID)
	if err != nil {
		return Decision{}, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return Decision{}, err
	}
	decision, err := decisionRow(tx.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND origin=?`, request.ProjectID, request.Origin))
	if errors.Is(err, ErrNotFound) {
		return Decision{}, fmt.Errorf("decision Task does not belong to Project")
	}
	if err != nil {
		return Decision{}, err
	}
	if count == 1 && len(request.Evidence) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO decision_evidence(decision_id,evidence,digest) VALUES(?,?,?)`, decision.ID, request.Evidence, evidenceDigest); err != nil {
			return Decision{}, err
		}
		decision.Evidence, decision.EvidenceDigest = request.Evidence, evidenceDigest
	}
	if count == 0 && (decision.TaskID != request.TaskID || decision.Kind != request.Kind || decision.Question != request.Question || !slices.Equal(request.Options, decision.Options) || !slices.Equal(request.Evidence, decision.Evidence)) {
		return Decision{}, fmt.Errorf("decision origin %q already belongs to another question", request.Origin)
	}
	if err := tx.Commit(); err != nil {
		return Decision{}, err
	}
	if err := db.PersistProject(ctx, request.ProjectID); err != nil {
		return Decision{}, err
	}
	return decision, nil
}

// ObsoleteStaleReviewCapDecisions retires unanswered cap choices for an older
// exact head, preserving answered history.
func (db *DB) ObsoleteStaleReviewCapDecisions(ctx context.Context, taskID int64, currentOrigin string) error {
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Review candidate head changed'
WHERE task_id=? AND kind='review_cap' AND answered_at=0 AND obsolete_at=0 AND origin<>?`, time.Now().UnixMilli(), taskID, currentOrigin)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

func (db *DB) ObsoletePendingReviewCapDecisions(ctx context.Context, taskID, disputeDecisionID int64) error {
	reason := fmt.Sprintf("Superseded by Greenhouse dispute Decision #%d", disputeDecisionID)
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason=?
WHERE task_id=? AND kind='review_cap' AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), reason, taskID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ReviveMergeReadyDecision reopens an unanswered merge Decision after its Project grant is revoked.
func (db *DB) ReviveMergeReadyDecision(ctx context.Context, projectID int64, origin string) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=0,obsolete_reason=''
		WHERE project_id=? AND origin=? AND kind='merge_ready' AND answered_at=0 AND obsolete_at>0 AND obsolete_reason=?`, projectID, origin, MergeGrantDecisionObsoleteReason)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ObsoletePendingMergeReadyDecisions retires unanswered merge-ready Decisions with the supplied reason.
func (db *DB) ObsoletePendingMergeReadyDecisions(ctx context.Context, taskID int64, reason string) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason=?
		WHERE task_id=? AND kind='merge_ready' AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), reason, taskID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ObsoletePendingPRDecision retires a stale observation without changing a
// User's answer or affecting a different Member's PR.
func (db *DB) ObsoletePendingPRDecision(ctx context.Context, taskID int64, origin, reason string) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?, obsolete_reason=? WHERE task_id=? AND kind='pr_closed' AND origin=? AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), reason, taskID, origin)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

func (db *DB) ObsoletePendingOrphanDecision(ctx context.Context, id int64) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Orphan has no content diff' WHERE id=? AND kind='orphan' AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM decisions WHERE id=?`, id).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ObsoleteAppliedOrphanDecision retires an unrecoverable Orphan Decision
// after its approved discard has completed Teardown.
func (db *DB) ObsoleteAppliedOrphanDecision(ctx context.Context, id int64) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Unrecoverable Orphan resolved during Teardown'
		WHERE id=? AND kind='orphan' AND origin LIKE 'orphan:unrecoverable:%' AND answer='discard' AND answered_at>0 AND obsolete_at=0
		AND EXISTS(SELECT 1 FROM tasks WHERE tasks.id=decisions.task_id AND tasks.state='torn-down')`, time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM decisions WHERE id=?`, id).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// QueueDecisionMessage makes applying a Review answer retry-safe.
func (db *DB) QueueDecisionMessage(ctx context.Context, decision Decision, targetID int64, body string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	key := fmt.Sprintf("%d", decision.ID)
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE project_id=? AND kind='decision_applied' AND data_json=?)`, decision.ProjectID, key).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `INSERT INTO messages(task_id,body,created_at,status,wait_for_idle) VALUES(?,?,?,'queued',1)`, targetID, body, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO notices(project_id,task_id,kind,summary,data_json,created_at,delivered_at,acked_at) VALUES(?,?,'decision_applied',?,?,?, ?, ?)`, decision.ProjectID, decision.TaskID, "Review answer applied", key, now, now, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return db.PersistProject(ctx, decision.ProjectID)
}

// AnswerDecision records one answer and one Notice atomically. A second answer
// cannot overwrite either the answer or the User's words.
func (db *DB) AnswerDecision(ctx context.Context, projectID, id int64, option, userQuote string) (Decision, error) {
	return db.AnswerDecisionAs(ctx, projectID, id, option, "user", userQuote, "")
}

func (db *DB) AnswerDecisionAs(ctx context.Context, projectID, id int64, option, actor, userQuote, reason string) (Decision, error) {
	if actor != "user" && actor != "lead" {
		return Decision{}, fmt.Errorf("invalid Decision actor %q", actor)
	}
	if actor == "user" && strings.TrimSpace(userQuote) == "" || actor == "lead" && strings.TrimSpace(reason) == "" {
		return Decision{}, fmt.Errorf("Decision requires a User quote or Lead reason")
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Decision{}, err
	}
	defer tx.Rollback()
	decision, err := decisionRow(tx.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND id=? AND kind<>'workflow_stage'`, projectID, id))
	if err != nil {
		return Decision{}, err
	}
	if actor == "lead" && (decision.Kind != "review_cap" || userQuote != "") {
		return Decision{}, fmt.Errorf("delegated Lead answers require review_cap and no User quote")
	}
	if decision.AnsweredAt != 0 {
		return Decision{}, fmt.Errorf("decision %d is already answered", id)
	}
	if decision.ObsoleteAt != 0 {
		return Decision{}, fmt.Errorf("decision %d is obsolete: %s", id, decision.ObsoleteReason)
	}
	if reason, err := decisionObsoleteReason(ctx, tx, decision); err != nil {
		return Decision{}, err
	} else if reason != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason=? WHERE id=?`, time.Now().UnixMilli(), reason, id); err != nil {
			return Decision{}, err
		}
		if err := tx.Commit(); err != nil {
			return Decision{}, err
		}
		if err := db.PersistProject(ctx, projectID); err != nil {
			return Decision{}, err
		}
		return Decision{}, fmt.Errorf("decision %d is obsolete: %s", id, reason)
	}
	valid := false
	for _, choice := range decision.Options {
		valid = valid || choice == option
	}
	if !valid {
		return Decision{}, fmt.Errorf("%q is not a Decision option", option)
	}
	at := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE decisions SET answer=?,user_quote=?,answer_actor=?,answer_reason=?,answered_at=? WHERE id=? AND answered_at=0`, option, userQuote, actor, reason, at, id); err != nil {
		return Decision{}, err
	}
	data, err := json.Marshal(map[string]any{"decision_id": id, "option": option, "answer_actor": actor, "answer_reason": reason, "user_quote": userQuote})
	if err != nil {
		return Decision{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO notices(project_id,task_id,kind,summary,data_json,created_at) VALUES(?,?,'decision_answered',?,?,?)`, projectID, decision.TaskID, fmt.Sprintf("Decision #%d answered: %s. Carry out the chosen action", id, option), string(data), at); err != nil {
		return Decision{}, err
	}
	if err := tx.Commit(); err != nil {
		return Decision{}, err
	}
	decision.Answer, decision.UserQuote, decision.AnswerActor, decision.AnswerReason, decision.AnsweredAt = option, userQuote, actor, reason, at
	if err := db.PersistProject(ctx, projectID); err != nil {
		return Decision{}, err
	}
	return decision, nil
}

func (db *DB) Decision(ctx context.Context, projectID, id int64) (Decision, error) {
	return decisionRow(db.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND id=? AND kind<>'workflow_stage'`, projectID, id))
}

const reviewCapNoticesQuery = `SELECT n.id,n.project_id,COALESCE(n.task_id,0),n.kind,n.summary,n.data_json,n.created_at,COALESCE(n.delivered_at,0),COALESCE(n.acked_at,0)
		FROM tasks t INDEXED BY tasks_project_state_idx JOIN notices n INDEXED BY notices_task_kind_idx ON n.task_id=t.id AND n.kind='review_cap_reached'
		WHERE t.project_id=? AND n.project_id=t.project_id AND t.type='change' AND t.state<>'torn-down'
		ORDER BY n.id`

// ReviewCapNotices returns cap Notices regardless of the general decision cursor,
// so a newer exact-head cap cannot be skipped by older reconciliation state.
// Torn-down Tasks are excluded, so the scan does not grow with Project history.
func (db *DB) ReviewCapNotices(ctx context.Context, projectID int64) ([]Notice, error) {
	rows, err := db.QueryContext(ctx, reviewCapNoticesQuery, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var notices []Notice
	for rows.Next() {
		var notice Notice
		if err := rows.Scan(&notice.ID, &notice.ProjectID, &notice.TaskID, &notice.Kind, &notice.Summary, &notice.DataJSON, &notice.CreatedAt, &notice.DeliveredAt, &notice.AckedAt); err != nil {
			return nil, err
		}
		notices = append(notices, notice)
	}
	return notices, rows.Err()
}

const decisionSourceNoticesQuery = `SELECT n.id,n.project_id,COALESCE(n.task_id,0),n.kind,n.summary,n.data_json,n.created_at,COALESCE(n.delivered_at,0),COALESCE(n.acked_at,0)
		FROM notices n WHERE n.project_id=? AND n.id>COALESCE((SELECT last_notice_id FROM decision_notice_cursors WHERE project_id=?),0)
		UNION
		SELECT n.id,n.project_id,COALESCE(n.task_id,0),n.kind,n.summary,n.data_json,n.created_at,COALESCE(n.delivered_at,0),COALESCE(n.acked_at,0)
		FROM tasks t INDEXED BY tasks_project_state_idx JOIN notices n INDEXED BY notices_task_kind_idx ON n.task_id=t.id AND n.kind='merge_ready'
		WHERE t.project_id=? AND n.project_id=t.project_id AND t.state IN ('done','merging')
		AND (t.autonomy_land<>'auto' OR EXISTS(
			SELECT 1 FROM task_plan_revisions r, json_each(CASE WHEN json_valid(r.plan_json) THEN r.plan_json ELSE '{}' END,'$.grants') g
			WHERE r.task_id=t.id AND r.revision=t.plan_revision
			AND json_extract(g.value,'$.name')='autonomy.merge' AND json_extract(g.value,'$.value')='ask'
			AND json_extract(g.value,'$.source') LIKE 'brief:%'
		) OR EXISTS(SELECT 1 FROM decisions d WHERE d.project_id=n.project_id AND d.origin='notice:'||n.id AND d.kind='merge_ready' AND d.answered_at=0 AND d.obsolete_at>0 AND d.obsolete_reason='` + MergeGrantDecisionObsoleteReason + `'))
		AND NOT EXISTS(SELECT 1 FROM decisions d WHERE d.project_id=n.project_id AND d.origin='notice:'||n.id AND (d.answered_at<>0 OR d.obsolete_at=0 OR d.obsolete_reason<>'` + MergeGrantDecisionObsoleteReason + `'))
		UNION
		SELECT n.id,n.project_id,COALESCE(n.task_id,0),n.kind,n.summary,n.data_json,n.created_at,COALESCE(n.delivered_at,0),COALESCE(n.acked_at,0)
		FROM tasks t INDEXED BY tasks_project_state_idx JOIN notices n INDEXED BY notices_task_kind_idx ON n.task_id=t.id AND n.kind='needs_decision'
		WHERE t.project_id=?1 AND n.project_id=t.project_id
		AND CASE WHEN json_valid(n.data_json) THEN json_type(n.data_json,'$.repo')='text' AND json_type(n.data_json,'$.head')='text' ELSE 0 END
		AND NOT EXISTS(SELECT 1 FROM decisions d WHERE d.project_id=n.project_id AND d.origin='notice:'||n.id)
		ORDER BY 1`

// DecisionSourceNotices returns unevaluated Notices and merge_ready Notices
// without an active Decision, even if the cursor advanced before reconciliation completed.
// Each branch reads Notices through a cursor or Task index, not the Project's whole history.
func (db *DB) DecisionSourceNotices(ctx context.Context, projectID int64) ([]Notice, error) {
	rows, err := db.QueryContext(ctx, decisionSourceNoticesQuery, projectID, projectID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Notice{}
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&n.ID, &n.ProjectID, &n.TaskID, &n.Kind, &n.Summary, &n.DataJSON, &n.CreatedAt, &n.DeliveredAt, &n.AckedAt); err != nil {
			return nil, err
		}
		result = append(result, n)
	}
	return result, rows.Err()
}

const unansweredWorkerExitedNoticesQuery = `SELECT n.id,n.project_id,COALESCE(n.task_id,0),n.kind,n.summary,n.data_json,n.created_at,COALESCE(n.delivered_at,0),COALESCE(n.acked_at,0)
		FROM tasks t INDEXED BY tasks_project_state_idx JOIN notices n INDEXED BY notices_task_kind_idx ON n.task_id=t.id AND n.kind='worker_exited'
		WHERE t.project_id=? AND n.project_id=t.project_id AND t.state IN ('done','merging')
		AND (json_extract(n.data_json,'$.task_launches')=t.launches OR (json_type(n.data_json,'$.task_launches') IS NULL AND t.launches=1))
		AND NOT EXISTS(SELECT 1 FROM decisions d WHERE d.project_id=n.project_id AND d.origin='notice:'||n.id)
		ORDER BY n.id`

// UnansweredWorkerExitedNotices returns completion Notices skipped by an older
// decision cursor, unless their Task has since reopened or a Decision exists.
func (db *DB) UnansweredWorkerExitedNotices(ctx context.Context, projectID int64) ([]Notice, error) {
	rows, err := db.QueryContext(ctx, unansweredWorkerExitedNoticesQuery, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []Notice{}
	for rows.Next() {
		var n Notice
		if err := rows.Scan(&n.ID, &n.ProjectID, &n.TaskID, &n.Kind, &n.Summary, &n.DataJSON, &n.CreatedAt, &n.DeliveredAt, &n.AckedAt); err != nil {
			return nil, err
		}
		result = append(result, n)
	}
	return result, rows.Err()
}

// AdvanceDecisionNoticeCursor marks all Notices up to id evaluated, including
// unrelated kinds and those that did not require a Decision. It is monotonic.
func (db *DB) AdvanceDecisionNoticeCursor(ctx context.Context, projectID, id int64) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO decision_notice_cursors(project_id,last_notice_id) VALUES(?,?)
		ON CONFLICT(project_id) DO UPDATE SET last_notice_id=MAX(last_notice_id,excluded.last_notice_id)`, projectID, id); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

const resolvedDecisionPredicate = `
		(d.kind NOT IN ('orphan','teardown_dependants') AND t.state='torn-down')
		OR (d.kind='teardown_dependants' AND NOT EXISTS(
			SELECT 1 FROM tasks dependant WHERE dependant.project_id=d.project_id AND dependant.state='queued'
			AND INSTR(','||SUBSTR(d.origin, INSTR(d.origin, ':')+INSTR(SUBSTR(d.origin, INSTR(d.origin, ':')+1), ':')+1)||',', ',t'||dependant.seq||',')>0
		))
		OR (d.kind='merge_ready' AND (t.state NOT IN ('done','merging') OR (t.landing_mode IN ('pr','greenhouse') AND NOT EXISTS(
			SELECT 1 FROM pr_observations p WHERE p.task_id=t.id AND p.pr_url=t.pr_url
			AND p.id=(SELECT MAX(id) FROM pr_observations WHERE task_id=t.id AND pr_url=t.pr_url)
			AND p.state='OPEN' AND p.head_sha=t.gated_sha AND json_extract(p.checks,'$.state')='SUCCESS'
			AND p.review NOT IN ('CHANGES_REQUESTED','REVIEW_REQUIRED') AND p.mergeable='MERGEABLE'))))
		OR (d.kind='recovery' AND (t.state NOT IN ('failed','lost') OR t.launches<>d.task_launches))
		OR (d.kind='worker_exited' AND (t.state NOT IN ('done','merging') OR t.launches<>d.task_launches))
		OR (d.kind='dependency' AND (t.state<>'queued' OR EXISTS(
			SELECT 1 FROM tasks p WHERE p.project_id=d.project_id
			AND substr(d.origin,1,length('dependency:t'||t.seq||':t'||p.seq||':'))='dependency:t'||t.seq||':t'||p.seq||':'
			AND p.state NOT IN ('failed','lost','torn-down')
		)))
		OR (d.kind='quota' AND (t.state NOT IN ('working','stalled','blocked','needs-decision') OR t.launches<>d.task_launches))
		OR (d.kind='budget' AND (t.state NOT IN ('spawning','working','stalled','blocked','needs-decision') OR t.launches<>d.task_launches
			OR (d.origin LIKE 'budget:daily:%' AND substr(d.origin,14)<>date('now','localtime'))
			OR (d.origin NOT LIKE 'budget:daily:%' AND d.origin<>'budget:task:'||t.id)))
		OR (d.kind='pr_closed' AND (
			(d.origin LIKE 'pr_closed:invalid:%' AND (t.state='torn-down' OR d.origin<>'pr_closed:invalid:'||t.id||':'||t.pr_url))
			OR (d.origin NOT LIKE 'pr_closed:invalid:%' AND (t.state='torn-down'
				OR (t.pr_url<>substr(d.origin,11) AND NOT EXISTS(SELECT 1 FROM task_repos r WHERE r.task_id=t.id AND r.pr_url=substr(d.origin,11)))
				OR (SELECT state FROM pr_observations WHERE task_id=t.id AND pr_url=substr(d.origin,11) ORDER BY id DESC LIMIT 1)<>'CLOSED'))))
		OR (d.kind='orphan' AND d.origin LIKE 'orphan:unrecoverable:%' AND t.state='torn-down')`

func (db *DB) ObsoleteDependencyDecision(ctx context.Context, taskID int64, taskRef, predecessorRef string) error {
	prefix := "dependency:" + taskRef + ":" + predecessorRef + ":"
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Predecessor teardown replaced the dependency Decision'
		WHERE task_id=? AND kind='dependency' AND origin LIKE ? AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), taskID, prefix+"%")
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ObsoleteTaskDecisions retires every unanswered question when its Task is torn down.
func (db *DB) ObsoleteTaskDecisions(ctx context.Context, taskID int64) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Task was torn down'
		WHERE task_id=? AND kind<>'orphan' AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), taskID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ObsoleteGreenhouseCoverageDecision retires a pending coverage choice after a complete Verdict.
func (db *DB) ObsoleteGreenhouseCoverageDecision(ctx context.Context, taskID int64, repository, head, reason string) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason=?
WHERE task_id=? AND kind='greenhouse_coverage' AND answered_at=0 AND obsolete_at=0
AND origin=(SELECT 'greenhouse-coverage:t'||seq||':'||?||':'||? FROM tasks WHERE id=?)`, time.Now().UnixMilli(), reason, taskID, repository, head, taskID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

// ObsoleteResolvedDecisions removes unanswered questions whose situation has
// resolved. Answered Decisions are otherwise retained.
func (db *DB) ObsoleteResolvedDecisions(ctx context.Context, projectID int64) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions AS d SET obsolete_at=?,obsolete_reason=CASE d.kind
		WHEN 'merge_ready' THEN CASE WHEN EXISTS(SELECT 1 FROM tasks WHERE id=d.task_id AND state NOT IN ('done','merging')) THEN 'Task left merge-ready state' ELSE 'PR is no longer ready to merge' END
		WHEN 'worker_exited' THEN 'Task reopened or Worker launch changed'
		WHEN 'pr_closed' THEN 'Closed PR was reopened, replaced or Task discarded'
		WHEN 'orphan' THEN 'Unrecoverable Orphan resolved during Teardown'
		WHEN 'quota' THEN 'Worker relaunched or Task left its working states'
		WHEN 'budget' THEN 'Budget Decision no longer applies to this Worker launch, Task state or Project day'
		WHEN 'dependency' THEN 'Queued Task or prerequisite state changed'
		WHEN 'teardown_dependants' THEN 'No named dependants remain queued'
		ELSE CASE WHEN EXISTS(SELECT 1 FROM tasks WHERE id=d.task_id AND state='torn-down') THEN 'Task was torn down' ELSE 'Task no longer failed or lost' END END
		WHERE d.project_id=? AND d.answered_at=0 AND d.obsolete_at=0
		AND d.kind<>'workflow_stage' AND (d.kind<>'orphan' OR d.origin LIKE 'orphan:unrecoverable:%')
		AND EXISTS(SELECT 1 FROM tasks t WHERE t.id=d.task_id AND (`+resolvedDecisionPredicate+`))`, time.Now().UnixMilli(), projectID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

func decisionObsoleteReason(ctx context.Context, tx *writeTx, decision Decision) (string, error) {
	var state State
	var launches int
	if err := tx.QueryRowContext(ctx, `SELECT state,launches FROM tasks WHERE id=? AND project_id=?`, decision.TaskID, decision.ProjectID).Scan(&state, &launches); err != nil {
		return "", err
	}
	if decision.Kind != "orphan" && decision.Kind != "teardown_dependants" && state == StateTornDown {
		return "Task was torn down", nil
	}
	if decision.Kind != "merge_ready" && decision.Kind != "recovery" && decision.Kind != "worker_exited" && decision.Kind != "pr_closed" && decision.Kind != "orphan" && decision.Kind != "review_cap" && decision.Kind != "quota" && decision.Kind != "budget" && decision.Kind != "dependency" && decision.Kind != "teardown_dependants" {
		return "", nil
	}
	if decision.Kind == "merge_ready" {
		var ready bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t WHERE t.id=? AND t.state IN ('done','merging') AND (t.landing_mode<>'pr' OR EXISTS(SELECT 1 FROM pr_observations p WHERE p.task_id=t.id AND p.pr_url=t.pr_url AND p.id=(SELECT MAX(id) FROM pr_observations WHERE task_id=t.id AND pr_url=t.pr_url) AND p.state='OPEN' AND p.head_sha=t.gated_sha AND json_extract(p.checks,'$.state')='SUCCESS' AND p.review NOT IN ('CHANGES_REQUESTED','REVIEW_REQUIRED') AND p.mergeable='MERGEABLE')))`, decision.TaskID).Scan(&ready); err != nil {
			return "", err
		}
		if state != StateDone && state != StateMerging {
			return "Task left merge-ready state", nil
		}
		if !ready {
			return "PR is no longer ready to merge", nil
		}
	}
	if decision.Kind == "recovery" && (state != StateFailed && state != StateLost || launches != decision.TaskLaunches) {
		return "Task no longer failed or lost", nil
	}
	if decision.Kind == "teardown_dependants" {
		parts := strings.Split(decision.Origin, ":")
		if len(parts) != 3 || parts[0] != "teardown-dependants" {
			return "", nil
		}
		var queued bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks dependant WHERE dependant.project_id=? AND dependant.state='queued' AND INSTR(','||?||',', ',t'||dependant.seq||',')>0)`, decision.ProjectID, parts[2]).Scan(&queued); err != nil {
			return "", err
		}
		if !queued {
			return "No named dependants remain queued", nil
		}
	}
	if decision.Kind == "dependency" {
		parts := strings.Split(decision.Origin, ":")
		if len(parts) < 4 || parts[0] != "dependency" {
			return "", nil
		}
		predecessorSeq := mustTaskSequence(parts[2])
		var predecessorState State
		if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE project_id=? AND seq=?`, decision.ProjectID, predecessorSeq).Scan(&predecessorState); err != nil {
			return "", err
		}
		if predecessorState != StateFailed && predecessorState != StateLost && predecessorState != StateTornDown {
			return "Prerequisite is no longer failed, lost or torn down", nil
		}
	}
	if decision.Kind == "worker_exited" && (state != StateDone && state != StateMerging || launches != decision.TaskLaunches) {
		return "Task reopened or Worker launch changed", nil
	}
	if decision.Kind == "quota" && (!QuotaDecisionState(state) || launches != decision.TaskLaunches) {
		return "Worker relaunched or Task left its working states", nil
	}
	if decision.Kind == "budget" {
		return BudgetDecisionStaleReason(decision, Task{ID: decision.TaskID, State: state, Launches: launches}, time.Now().Format(time.DateOnly)), nil
	}
	if decision.Kind == "pr_closed" {
		var owned bool
		var latest string
		url := strings.TrimPrefix(decision.Origin, "pr_closed:")
		invalid := strings.HasPrefix(url, "invalid:")
		if invalid {
			_, url, _ = strings.Cut(strings.TrimPrefix(url, "invalid:"), ":")
		}
		if err := tx.QueryRowContext(ctx, `SELECT (t.pr_url=? OR EXISTS(SELECT 1 FROM task_repos r WHERE r.task_id=t.id AND r.pr_url=?)), COALESCE((SELECT state FROM pr_observations WHERE task_id=t.id AND pr_url=? ORDER BY id DESC LIMIT 1),'') FROM tasks t WHERE t.id=?`, url, url, url, decision.TaskID).Scan(&owned, &latest); err != nil {
			return "", err
		}
		if state == StateTornDown || !owned || (latest != "CLOSED" && !invalid) {
			return "Closed PR was reopened, replaced or Task discarded", nil
		}
	}
	if decision.Kind == "orphan" && strings.HasPrefix(decision.Origin, "orphan:unrecoverable:") && state == StateTornDown {
		return "Unrecoverable Orphan resolved during Teardown", nil
	}
	return "", nil
}

func (db *DB) Decisions(ctx context.Context, projectID int64, pendingOnly bool) ([]Decision, error) {
	if err := db.ObsoleteResolvedDecisions(ctx, projectID); err != nil {
		return nil, err
	}
	return db.listDecisions(ctx, projectID, pendingOnly)
}

// ListDecisions reads Decisions without reconciling or changing their state.
func (db *DB) ListDecisions(ctx context.Context, projectID int64, pendingOnly bool) ([]Decision, error) {
	return db.listDecisions(ctx, projectID, pendingOnly)
}

// PendingDecisions lists unanswered Decisions without first marking resolved
// ones obsolete, so read commands work while the store is contended.
func (db *DB) PendingDecisions(ctx context.Context, projectID int64) ([]Decision, error) {
	query := decisionSelect + `
		WHERE d.project_id=? AND d.kind<>'workflow_stage' AND d.answered_at=0 AND d.obsolete_at=0
		AND EXISTS (SELECT 1 FROM tasks t WHERE t.id=d.task_id AND NOT (` + resolvedDecisionPredicate + `))
		ORDER BY d.id`
	rows, err := db.QueryContext(ctx, query, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	decisions := []Decision{}
	for rows.Next() {
		decision, err := decisionRow(rows)
		if err != nil {
			return nil, err
		}
		decisions = append(decisions, decision)
	}
	return decisions, rows.Err()
}

func (db *DB) listDecisions(ctx context.Context, projectID int64, pendingOnly bool) ([]Decision, error) {
	query := decisionSelect + ` WHERE project_id=? AND kind<>'workflow_stage'`
	if pendingOnly {
		query += ` AND answered_at=0 AND obsolete_at=0`
	}
	rows, err := db.QueryContext(ctx, query+` ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	decisions := []Decision{}
	for rows.Next() {
		decision, err := decisionRow(rows)
		if err != nil {
			return nil, err
		}
		decisions = append(decisions, decision)
	}
	return decisions, rows.Err()
}

const decisionSelect = `SELECT d.id,d.project_id,d.task_id,d.origin,d.question,d.options_json,d.answer,d.user_quote,d.answer_actor,d.answer_reason,d.created_at,d.answered_at,d.kind,d.task_launches,d.obsolete_at,d.obsolete_reason,COALESCE(e.evidence,X''),COALESCE(e.digest,'') FROM decisions d LEFT JOIN decision_evidence e ON e.decision_id=d.id`

type decisionScanner interface{ Scan(...any) error }

func decisionRow(row decisionScanner) (Decision, error) {
	var decision Decision
	var options string
	err := row.Scan(&decision.ID, &decision.ProjectID, &decision.TaskID, &decision.Origin, &decision.Question, &options, &decision.Answer, &decision.UserQuote, &decision.AnswerActor, &decision.AnswerReason, &decision.CreatedAt, &decision.AnsweredAt, &decision.Kind, &decision.TaskLaunches, &decision.ObsoleteAt, &decision.ObsoleteReason, &decision.Evidence, &decision.EvidenceDigest)
	if err == nil {
		err = json.Unmarshal([]byte(options), &decision.Options)
	}
	return decision, err
}
