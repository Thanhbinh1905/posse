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
	ObsoleteAt     int64    `json:"obsolete_at"`
	ObsoleteReason string   `json:"obsolete_reason"`
	Scope          string   `json:"-"`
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
	if _, err := tx.ExecContext(ctx, `INSERT INTO decisions(project_id,task_id,origin,question,options_json,created_at,kind)
		SELECT ?,?,?,?,?,?,? FROM tasks WHERE id=? AND project_id=?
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

// mergeReadySQL matches the merge_ready Notice of the latest done: a later done
// at the same head tells the Lead again.
const mergeReadySQL = ` FROM inbox WHERE task_id=? AND kind='merge_ready' AND json_extract(data_json,'$.once_key')=?
	AND created_at>=COALESCE((SELECT MAX(received_at) FROM events WHERE task_id=inbox.task_id AND kind='done'),0)`

func (db *DB) MergeReadyRaised(ctx context.Context, taskID int64, scope string) (raised bool, err error) {
	err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1`+mergeReadySQL+`)`, taskID, scope).Scan(&raised)
	return raised, err
}

// LastDone identifies the latest done, so a block Notice repeats on a new one.
func (db *DB) LastDone(ctx context.Context, taskID int64) (id int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM events WHERE task_id=? AND kind='done'`, taskID).Scan(&id)
	return id, err
}

func (db *DB) RecordMergeReady(ctx context.Context, n Notice, scope, title string, automatic bool) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT id,summary`+mergeReadySQL, n.TaskID, scope).Scan(&id, &n.Summary)
	if errors.Is(err, ErrNotFound) {
		err = tx.QueryRowContext(ctx, `INSERT INTO inbox(project_id,task_id,kind,summary,data_json,created_at) VALUES(?,?,'merge_ready',?,?,?) RETURNING id`, n.ProjectID, n.TaskID, n.Summary, n.DataJSON, n.CreatedAt).Scan(&id)
	}
	if err != nil {
		return err
	}
	if automatic {
		_, err = tx.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Current Project merge grant makes User approval unnecessary' WHERE task_id=? AND kind='merge' AND answered_at=0 AND obsolete_at=0`, n.CreatedAt, n.TaskID)
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE decisions AS d SET obsolete_at=?,obsolete_reason='Replaced by a newer merge Decision'
			WHERE d.task_id=? AND d.kind='merge' AND d.answered_at=0 AND d.obsolete_at=0 AND `+mergeScopeSQL+` IS NOT ?`, n.CreatedAt, n.TaskID, scope); err != nil {
			return err
		}
		var asked bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM decisions d WHERE`+currentMergeDecisionSQL+` AND (d.answer='approve' OR d.origin NOT LIKE ?||'%'))`, n.TaskID, scope, greenhouseBypassOrigin).Scan(&asked); err != nil {
			return err
		} else if asked {
			return tx.Commit()
		}
		origin := fmt.Sprintf("notice:%d", id)
		d, raiseErr := raiseDecisionTx(ctx, tx, DecisionRequest{ProjectID: n.ProjectID, TaskID: n.TaskID, Origin: origin, Kind: "merge", Question: "Merge " + title + "? " + n.Summary, Options: []string{"approve", "decline"}})
		if raiseErr != nil {
			return raiseErr
		}
		_, err = tx.ExecContext(ctx, `UPDATE decisions SET obsolete_at=0,obsolete_reason='' WHERE id=? AND answered_at=0`, d.ID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

// LatestMergeDecision prefers a Decision for scope; it counts only when its Scope equals scope.
func (db *DB) LatestMergeDecision(ctx context.Context, taskID int64, scope string, pending bool) (d Decision, err error) {
	err = db.QueryRowContext(ctx, `SELECT d.id,d.answer,d.user_quote,COALESCE(`+mergeScopeSQL+`,'') AS scope FROM decisions d
		WHERE d.task_id=? AND d.kind='merge' AND d.origin NOT LIKE 'authority:%' AND d.obsolete_at=0 AND (d.answered_at=0)=?
		ORDER BY scope=? DESC,d.answered_at DESC,d.id DESC LIMIT 1`, taskID, pending, scope).Scan(&d.ID, &d.Answer, &d.UserQuote, &d.Scope)
	if errors.Is(err, ErrNotFound) {
		return d, nil
	}
	return d, err
}

const greenhouseBypassOrigin = "greenhouse-bypass:"

const mergeScopeSQL = `CASE WHEN d.origin LIKE 'notice:%' THEN (SELECT json_extract(data_json,'$.once_key') FROM inbox WHERE id=CAST(substr(d.origin,8) AS INTEGER)) ELSE substr(d.origin,instr(d.origin,'|')+1) END`

const currentMergeDecisionSQL = ` d.task_id=? AND d.kind='merge' AND d.origin NOT LIKE 'authority:%' AND d.obsolete_at=0 AND ` + mergeScopeSQL + `=?`

// RequireMergeDecision matches a Greenhouse bypass only by its exact question,
// so changed findings need a new answer.
func (db *DB) RequireMergeDecision(ctx context.Context, projectID, taskID int64, scope, question string, bypass bool) (Decision, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Decision{}, err
	}
	defer tx.Rollback()
	pending, err := decisionRow(tx.QueryRowContext(ctx, decisionSelect+` WHERE`+currentMergeDecisionSQL+`
		AND d.answered_at=0 AND (d.origin LIKE ?||'%')=? AND (NOT ? OR d.question=?) ORDER BY d.id DESC LIMIT 1`, taskID, scope, greenhouseBypassOrigin, bypass, bypass, question))
	if !errors.Is(err, ErrNotFound) {
		return pending, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Replaced by a newer merge Decision'
		WHERE task_id=? AND kind='merge' AND answered_at=0 AND obsolete_at=0 AND (origin LIKE ?||'%')=?`, time.Now().UnixMilli(), taskID, greenhouseBypassOrigin, bypass); err != nil {
		return Decision{}, err
	}
	var last int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM decisions WHERE task_id=?`, taskID).Scan(&last); err != nil {
		return Decision{}, err
	}
	origin := "no-ci:"
	if bypass {
		origin = greenhouseBypassOrigin
	}
	decision, err := raiseDecisionTx(ctx, tx, DecisionRequest{ProjectID: projectID, TaskID: taskID, Origin: fmt.Sprintf("%s%d:%d|%s", origin, taskID, last, scope), Kind: "merge", Question: question, Options: []string{"approve", "decline"}})
	if err != nil {
		return Decision{}, err
	}
	return decision, tx.Commit()
}

func (db *DB) ApprovedGreenhouseBypass(ctx context.Context, taskID int64, scope, question string) (Decision, error) {
	return decisionRow(db.QueryRowContext(ctx, decisionSelect+` WHERE`+currentMergeDecisionSQL+`
		AND d.origin LIKE ?||'%' AND d.question=? AND d.answer='approve' ORDER BY d.id DESC LIMIT 1`, taskID, scope, greenhouseBypassOrigin, question))
}

func (db *DB) UseGreenhouseBypass(ctx context.Context, id int64, head string) error {
	_, err := db.ExecContext(ctx, `UPDATE decisions SET answer_reason=json_object('bypassed_head',?) WHERE id=?`, head, id)
	return err
}

func (db *DB) UsedGreenhouseBypasses(ctx context.Context, taskID int64) ([]Decision, error) {
	return db.queryDecisions(ctx, decisionSelect+` WHERE d.task_id=? AND d.origin LIKE ?||'%' AND d.answer_reason<>'' ORDER BY d.id`, taskID, greenhouseBypassOrigin)
}

func (db *DB) AnswerDecision(ctx context.Context, projectID, id int64, answer, actor, userQuote string, pause ...bool) (Decision, error) {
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
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages(task_id,body,created_at,status,wait_for_idle,pause) VALUES(?,?,?,'queued',0,?)`, decision.TaskID, body, at, slices.Contains(pause, true)); err != nil {
			return Decision{}, err
		}
	}
	if actor == "user" {
		data, err := json.Marshal(map[string]any{"decision_id": id, "option": answer, "answer_actor": actor, "user_quote": userQuote})
		if err != nil {
			return Decision{}, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox(project_id,task_id,kind,summary,data_json,created_at) VALUES(?,?,'decision_answered',?,?,?)`, projectID, decision.TaskID, fmt.Sprintf("Decision #%d answered: %s", id, answer), string(data), at); err != nil {
			return Decision{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Decision{}, err
	}
	decision.Answer, decision.UserQuote, decision.AnswerActor, decision.AnsweredAt = answer, userQuote, actor, at
	return decision, nil
}

func (db *DB) Decision(ctx context.Context, projectID, id int64) (Decision, error) {
	return decisionRow(db.QueryRowContext(ctx, decisionSelect+` WHERE project_id=? AND id=? AND kind<>'workflow_stage'`, projectID, id))
}

const declaredHeadSQL = `COALESCE(json_extract((SELECT data_json FROM events WHERE task_id=t.id AND kind='done' ORDER BY id DESC LIMIT 1),'$.heads.""'),r.gated_sha)`

const mergeNotReadySQL = `((` + taskMergedSQL + `) OR NOT ` + currentDoneSQL + ` OR EXISTS(
			SELECT 1 FROM task_members r JOIN deliveries p ON p.task_id=r.task_id AND p.repo=r.repo AND p.pr_url=r.pr_url
			WHERE r.task_id=t.id AND r.state<>'merged' AND p.state='CLOSED')
		OR EXISTS (SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.landing_mode IN ('pr','greenhouse') AND NOT EXISTS(
			SELECT 1 FROM deliveries p WHERE p.task_id=r.task_id AND p.repo=r.repo AND p.pr_url=r.pr_url
			AND p.id=(SELECT MAX(id) FROM deliveries WHERE task_id=r.task_id AND repo=r.repo AND pr_url=r.pr_url)
			AND p.state='OPEN' AND p.head_sha=` + declaredHeadSQL + ` AND json_extract(p.checks,'$.state')='SUCCESS'
			AND p.review NOT IN ('CHANGES_REQUESTED','REVIEW_REQUIRED') AND p.mergeable='MERGEABLE')))`

const currentQuestionDeclarationSQL = `COALESCE((SELECT s.kind FROM events s WHERE s.id=(SELECT MAX(id) FROM events WHERE task_id=t.id AND kind IN ('done','ask','fail'))
	AND s.received_at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)
	AND s.received_at >= COALESCE((SELECT MAX(created_at) FROM messages WHERE task_id=t.id AND status='delivered'),0)),'')`

const resolvedDecisionPredicate = `t.state='closed' OR (d.kind='merge' AND ` + mergeNotReadySQL + `)
		OR (d.kind='question' AND d.origin LIKE 'signal:%' AND ` + currentQuestionDeclarationSQL + `<>'ask')`

// ObsoleteTaskDecisions retires every unanswered question when its Task is torn down.
func (db *DB) ObsoleteTaskDecisions(ctx context.Context, taskID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE decisions SET obsolete_at=?,obsolete_reason='Task was closed'
		WHERE task_id=? AND answered_at=0 AND obsolete_at=0`, time.Now().UnixMilli(), taskID)
	return err
}

// ObsoleteResolvedDecisions removes unanswered questions whose situation has
// resolved. Answered Decisions are otherwise retained.
func (db *DB) ObsoleteResolvedDecisions(ctx context.Context, projectID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE decisions AS d SET obsolete_at=?,obsolete_reason=CASE
		WHEN EXISTS(SELECT 1 FROM tasks WHERE id=d.task_id AND state='closed') THEN 'Task was closed'
		WHEN d.kind='merge' THEN CASE WHEN EXISTS(SELECT 1 FROM tasks t WHERE t.id=d.task_id AND ((`+taskMergedSQL+`) OR NOT `+currentDoneSQL+`)) THEN 'Task left merge-ready state' ELSE 'PR is no longer ready to merge' END
		ELSE 'The Worker moved on from its question' END
		WHERE d.project_id=? AND d.answered_at=0 AND d.obsolete_at=0 AND d.kind<>'workflow_stage'
		AND EXISTS(SELECT 1 FROM tasks t WHERE t.id=d.task_id AND (`+resolvedDecisionPredicate+`))`, time.Now().UnixMilli(), projectID)
	return err
}

func decisionObsoleteReason(ctx context.Context, tx *writeTx, decision Decision) (string, error) {
	var closed, resolved, left bool
	if err := tx.QueryRowContext(ctx, `SELECT t.state='closed', EXISTS(SELECT 1 FROM decisions d WHERE d.id=? AND (`+resolvedDecisionPredicate+`)), (`+taskMergedSQL+`) OR NOT `+currentDoneSQL+` FROM tasks t WHERE t.id=? AND t.project_id=?`, decision.ID, decision.TaskID, decision.ProjectID).Scan(&closed, &resolved, &left); err != nil {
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
	query := decisionSelect + ` WHERE project_id=? AND kind<>'workflow_stage' AND origin NOT LIKE 'authority:%'`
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

const decisionSelect = `SELECT d.id,d.project_id,d.task_id,d.origin,d.question,d.options_json,d.answer,d.user_quote,d.answer_actor,d.answer_reason,d.created_at,d.answered_at,d.kind,d.obsolete_at,d.obsolete_reason FROM decisions d`

type decisionScanner interface{ Scan(...any) error }

func decisionRow(row decisionScanner) (Decision, error) {
	var decision Decision
	var options string
	err := row.Scan(&decision.ID, &decision.ProjectID, &decision.TaskID, &decision.Origin, &decision.Question, &options, &decision.Answer, &decision.UserQuote, &decision.AnswerActor, &decision.AnswerReason, &decision.CreatedAt, &decision.AnsweredAt, &decision.Kind, &decision.ObsoleteAt, &decision.ObsoleteReason)
	if err == nil {
		err = json.Unmarshal([]byte(options), &decision.Options)
	}
	return decision, err
}
