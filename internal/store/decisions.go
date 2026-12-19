package store

import (
	"context"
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
}

// MergeGrantDecisionObsoleteReason identifies merge Decisions retired by an active Project grant.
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

func (db *DB) RaiseDecision(ctx context.Context, request DecisionRequest) (Decision, error) {
	if !slices.Contains([]string{"merge", "discard", "question"}, request.Kind) {
		return Decision{}, fmt.Errorf("invalid Decision kind %q", request.Kind)
	}
	if request.ProjectID < 1 || request.TaskID < 1 || strings.TrimSpace(request.Origin) == "" || strings.TrimSpace(request.Question) == "" || len(request.Options) < 1 && request.Kind != "question" {
		return Decision{}, fmt.Errorf("decision requires a Project, Task, origin, question and options")
	}
	seen := map[string]bool{}
	for _, option := range request.Options {
		if strings.TrimSpace(option) != option || option == "" || seen[option] {
			return Decision{}, fmt.Errorf("decision options must be distinct and non-empty")
		}
		seen[option] = true
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Decision{}, err
	}
	defer tx.Rollback()
	decision, err := raiseDecisionTx(ctx, tx, request)
	if err != nil {
		return Decision{}, err
	}
	if err := tx.Commit(); err != nil {
		return Decision{}, err
	}
	if err := db.PersistProject(ctx, request.ProjectID); err != nil {
		return Decision{}, err
	}
	return decision, nil
}

func raiseDecisionTx(ctx context.Context, tx *writeTx, request DecisionRequest) (Decision, error) {
	if request.Options == nil {
		request.Options = []string{}
	}
	options, err := json.Marshal(request.Options)
	if err != nil {
		return Decision{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO decisions(project_id,task_id,origin,question,options_json,created_at,kind,task_launches)
		SELECT ?,?,?,?,?,?,?,launches FROM tasks WHERE id=? AND project_id=?
		ON CONFLICT(project_id,origin) DO NOTHING`, request.ProjectID, request.TaskID, request.Origin, request.Question, string(options), time.Now().UnixMilli(), request.Kind, request.TaskID, request.ProjectID); err != nil {
		return Decision{}, err
	}
	decision, err := decisionRow(tx.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND origin=?`, request.ProjectID, request.Origin))
	if errors.Is(err, ErrNotFound) {
		return Decision{}, fmt.Errorf("decision Task does not belong to Project")
	}
	if err != nil {
		return Decision{}, err
	}
	if decision.TaskID != request.TaskID || decision.Kind != request.Kind || decision.Question != request.Question || !slices.Equal(request.Options, decision.Options) {
		return Decision{}, fmt.Errorf("decision origin %q already belongs to another question", request.Origin)
	}
	return decision, nil
}

// ReviveMergeReadyDecision reopens an unanswered merge Decision after its Project grant is revoked.
func (db *DB) ReviveMergeReadyDecision(ctx context.Context, projectID int64, origin string) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=0,obsolete_reason=''
		WHERE project_id=? AND origin=? AND kind='merge' AND answered_at=0 AND obsolete_at>0 AND obsolete_reason=?`, projectID, origin, MergeGrantDecisionObsoleteReason)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ObsoletePendingMergeReadyDecisions retires unanswered merge Decisions with the supplied reason.
func (db *DB) ObsoletePendingMergeReadyDecisions(ctx context.Context, taskID int64, reason string) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason=?
		WHERE task_id=? AND kind='merge' AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), reason, taskID)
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

// ApprovedMergeQuote returns the User's words from a merge Decision approved
// after the Task's current done, so a later done needs a new approval.
func (db *DB) ApprovedMergeQuote(ctx context.Context, taskID int64) (string, error) {
	var quote string
	err := db.QueryRowContext(ctx, `SELECT d.user_quote FROM decisions d JOIN tasks t ON t.id=d.task_id
		WHERE d.task_id=? AND d.kind='merge' AND d.answer='approve' AND d.obsolete_at=0 AND `+currentDoneSQL+`
		AND d.created_at>=(SELECT MAX(at) FROM signals WHERE task_id=t.id AND verb='done')
		ORDER BY d.id DESC LIMIT 1`, taskID).Scan(&quote)
	if errors.Is(err, ErrNotFound) {
		return "", nil
	}
	return quote, err
}

func (db *DB) AnswerDecision(ctx context.Context, projectID, id int64, answer, actor, userQuote string) (Decision, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Decision{}, err
	}
	defer tx.Rollback()
	decision, err := decisionRow(tx.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND id=? AND kind<>'workflow_stage'`, projectID, id))
	if err != nil {
		return Decision{}, err
	}
	if actor != "user" && (actor != "lead" || decision.Kind != "question") || actor == "user" && strings.TrimSpace(userQuote) == "" {
		return Decision{}, fmt.Errorf("only the User answers a %s Decision; quote their words", decision.Kind)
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
	if strings.TrimSpace(answer) == "" || len(decision.Options) > 0 && !slices.Contains(decision.Options, answer) {
		return Decision{}, fmt.Errorf("%q is not a Decision option", answer)
	}
	at := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE decisions SET answer=?,user_quote=?,answer_actor=?,answered_at=? WHERE id=? AND answered_at=0`, answer, userQuote, actor, at, id); err != nil {
		return Decision{}, err
	}
	if decision.Kind == "question" {
		body := fmt.Sprintf("Answer to your question (Decision #%d): %s", id, answer)
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages(task_id,body,created_at,status,wait_for_idle) VALUES(?,?,?,'queued',1)`, decision.TaskID, body, at); err != nil {
			return Decision{}, err
		}
	}
	if actor == "user" {
		data, err := json.Marshal(map[string]any{"decision_id": id, "option": answer, "answer_actor": actor, "user_quote": userQuote})
		if err != nil {
			return Decision{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notices(project_id,task_id,kind,summary,data_json,created_at) VALUES(?,?,'decision_answered',?,?,?)`, projectID, decision.TaskID, fmt.Sprintf("Decision #%d answered: %s", id, answer), string(data), at); err != nil {
			return Decision{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Decision{}, err
	}
	decision.Answer, decision.UserQuote, decision.AnswerActor, decision.AnsweredAt = answer, userQuote, actor, at
	if err := db.PersistProject(ctx, projectID); err != nil {
		return Decision{}, err
	}
	return decision, nil
}

func (db *DB) Decision(ctx context.Context, projectID, id int64) (Decision, error) {
	return decisionRow(db.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND id=? AND kind<>'workflow_stage'`, projectID, id))
}

const decisionSourceNoticesQuery = `SELECT n.id,n.project_id,COALESCE(n.task_id,0),n.kind,n.summary,n.data_json,n.created_at,COALESCE(n.delivered_at,0),COALESCE(n.acked_at,0)
		FROM notices n WHERE n.project_id=? AND n.id>COALESCE((SELECT last_notice_id FROM decision_notice_cursors WHERE project_id=?),0)
		UNION
		SELECT n.id,n.project_id,COALESCE(n.task_id,0),n.kind,n.summary,n.data_json,n.created_at,COALESCE(n.delivered_at,0),COALESCE(n.acked_at,0)
		FROM tasks t INDEXED BY tasks_project_state_idx JOIN notices n INDEXED BY notices_task_kind_idx ON n.task_id=t.id AND n.kind='merge_ready'
		WHERE t.project_id=? AND n.project_id=t.project_id AND t.state='active' AND ` + currentDoneSQL + `
		AND (t.autonomy_land<>'auto' OR EXISTS(
			SELECT 1 FROM task_plan_revisions r, json_each(CASE WHEN json_valid(r.plan_json) THEN r.plan_json ELSE '{}' END,'$.grants') g
			WHERE r.task_id=t.id AND r.revision=t.plan_revision
			AND json_extract(g.value,'$.name')='autonomy.merge' AND json_extract(g.value,'$.value')='ask'
			AND json_extract(g.value,'$.source') LIKE 'brief:%'
		) OR EXISTS(SELECT 1 FROM decisions d WHERE d.project_id=n.project_id AND d.origin='notice:'||n.id AND d.kind='merge' AND d.answered_at=0 AND d.obsolete_at>0 AND d.obsolete_reason='` + MergeGrantDecisionObsoleteReason + `'))
		AND NOT EXISTS(SELECT 1 FROM decisions d WHERE d.project_id=n.project_id AND d.origin='notice:'||n.id AND (d.answered_at<>0 OR d.obsolete_at=0 OR d.obsolete_reason<>'` + MergeGrantDecisionObsoleteReason + `'))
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

// AdvanceDecisionNoticeCursor marks all Notices up to id evaluated, including
// unrelated kinds and those that did not require a Decision. It is monotonic.
func (db *DB) AdvanceDecisionNoticeCursor(ctx context.Context, projectID, id int64) error {
	if _, err := db.ExecContext(ctx, `INSERT INTO decision_notice_cursors(project_id,last_notice_id) VALUES(?,?)
		ON CONFLICT(project_id) DO UPDATE SET last_notice_id=MAX(last_notice_id,excluded.last_notice_id)`, projectID, id); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// declaredHeadSQL is the head a repository Task's latest done declared, or its
// gated head when that done recorded none.
const declaredHeadSQL = `COALESCE(json_extract((SELECT data_json FROM signals WHERE task_id=t.id AND verb='done' ORDER BY id DESC LIMIT 1),'$.heads.""'),t.gated_sha)`

const mergeNotReadySQL = `(t.landed_ref<>'' OR NOT ` + currentDoneSQL + ` OR (t.landing_mode IN ('pr','greenhouse') AND NOT EXISTS(
			SELECT 1 FROM pr_observations p WHERE p.task_id=t.id AND p.pr_url=t.pr_url
			AND p.id=(SELECT MAX(id) FROM pr_observations WHERE task_id=t.id AND pr_url=t.pr_url)
			AND p.state='OPEN' AND p.head_sha=` + declaredHeadSQL + ` AND json_extract(p.checks,'$.state')='SUCCESS'
			AND p.review NOT IN ('CHANGES_REQUESTED','REVIEW_REQUIRED') AND p.mergeable='MERGEABLE')))`

const resolvedDecisionPredicate = `t.state='closed' OR (d.kind='merge' AND ` + mergeNotReadySQL + `)
		OR (d.kind='question' AND d.origin LIKE 'signal:%' AND ` + currentDeclarationSQL + `<>'ask')`

// ObsoleteTaskDecisions retires every unanswered question when its Task is torn down.
func (db *DB) ObsoleteTaskDecisions(ctx context.Context, taskID int64) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Task was closed'
		WHERE task_id=? AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), taskID)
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

// ObsoleteResolvedDecisions removes unanswered questions whose situation has
// resolved. Answered Decisions are otherwise retained.
func (db *DB) ObsoleteResolvedDecisions(ctx context.Context, projectID int64) error {
	result, err := db.ExecContext(ctx, `UPDATE decisions AS d SET obsolete_at=?,obsolete_reason=CASE
		WHEN EXISTS(SELECT 1 FROM tasks WHERE id=d.task_id AND state='closed') THEN 'Task was closed'
		WHEN d.kind='merge' THEN CASE WHEN EXISTS(SELECT 1 FROM tasks t WHERE t.id=d.task_id AND (t.landed_ref<>'' OR NOT `+currentDoneSQL+`)) THEN 'Task left merge-ready state' ELSE 'PR is no longer ready to merge' END
		ELSE 'The Worker moved on from its question' END
		WHERE d.project_id=? AND d.answered_at=0 AND d.obsolete_at=0 AND d.kind<>'workflow_stage'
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
	var closed, resolved, left bool
	if err := tx.QueryRowContext(ctx, `SELECT t.state='closed', EXISTS(SELECT 1 FROM decisions d WHERE d.id=? AND (`+resolvedDecisionPredicate+`)), t.landed_ref<>'' OR NOT `+currentDoneSQL+` FROM tasks t WHERE t.id=? AND t.project_id=?`, decision.ID, decision.TaskID, decision.ProjectID).Scan(&closed, &resolved, &left); err != nil {
		return "", err
	}
	switch {
	case closed:
		return "Task was closed", nil
	case resolved && decision.Kind == "merge" && left:
		return "Task left merge-ready state", nil
	case resolved && decision.Kind == "merge":
		return "PR is no longer ready to merge", nil
	case resolved:
		return "The Worker moved on from its question", nil
	}
	return "", nil
}

func (db *DB) Decisions(ctx context.Context, projectID int64, pendingOnly bool) ([]Decision, error) {
	if err := db.ObsoleteResolvedDecisions(ctx, projectID); err != nil {
		return nil, err
	}
	query := decisionSelect + ` WHERE project_id=? AND kind<>'workflow_stage'`
	if pendingOnly {
		query += ` AND answered_at=0 AND obsolete_at=0`
	}
	return db.queryDecisions(ctx, query+` ORDER BY id`, projectID)
}

// PendingDecisions lists unanswered Decisions without first marking resolved
// ones obsolete, so read commands work while the store is contended.
func (db *DB) PendingDecisions(ctx context.Context, projectID int64) ([]Decision, error) {
	return db.queryDecisions(ctx, decisionSelect+`
		WHERE d.project_id=? AND d.kind<>'workflow_stage' AND d.answered_at=0 AND d.obsolete_at=0
		AND EXISTS (SELECT 1 FROM tasks t WHERE t.id=d.task_id AND NOT (`+resolvedDecisionPredicate+`))
		ORDER BY d.id`, projectID)
}

func (db *DB) queryDecisions(ctx context.Context, query string, args ...any) ([]Decision, error) {
	rows, err := db.QueryContext(ctx, query, args...)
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
