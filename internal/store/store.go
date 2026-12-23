package store

import (
	"cmp"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pressly/goose/v3"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	dbgen "github.com/thanhbinh1905/posse/internal/store/sqlc"
	"modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationFiles embed.FS

type DB struct {
	watches sync.Map
	*sql.DB
	Path    string
	queries *dbgen.Queries
}

var ErrNotFound = sql.ErrNoRows
var ErrStateRace = errors.New("Task state changed concurrently")
var ErrMessageDeliveryInProgress = errors.New("a message delivery is already in progress")
var ErrBusy = errors.New("database contention; retry the operation")

const sqliteBusyTimeoutMillis = 5000
const baselineMigrationVersion int64 = 20261219234227

var latestMigrationVersion = func() int64 {
	entries, _ := fs.ReadDir(migrationFiles, "migrations")
	latest := int64(0)
	for _, entry := range entries {
		prefix, _, _ := strings.Cut(entry.Name(), "_")
		if version, err := strconv.ParseInt(prefix, 10, 64); err == nil && version > latest {
			latest = version
		}
	}
	return latest
}()

const storeOpenMigrationBudget = 30 * time.Second
const migrationLockStallBudget = 5 * time.Second
const migrationHeartbeatInterval = 500 * time.Millisecond

// Observation lock waits stay short enough to defer contended work within
// the overall reconciliation budget.
const ObservationWriteBudget = 3 * time.Second
const ObservationWriteBusyTimeout = 250 * time.Millisecond
const reconcileWriteBusyTimeoutMillis = int(ObservationWriteBusyTimeout / time.Millisecond)

// IsBusy reports whether err represents SQLite lock contention, so callers can
// distinguish an invalid write from one that should be retried.
func IsBusy(err error) bool {
	return errors.Is(err, ErrBusy) || isBusyErr(err)
}

// IsSQLiteBusy reports whether err contains a SQLite lock wait that timed
// out, as opposed to a Posse file lock or an exhausted budget.
func IsSQLiteBusy(err error) bool {
	return isBusyErr(err)
}

// IsOnlyBusy reports whether every constituent error represents transient
// store contention. Unlike IsBusy, it does not classify a joined error as
// transient when any constituent failure is non-contention.
func IsOnlyBusy(err error) bool {
	if err == nil {
		return false
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		if len(causes) == 0 {
			return IsBusy(err)
		}
		for _, cause := range causes {
			if !IsOnlyBusy(cause) {
				return false
			}
		}
		return true
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		return IsOnlyBusy(wrapped.Unwrap())
	}
	return IsBusy(err)
}

// WithoutBusy removes transient contention failures from an error tree while
// retaining wrappers and non-contention failures for diagnostics.
func WithoutBusy(err error) error {
	if err == nil {
		return nil
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var retained []error
		for _, cause := range joined.Unwrap() {
			if remaining := WithoutBusy(cause); remaining != nil {
				retained = append(retained, remaining)
			}
		}
		return errors.Join(retained...)
	}
	if wrapped, ok := err.(interface{ Unwrap() error }); ok {
		cause := wrapped.Unwrap()
		remaining := WithoutBusy(cause)
		if remaining == nil {
			return nil
		}
		prefix := strings.TrimSuffix(err.Error(), cause.Error())
		return fmt.Errorf("%s%w", prefix, remaining)
	}
	if IsBusy(err) {
		return nil
	}
	return err
}

// IsStorageError identifies SQLite and database/sql no-row errors so command
// boundaries can return a typed storage failure instead of an internal error.
func IsStorageError(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) || errors.Is(err, sql.ErrNoRows)
}

func isBusyErr(err error) bool {
	if err == nil {
		return false
	}
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) && (sqliteErr.Code()&0xff == 5 || sqliteErr.Code()&0xff == 6) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") || strings.Contains(msg, "sqlite_locked") || strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked")
}

func retryableContention(err error) error {
	if err == nil || errors.Is(err, ErrBusy) {
		return err
	}
	if !isBusyErr(err) && !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return fmt.Errorf("%w: %v", ErrBusy, err)
}

func (db *DB) withBusyTimeout(ctx context.Context, timeoutMillis int, operation func(*sql.Conn) error) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return retryableContention(err)
	}
	timeoutMillis = min(timeoutMillis, writeBusyTimeout(ctx))
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout="+strconv.Itoa(timeoutMillis)); err != nil {
		return errors.Join(retryableContention(err), restoreBusyTimeoutAndClose(conn))
	}
	err = operation(conn)
	return errors.Join(retryableContention(err), restoreBusyTimeoutAndClose(conn))
}

func Open(home string) (*DB, error) {
	return OpenWithBusyTimeout(home, sqliteBusyTimeoutMillis*time.Millisecond)
}

func OpenWithBusyTimeout(home string, busyTimeout time.Duration) (*DB, error) {
	if home == "" {
		return nil, fmt.Errorf("POSSE_HOME is empty")
	}
	if busyTimeout <= 0 {
		return nil, fmt.Errorf("SQLite busy timeout must be positive")
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("create POSSE_HOME: %w", err)
	}
	path := filepath.Join(home, "posse.db")
	db, err := openAtWithBusyTimeout(path, storeOpenMigrationBudget, busyTimeout)
	if err != nil {
		return nil, err
	}
	_ = db.BackupDaily(time.Now())
	return db, nil
}

func openAtWithBusyTimeout(path string, timeout, busyTimeout time.Duration) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	result, err := openPool(path, busyTimeout)
	if err != nil {
		return nil, err
	}
	if version, err := result.SchemaVersion(ctx); err == nil && version == latestMigrationVersion {
		return result, nil
	}
	_ = result.Close()
	lock, err := awaitMigrationLock(ctx, path)
	if err != nil {
		return nil, retryableContention(err)
	}
	defer lock.Close()
	defer beatMigrationLock(path)()
	// Reopen under the lock in case a migration replaced the file meanwhile.
	if result, err = openPool(path, busyTimeout); err != nil {
		return nil, err
	}
	if err := result.migrate(ctx); err != nil {
		_ = result.Close()
		return nil, retryableContention(err)
	}
	return result, nil
}

func openPool(path string, busyTimeout time.Duration) (*DB, error) {
	fileURL := (&url.URL{Scheme: "file", Path: path}).String()
	// WAL with synchronous=NORMAL stays consistent after a crash and syncs only
	// at checkpoints, so commits do not wait on fsync behind other writers.
	dsn := fileURL + "?_pragma=busy_timeout(" + strconv.FormatInt(busyTimeout.Milliseconds(), 10) + ")&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)&_txlock=immediate"
	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(4)
	database.SetMaxIdleConns(2)
	result := &DB{DB: database, Path: path}
	result.queries = dbgen.New(result)
	return result, nil
}

// LegacySchemaError is a database written by a release before the baseline
// migration. This binary refuses to open it and directs the User to the archive rollback.
type LegacySchemaError struct{ Version int64 }

func (e *LegacySchemaError) Error() string {
	return fmt.Sprintf("posse.db is at schema version %d, from before the baseline", e.Version)
}

// SchemaVersion is the highest applied goose version, 0 for an empty file.
func (db *DB) SchemaVersion(ctx context.Context) (int64, error) {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type='table' AND name='goose_db_version')`).Scan(&exists); err != nil || !exists {
		return 0, err
	}
	var version int64
	err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version_id),0) FROM goose_db_version WHERE is_applied=1`).Scan(&version)
	return version, err
}

func (db *DB) migrate(ctx context.Context) error {
	version, err := db.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	if PreBaseline(version) {
		return &LegacySchemaError{Version: version}
	}
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
		return err
	}
	migrations, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		return err
	}
	provider, err := goose.NewProvider(goose.DialectSQLite3, db.DB, migrations, goose.WithAllowOutofOrder(true))
	if err != nil {
		return err
	}
	_, err = provider.Up(ctx)
	return err
}

type State string

const (
	StateQueued State = "queued"
	StateActive State = "active"
	StateClosed State = "closed"
)

const (
	ClosedMerged    = "merged"
	ClosedReported  = "reported"
	ClosedDiscarded = "discarded"
)

func (db *DB) ClaimQueuedTask(ctx context.Context, projectID, taskID int64, expectedPlanRevision, maxWorkers int, branch string, processID int) (bool, error) {
	if maxWorkers < 1 || processID < 1 {
		return false, fmt.Errorf("worker limit and process id are required")
	}
	sequence, valid := taskBranchSequence(branch)
	if branch != "" && (!valid || sequence < 1) {
		return false, fmt.Errorf("invalid Task branch %q", branch)
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var state State
	var taskSequence, planRevision int
	if err := tx.QueryRowContext(ctx, `SELECT state,seq,plan_revision FROM tasks WHERE id=? AND project_id=?`, taskID, projectID).Scan(&state, &taskSequence, &planRevision); err != nil {
		return false, err
	}
	if state != StateQueued || planRevision != expectedPlanRevision || branch != "" && sequence != taskSequence {
		return false, nil
	}
	q := db.queries.WithTx(tx.Tx)
	active, err := activeWorkerCount(ctx, q, projectID, 0)
	if err != nil {
		return false, err
	}
	if active >= maxWorkers {
		return false, nil
	}
	if branch != "" {
		var branchExists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE project_id=? AND branch=?)`, projectID, branch).Scan(&branchExists); err != nil {
			return false, err
		}
		if branchExists {
			return false, ErrTaskBranchExists
		}
	}
	if err := setStateTx(ctx, tx, taskID, StateQueued, StateActive, ""); err != nil {
		return false, err
	}
	if branch != "" {
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET branch=?,updated_at=? WHERE id=? AND project_id=? AND state='active' AND branch=''`, branch, time.Now().UnixMilli(), taskID, projectID)
		if err != nil {
			return false, err
		}
		changed, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		if changed != 1 {
			return false, ErrStateRace
		}
	}
	bootID, startTime, _ := ProcessIdentityForPID(processID)
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `INSERT INTO actions(project_id,task_id,command,step,owner_pid,owner_boot_id,owner_start_time,updated_at,payload_json) VALUES(?,?,'start','done:task.admission',?,?,?,?, '{}')`, projectID, taskID, processID, bootID, startTime, now); err != nil {
		if isUniqueConstraint(err) {
			return false, ErrActionOwned
		}
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// CloseTask closes a queued or active Task with reason. A closed Task never reopens.
func (db *DB) CloseTask(ctx context.Context, taskID int64, reason string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := closeTx(ctx, tx, taskID, reason); err != nil {
		return err
	}
	return tx.Commit()
}

// CloseTaskDiscarded closes a Task as discarded after a recorded User quote (I2).
// An empty quote uses the approval the action recorded before.
func (db *DB) CloseTaskDiscarded(ctx context.Context, taskID int64, quote string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if strings.TrimSpace(quote) != "" {
		if _, err := tx.ExecContext(ctx, recordAuthoritySQL, "discard", quote, "user", "", "", "", time.Now().UnixMilli(), taskID); err != nil {
			return err
		}
	} else {
		var approved bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM decisions WHERE task_id=? AND kind='discard' AND origin LIKE 'authority:%' AND answer='approve')`, taskID).Scan(&approved); err != nil {
			return err
		}
		if !approved {
			return fmt.Errorf("recorded User approval for discard is required")
		}
	}
	if err := closeTx(ctx, tx, taskID, ClosedDiscarded); err != nil {
		return err
	}
	return tx.Commit()
}

func closeTx(ctx context.Context, tx *writeTx, taskID int64, reason string) error {
	var state State
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id=?`, taskID).Scan(&state); err != nil {
		return err
	}
	if state == StateClosed {
		return fmt.Errorf("%w: Task %d is already closed", ErrStateRace, taskID)
	}
	return setStateTx(ctx, tx, taskID, state, StateClosed, reason)
}

func setStateTx(ctx context.Context, tx *writeTx, taskID int64, expected, next State, reason string) error {
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET state=?,close_reason=?,updated_at=? WHERE id=? AND state=?`, next, reason, now, taskID, expected)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return fmt.Errorf("%w: Task %d is not %q", ErrStateRace, taskID, expected)
	}
	_, err = tx.ExecContext(ctx, `UPDATE projects SET last_activity_at=? WHERE id=(SELECT project_id FROM tasks WHERE id=?)`, now, taskID)
	return err
}

const recordAuthoritySQL = `INSERT INTO decisions(project_id,task_id,origin,kind,question,options_json,answer,user_quote,answer_actor,answer_reason,created_at,answered_at)
 SELECT project_id,id,'authority:'||hex(randomblob(16)),?1,?1||' '||title||'?', '["approve"]','approve',?2,?3,
 json_object('branch_sha',?4,'grant_source',?5,'observed_config',?6),?7,?7 FROM tasks WHERE id=?8`

func (db *DB) RecordMergeAuthority(ctx context.Context, taskID int64, quote, actor, grantSource, observedConfig string) error {
	if actor != "user" && actor != "lead" {
		return fmt.Errorf("invalid merge authority actor %q", actor)
	}
	_, err := db.ExecContext(ctx, recordAuthoritySQL, "merge", quote, actor, "", grantSource, observedConfig, time.Now().UnixMilli(), taskID)
	return err
}

func (db *DB) RecordApprovalWithBranch(ctx context.Context, taskID int64, action, quote, branchSHA string) error {
	if strings.TrimSpace(quote) == "" {
		return fmt.Errorf("user approval quote is required")
	}
	_, err := db.ExecContext(ctx, recordAuthoritySQL, action, quote, "user", branchSHA, "", "", time.Now().UnixMilli(), taskID)
	return err
}

func (db *DB) LatestApprovalBranchSHA(ctx context.Context, taskID int64, action string) (string, error) {
	var branchSHA string
	err := db.QueryRowContext(ctx, `SELECT json_extract(answer_reason,'$.branch_sha') FROM decisions WHERE origin LIKE 'authority:%' AND answer='approve' AND task_id=? AND kind=? ORDER BY answered_at DESC,id DESC LIMIT 1`, taskID, action).Scan(&branchSHA)
	return branchSHA, err
}

func (db *DB) HasApproval(ctx context.Context, taskID int64, action string) (bool, error) {
	var count int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM decisions WHERE origin LIKE 'authority:%' AND answer='approve' AND task_id=? AND kind=?`, taskID, action).Scan(&count)
	return count > 0, err
}

func (db *DB) LatestApprovalQuote(ctx context.Context, taskID int64, action string) (string, error) {
	var quote string
	err := db.QueryRowContext(ctx, `SELECT user_quote FROM decisions WHERE origin LIKE 'authority:%' AND answer='approve' AND task_id=? AND kind=? ORDER BY answered_at DESC,id DESC LIMIT 1`, taskID, action).Scan(&quote)
	return quote, err
}

// TransitionWithoutUnmergedWork tears a finished (done) Task down without a
// User-approved discard. The caller must have verified that the Task has

// TaskEverWorked reports whether a Worker of the Task ever started a turn or
// declared anything. The fail Posse records for a failed start does not count.
func (db *DB) TaskEverWorked(ctx context.Context, taskID int64) (bool, error) {
	var worked bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND (kind IN `+turnRunningSQL+` OR kind IN ('worked','ask','done') OR (kind='fail' AND COALESCE(json_extract(data_json,'$.source'),'')<>'start')))`, taskID).Scan(&worked)
	return worked, err
}

func (db *DB) CreateTask(ctx context.Context, projectID int64, task Task) (int64, error) {
	if task.SkillsJSON == "" {
		task.SkillsJSON = "[]"
	}
	now := time.Now().UnixMilli()
	if task.State == "" {
		task.State = StateActive
	}
	if task.State != StateActive && task.State != StateQueued {
		return 0, fmt.Errorf("new Task must begin active or queued")
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	queries := db.queries.WithTx(tx.Tx)
	result, err := queries.InsertTask(ctx, dbgen.InsertTaskParams{
		ProjectID: projectID, Seq: int64(task.Seq), Type: task.Type, ReviewsTaskID: nullableID(task.ReviewsTaskID),
		Title: task.Title, PrTitle: task.PRTitle, ShortName: task.ShortName, State: string(task.State), Profile: task.Profile, Harness: task.Harness, Model: task.Model, SkillsJson: task.SkillsJSON, DispatchRule: task.DispatchRule,
		AutonomyMerge: task.AutonomyMerge,
		Branch:        task.Branch, WorktreePath: task.WorktreePath,
		HerdrWorkspaceID: task.HerdrWorkspaceID, PaneID: task.PaneID, PaneLabel: task.PaneLabel,
		AgentName: task.AgentName, AgentSession: task.AgentSession, AgentSessionKind: task.AgentSessionKind,
		LastWorktreeHash: task.LastWorktreeHash,
		LastProgressAt:   task.LastProgressAt, AgentAbsentSince: task.AgentAbsentSince, CreatedAt: now, UpdatedAt: now,
		ReportKind: task.ReportKind,
	})
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if len(task.ReviewTargets) != 0 {
		if task.Type != "review" {
			return 0, ErrReviewVerdictType
		}
		if err := insertReviewTargets(ctx, tx, id, task.ReviewTargets); err != nil {
			return 0, err
		}
	}
	if err := insertTaskMembersTx(ctx, tx, projectID, id, task, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

func nullableID(id int64) sql.NullInt64 {
	if id == 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: id, Valid: true}
}

func insertTaskMembersTx(ctx context.Context, tx *writeTx, projectID, taskID int64, task Task, now int64) error {
	members := []TaskRepo{}
	var plan Plan
	if task.Admission != nil {
		plan = *task.Admission
	} else if task.PlanJSON != "" {
		if err := json.Unmarshal([]byte(task.PlanJSON), &plan); err != nil {
			return err
		}
	}
	for _, member := range plan.Execution.Members {
		path := ""
		if task.WorktreePath != "" {
			path = filepath.Join(task.WorktreePath, member.Path)
		}
		members = append(members, TaskRepo{Repo: member.Name, WorktreePath: path, BaseRef: member.Base, TargetBranch: member.Target, MergeMode: member.Delivery, State: TaskRepoOpen})
	}
	if len(members) == 0 {
		var name string
		err := tx.QueryRowContext(ctx, `SELECT name FROM members WHERE project_id=? AND path='.' AND status='active'`, projectID).Scan(&name)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil {
			members = append(members, TaskRepo{Repo: name, WorktreePath: task.WorktreePath, BaseRef: task.BaseRef, TargetBranch: task.TargetBranch, MergeMode: task.MergeMode, State: TaskRepoOpen, GatedSHA: task.GatedSHA, PRURL: task.PRURL, MergedRef: task.MergedRef})
		}
	}
	for _, member := range members {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_members(task_id,repo,worktree_path,base_ref,target_branch,landing_mode,state,gated_sha,pr_url,landed_ref,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, taskID, member.Repo, member.WorktreePath, member.BaseRef, member.TargetBranch, member.MergeMode, member.State, member.GatedSHA, member.PRURL, member.MergedRef, now); err != nil {
			return err
		}
	}
	return nil
}

type TaskLaunchIdentity struct {
	TaskID          int64  `toml:"task_id" json:"task_id"`
	LaunchNumber    int    `toml:"launch_number" json:"launch_number"`
	PlanRevision    int    `toml:"plan_revision,omitempty" json:"plan_revision"`
	Profile         string `toml:"profile" json:"profile"`
	ConfiguredModel string `toml:"configured_model" json:"configured_model"`
	ModelKnown      bool   `toml:"model_known" json:"model_known"`
}

type Task struct {
	db            *DB
	project       string
	Admission     *Plan `toml:"-"`
	PlanRevision  int   `toml:"-"`
	QueuePriority int64 `toml:"queue_priority,omitempty"`

	ID            int64  `toml:"id"`
	ProjectID     int64  `toml:"project_id"`
	Seq           int    `toml:"seq"`
	Type          string `toml:"type"`
	ReviewsTaskID int64  `toml:"reviews_task_id"`
	Title         string `toml:"title"`
	PRTitle       string `toml:"pr_title,omitempty"`
	ShortName     string `toml:"short_name"`
	State         State  `toml:"state"`
	CloseReason   string `toml:"close_reason,omitempty"`
	// Declared is the Worker's current declaration: done, ask or fail. A
	// declaration stops being current when a later launch starts or a later
	// Lead message is delivered.
	Declared string `toml:"declared,omitempty"`
	// Merging is true while a merge action is pending or a current done has a
	// recorded merge head.
	Merging bool `toml:"-"`
	// DoneRefused holds the skills of a refused done newer than any declaration.
	DoneRefused          string         `toml:"-"`
	Profile              string         `toml:"profile"`
	Harness              string         `toml:"harness"`
	Model                string         `toml:"model"`
	SkillsJSON           string         `toml:"-"`
	DispatchRule         string         `toml:"dispatch_rule"`
	PlanJSON             string         `toml:"plan_json,omitempty"`
	MergeMode            string         `toml:"landing_mode"`
	AutonomyMerge        string         `toml:"autonomy_land"`
	Branch               string         `toml:"branch"`
	BaseRef              string         `toml:"base_ref"`
	TargetBranch         string         `toml:"target_branch"`
	WorktreePath         string         `toml:"worktree_path"`
	Launches             int            `toml:"launches"`
	ReviewTargets        []ReviewTarget `toml:"-"`
	GatedSHA             string         `toml:"gated_sha"`
	HerdrWorkspaceID     string         `toml:"herdr_workspace_id"`
	PaneID               string         `toml:"pane_id"`
	PaneLabel            string         `toml:"pane_label"`
	AgentName            string         `toml:"agent_name"`
	AgentSession         string         `toml:"agent_session"`
	AgentSessionKind     string         `toml:"agent_session_kind"`
	AgentAbsentSince     int64          `toml:"agent_absent_since"`
	AgentStatus          string         `toml:"agent_status,omitempty"`
	AgentStatusSince     int64          `toml:"agent_status_since,omitempty"`
	AgentServerStartedAt string         `toml:"agent_server_started_at"`
	PRURL                string         `toml:"pr_url"`
	MergedRef            string         `toml:"landed_ref"`
	LastWorktreeHash     string         `toml:"last_worktree_hash"`
	LastProgressAt       int64          `toml:"last_progress_at"`
	CreatedAt            int64          `toml:"created_at"`
	UpdatedAt            int64          `toml:"updated_at"`
	ReportKind           string         `toml:"report_kind,omitempty"`
	ReportDigest         string         `toml:"report_digest,omitempty"`
	ReportManifestJSON   string         `toml:"report_manifest_json,omitempty"`
	ContainmentMarker    string         `toml:"containment_marker,omitempty"`
}

func (db *DB) CreateTaskWithSequence(ctx context.Context, projectID int64, projectName string, task Task, occupied func(int) (bool, error)) (int64, int, error) {
	return db.createTaskWithSequence(ctx, projectID, projectName, task, "", 0, occupied, 0)
}

func (db *DB) CreateTaskWithSequenceAndIntent(ctx context.Context, projectID int64, projectName string, task Task, command string, processID int, occupied func(int) (bool, error)) (int64, int, error) {
	return db.createTaskWithSequenceAndIntentWithinLimit(ctx, projectID, projectName, task, command, processID, 0, occupied)
}

func (db *DB) CreateTaskWithSequenceAndIntentWithinLimit(ctx context.Context, projectID int64, projectName string, task Task, command string, processID, maxWorkers int, occupied func(int) (bool, error)) (int64, int, error) {
	return db.createTaskWithSequenceAndIntentWithinLimit(ctx, projectID, projectName, task, command, processID, maxWorkers, occupied)
}

func (db *DB) createTaskWithSequenceAndIntentWithinLimit(ctx context.Context, projectID int64, projectName string, task Task, command string, processID, maxWorkers int, occupied func(int) (bool, error)) (int64, int, error) {
	if command == "" || processID < 1 {
		return 0, 0, fmt.Errorf("intent command and process id are required")
	}
	return db.createTaskWithSequence(ctx, projectID, projectName, task, command, processID, occupied, maxWorkers)
}

var ErrTaskBranchExists = errors.New("Task branch already used")
var ErrTaskBranchSequenceMismatch = errors.New("Task branch does not match allocated Task sequence")
var ErrWorkerLimit = errors.New("worker limit reached during admission")

const nextTaskSequenceQuery = `SELECT MAX(p.next_seq, COALESCE((SELECT MAX(seq) FROM tasks WHERE project_id=p.id),0)+1) FROM projects p WHERE p.id=?`

// NextTaskSequence returns the next sequence from the Project counter and Task rows.
func (db *DB) NextTaskSequence(ctx context.Context, projectID int64) (int, error) {
	var sequence int
	err := db.QueryRowContext(ctx, nextTaskSequenceQuery, projectID).Scan(&sequence)
	return sequence, err
}

// TaskBranchName returns the stable Git branch for a Task sequence.
func TaskBranchName(sequence int) string {
	return "posse/t" + strconv.Itoa(sequence)
}

func taskBranchSequence(branch string) (int, bool) {
	const prefix = "posse/t"
	if !strings.HasPrefix(branch, prefix) {
		return 0, false
	}
	digits := strings.TrimPrefix(branch, prefix)
	if digits == "" || strings.Trim(digits, "0123456789") != "" {
		return 0, false
	}
	sequence, err := strconv.Atoi(digits)
	return sequence, err == nil && sequence > 0 && strconv.Itoa(sequence) == digits
}

func (db *DB) TaskBranchExists(ctx context.Context, projectID int64, branch string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE project_id=? AND branch=?)`, projectID, branch).Scan(&exists)
	return exists, err
}

func (db *DB) createTaskWithSequence(ctx context.Context, projectID int64, projectName string, task Task, intentCommand string, processID int, occupied func(int) (bool, error), maxWorkers int) (int64, int, error) {
	if task.ShortName == "" {
		return 0, 0, fmt.Errorf("Task short name is required")
	}
	now := time.Now().UnixMilli()
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	var id int64
	var seq int
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_activity_at=last_activity_at WHERE id=?`, projectID); err != nil {
		return 0, 0, err
	}
	if maxWorkers > 0 && task.State != StateQueued {
		active, err := activeWorkerCount(ctx, db.queries.WithTx(tx.Tx), projectID, 0)
		if err != nil {
			return 0, 0, err
		}
		if active >= maxWorkers {
			return 0, 0, ErrWorkerLimit
		}
	}
	if err := tx.QueryRowContext(ctx, nextTaskSequenceQuery, projectID).Scan(&seq); err != nil {
		return 0, 0, err
	}
	for {
		busy, err := occupied(seq)
		if err != nil {
			return 0, 0, err
		}
		if !busy {
			break
		}
		seq++
	}
	if task.Branch == "" && task.State != StateQueued {
		task.Branch = TaskBranchName(seq)
	}
	if task.Branch != "" {
		if branchSequence, ok := taskBranchSequence(task.Branch); ok && branchSequence != seq {
			return 0, 0, ErrTaskBranchSequenceMismatch
		}
		var branchUsed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE project_id=? AND branch=?)`, projectID, task.Branch).Scan(&branchUsed); err != nil {
			return 0, 0, err
		}
		if branchUsed {
			return 0, 0, ErrTaskBranchExists
		}
	}
	if task.Admission != nil {
		task.PlanRevision = 1
		if err := validateTaskDependenciesTx(ctx, tx.Tx, projectID, seq, task.Type, task.Admission.Dependencies); err != nil {
			return 0, 0, err
		}
		plan, err := json.Marshal(task.Admission.Bind(fmt.Sprintf("t%d", seq)))
		if err != nil {
			return 0, 0, err
		}
		task.PlanJSON = string(plan)
	}
	if task.SkillsJSON == "" {
		task.SkillsJSON = "[]"
	}
	if task.State == "" {
		task.State = StateActive
	}
	if task.State != StateActive && task.State != StateQueued {
		return 0, 0, fmt.Errorf("new Task must begin active or queued")
	}
	if task.State == StateQueued && task.Branch != "" {
		return 0, 0, fmt.Errorf("queued Task cannot have a branch")
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO tasks(project_id,seq,type,reviews_task_id,title,short_name,state,profile,dispatch_rule,autonomy_land,plan_json,branch,worktree_path,pane_label,created_at,updated_at,report_kind,plan_revision,harness,model,skills_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'posse:' || ? || ':t' || ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		projectID, seq, task.Type, nullableID(task.ReviewsTaskID), task.Title, task.ShortName, string(task.State), task.Profile, task.DispatchRule,
		task.AutonomyMerge, task.PlanJSON, task.Branch, task.WorktreePath,
		projectName, seq, now, now, task.ReportKind, task.PlanRevision, task.Harness, task.Model, task.SkillsJSON).Scan(&id)
	if err != nil {
		return 0, 0, err
	}
	if err := insertTaskMembersTx(ctx, tx, projectID, id, task, now); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET next_seq=? WHERE id=?`, seq+1, projectID); err != nil {
		return 0, 0, err
	}
	if len(task.ReviewTargets) != 0 {
		if task.Type != "review" {
			return 0, 0, ErrReviewVerdictType
		}
		if err := insertReviewTargets(ctx, tx, id, task.ReviewTargets); err != nil {
			return 0, 0, err
		}
	}
	if intentCommand != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO actions(project_id,task_id,command,step,owner_pid,updated_at,payload_json) VALUES(?,?,?,'done:task.create',?,?,'{}')`, projectID, id, intentCommand, processID, now); err != nil {
			return 0, 0, err
		}
	}
	if task.Admission != nil && task.Admission.UserChoice != nil {
		choice := task.Admission.UserChoice
		if _, err := tx.ExecContext(ctx, recordAuthoritySQL, "start", choice.Quote, choice.Actor, "", choice.Source, "", now, id); err != nil {
			return 0, 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return id, seq, nil
}

func validateTaskDependenciesTx(ctx context.Context, tx *sql.Tx, projectID int64, taskSequence int, taskType string, dependencies []dispatch.Dependency) error {
	if len(dependencies) == 0 {
		return nil
	}
	if taskType == "review" {
		return fmt.Errorf("review readiness comes from review_of; after is not valid for Review Tasks; remove the after: line")
	}
	seen := make(map[int]bool, len(dependencies))
	for _, dependency := range dependencies {
		predecessorSequence, parseErr := strconv.Atoi(strings.TrimPrefix(dependency.TaskID, "t"))
		if parseErr != nil || predecessorSequence < 1 {
			return fmt.Errorf("invalid Task prerequisite %q", dependency.TaskID)
		}
		if predecessorSequence == taskSequence {
			return fmt.Errorf("Task cannot depend on itself")
		}
		if predecessorSequence > taskSequence {
			return fmt.Errorf("Task prerequisite %s cannot refer to a future Task", dependency.TaskID)
		}
		if seen[predecessorSequence] {
			return fmt.Errorf("Task prerequisite %s is duplicated", dependency.TaskID)
		}
		seen[predecessorSequence] = true
		var predecessorType string
		var predecessorState State
		err := tx.QueryRowContext(ctx, `SELECT type,state FROM tasks WHERE project_id=? AND seq=?`, projectID, predecessorSequence).Scan(&predecessorType, &predecessorState)
		if errors.Is(err, sql.ErrNoRows) && archivedTask(ctx, tx, projectID, predecessorSequence) {
			continue
		}
		if err != nil {
			return fmt.Errorf("unknown Task prerequisite %s", dependency.TaskID)
		}
		switch dependency.Milestone {
		case "reported":
			if predecessorType != "research" && predecessorType != "review" {
				form := "remove it from after:"
				if taskType == "change" {
					form = "write " + dependency.TaskID + ":landed"
				}
				return fmt.Errorf("reported prerequisite %s must be a Research or Review Task; %s", dependency.TaskID, form)
			}
		case "landed":
			if predecessorType != "change" {
				return fmt.Errorf("landed prerequisite %s must be a Change Task; write %s:reported", dependency.TaskID, dependency.TaskID)
			}
		default:
			return fmt.Errorf("invalid prerequisite milestone %q", dependency.Milestone)
		}
	}
	return nil
}

func (db *DB) UnmetTaskDependencies(ctx context.Context, projectID int64, dependencies []dispatch.Dependency) ([]string, error) {
	unmet, _, err := db.TaskDependencyStatus(ctx, projectID, dependencies)
	return unmet, err
}

func (db *DB) TaskDependencyStatus(ctx context.Context, projectID int64, dependencies []dispatch.Dependency) (unmet, closed []string, err error) {
	unmet = make([]string, 0)
	for _, dependency := range dependencies {
		var state State
		var ready bool
		err := db.QueryRowContext(ctx, `SELECT t.state, CASE ?
			WHEN 'reported' THEN t.report_digest<>''
			WHEN 'landed' THEN (`+taskMergedSQL+`) ELSE 0 END
			FROM tasks t WHERE t.project_id=? AND t.seq=?`, dependency.Milestone, projectID, mustTaskSequence(dependency.TaskID)).Scan(&state, &ready)
		if errors.Is(err, sql.ErrNoRows) && archivedTask(ctx, db, projectID, mustTaskSequence(dependency.TaskID)) {
			continue
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("after: %s is not a Task of this Project; write the ID of an existing Task, such as t12:landed", dependency.TaskID)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read Task prerequisite %s: %w", dependency.TaskID, err)
		}
		if !ready {
			reason := dependency.TaskID + ":" + dependency.Milestone
			if state == StateClosed {
				closed = append(closed, reason)
				reason += " (predecessor closed)"
			}
			unmet = append(unmet, reason)
		}
	}
	return unmet, closed, nil
}

// archivedTask reports a Task number below the Project's next one that has no
// row: the C1 archive retained that closed Task, where it finished.
func archivedTask(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID int64, sequence int) bool {
	var archived bool
	err := db.QueryRowContext(ctx, `SELECT ? < next_seq FROM projects WHERE id=?`, sequence, projectID).Scan(&archived)
	return err == nil && archived
}

func mustTaskSequence(taskID string) int {
	sequence, _ := strconv.Atoi(strings.TrimPrefix(taskID, "t"))
	return sequence
}

func (db *DB) SetTaskWorktree(ctx context.Context, taskID int64, path string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET worktree_path=?,updated_at=? WHERE id=?`, path, now, taskID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_members SET worktree_path=?,updated_at=? WHERE task_id=? AND repo=(SELECT p.name FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=? AND p.kind='repo')`, path, now, taskID, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) UpdateTaskWorkspace(ctx context.Context, taskID int64, workspaceID, paneID string) error {
	return db.queries.UpdateTaskWorkspace(ctx, dbgen.UpdateTaskWorkspaceParams{HerdrWorkspaceID: workspaceID, PaneID: paneID, UpdatedAt: time.Now().UnixMilli(), ID: taskID})
}

func (db *DB) UpdateTaskAgentServerGeneration(ctx context.Context, taskID int64, generation string) error {
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET agent_server_started_at=?,updated_at=? WHERE id=?`, generation, time.Now().UnixMilli(), taskID); err != nil {
		return err
	}
	return nil
}

func (db *DB) SetTaskGatedSHA(ctx context.Context, taskID int64, sha string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=? AND state='active'`, now, taskID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_members SET gated_sha=?,state=CASE WHEN ?='' THEN 'open' ELSE 'gated' END,updated_at=? WHERE task_id=? AND repo=(SELECT p.name FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=? AND p.kind='repo')`, sha, sha, now, taskID, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

type Project struct {
	ID               int64  `toml:"id"`
	Name             string `toml:"name"`
	Root             string `toml:"root"`
	DefaultBranch    string `toml:"default_branch"`
	Kind             string `toml:"kind"`
	HerdrWorkspaceID string `toml:"herdr_workspace_id"`
	LeadPaneID       string `toml:"lead_pane_id"`
	LeadLabel        string `toml:"lead_label"`
	LeadLaunches     int    `toml:"lead_launches"`
	LeadAbsentSince  int64  `toml:"lead_absent_since"`
	Status           string `toml:"status"`
	DownAt           int64  `toml:"down_at"`
	CreatedAt        int64  `toml:"created_at"`
	LastActivityAt   int64  `toml:"last_activity_at"`
}

func (db *DB) NextTaskLaunch(ctx context.Context, taskID int64) (int, error) {
	var profile string
	if err := db.QueryRowContext(ctx, `SELECT profile FROM tasks WHERE id=?`, taskID).Scan(&profile); err != nil {
		return 0, err
	}
	return db.NextTaskLaunchWithIdentity(ctx, taskID, profile, "", false)
}

// NextTaskLaunchWithIdentity atomically allocates a launch number and records
// the configured identity that Posse supplied to that launch. modelKnown is
// false when the configured model is absent or an override prevents Posse from
// identifying the effective configured value.
func (db *DB) NextTaskLaunchWithIdentity(ctx context.Context, taskID int64, profile, configuredModel string, modelKnown bool) (int, error) {
	return db.RecordLaunch(ctx, taskID, "", TaskLaunchIdentity{Profile: profile, ConfiguredModel: configuredModel, ModelKnown: modelKnown})
}

func (db *DB) RecordLaunch(ctx context.Context, taskID int64, harness string, identity TaskLaunchIdentity) (int, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	var launches int
	var revision int
	model := identity.ConfiguredModel
	if !identity.ModelKnown {
		model = ""
	}
	if err := tx.QueryRowContext(ctx, `UPDATE tasks SET launches=launches+1,
 dispatch_rule=CASE WHEN profile<>?1 THEN 'relaunch --profile '||?1 ELSE dispatch_rule END,
 profile=?1,harness=coalesce(nullif(?2,''),harness),model=?3,updated_at=?4
 WHERE id=?5 RETURNING launches,plan_revision,harness`, identity.Profile, harness, model, now, taskID).Scan(&launches, &revision, &harness); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE actions SET payload_json=json_set(payload_json,'$.launch',
 json_object('number',?,'profile',?,'harness',?,'model',?,'known',?,'revision',?))
 WHERE task_id=? AND state='pending' AND kind IN ('launch','relaunch')`, launches, identity.Profile, harness, identity.ConfiguredModel, identity.ModelKnown, revision, taskID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return launches, nil
}

// TaskLaunchIdentities returns the configured Profile and model values recorded
// for each launch. Missing rows remain visible through the caller's comparison
// of these rows with Task.Launches; they are not reconstructed from current config.
func (db *DB) TaskLaunchIdentities(ctx context.Context, taskID int64) ([]TaskLaunchIdentity, error) {
	rows, err := db.QueryContext(ctx, `SELECT task_id, payload_json->>'$.launch.number',payload_json->>'$.launch.profile', payload_json->>'$.launch.model', payload_json->>'$.launch.known',payload_json->>'$.launch.revision' FROM actions WHERE task_id=? AND kind IN ('launch','relaunch') AND json_type(payload_json,'$.launch')='object' ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	identities := []TaskLaunchIdentity{}
	for rows.Next() {
		var identity TaskLaunchIdentity
		var modelKnown int
		if err := rows.Scan(&identity.TaskID, &identity.LaunchNumber, &identity.Profile, &identity.ConfiguredModel, &modelKnown, &identity.PlanRevision); err != nil {
			return nil, err
		}
		identity.ModelKnown = modelKnown == 1
		identities = append(identities, identity)
	}
	return identities, rows.Err()
}

// LeadBinding is one Lead: its pane and the agent in it. An empty Agent.Kind
// keeps the recorded agent, for a Lead whose pane id changed.
type LeadBinding struct {
	WorkspaceID string
	PaneID      string
	Label       string
	Agent       LeadAgent
	Takeover    Takeover
}

const (
	ApprovalUserWords    = "user_words"
	ApprovalTypedCommand = "typed_command"
)

// Takeover is the User's approval to replace the Lead in ReplacedPane. Approval
// says whether Quote is a sentence of the User or the command they typed.
type Takeover struct {
	ReplacedPane string
	Quote        string
	Approval     string
}

// TypedTakeoverUsed reports whether the agent that `posse up` opened in this
// pane at openedAt already took over on the command the User typed.
func (db *DB) TypedTakeoverUsed(ctx context.Context, projectID int64, paneID string, openedAt int64) (bool, error) {
	var used bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE kind='lead_takeover' AND project_id=? AND pane_id=? AND received_at>=? AND data_json->>'$.approval'=?)`, projectID, paneID, openedAt, ApprovalTypedCommand).Scan(&used)
	return used, err
}

// BindLead replaces the Lead read in project in one step, and with it the
// User's words that allowed a takeover. It fails with ErrStateRace if another
// Lead was bound since that read. Herdr may reuse a pane id after a restart, so
// every other Project or Task that still records this one loses it. Such a
// Project keeps its workspace and session: they identify its own reopened Lead.
func (db *DB) BindLead(ctx context.Context, project Project, lead LeadBinding) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE projects SET herdr_workspace_id=?1,lead_pane_id=?2,lead_label=?3,
 lead_launches=lead_launches+(?4<>''),lead_session=CASE WHEN ?4='' THEN lead_session ELSE ?5 END,lead_harness=CASE WHEN ?4='' THEN lead_harness ELSE ?4 END,
 lead_absent_since=0,down_at=0,status='active',last_activity_at=?6 WHERE id=?7 AND lead_pane_id=?8 AND down_at=?9 AND lead_launches=?10`,
		lead.WorkspaceID, lead.PaneID, lead.Label, lead.Agent.Kind, lead.Agent.Session, now, project.ID, project.LeadPaneID, project.DownAt, project.LeadLaunches)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil {
		return err
	} else if changed == 0 {
		return fmt.Errorf("%w: the Lead of Project %s changed", ErrStateRace, project.Name)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET lead_pane_id='' WHERE id<>? AND lead_pane_id=?`, project.ID, lead.PaneID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET pane_id='' WHERE pane_id=?`, lead.PaneID); err != nil {
		return err
	}
	if lead.Takeover.Quote != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO events(source,kind,project_id,pane_id,data_json,received_at) VALUES('posse','lead_takeover',?,?,json_object('replaced_pane',?,'user_quote',?,'approval',?),?)`, project.ID, lead.PaneID, lead.Takeover.ReplacedPane, lead.Takeover.Quote, lead.Takeover.Approval, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) ClearLead(ctx context.Context, projectID int64) error {
	if _, err := db.ExecContext(ctx, `UPDATE projects SET lead_pane_id='',lead_label='',lead_absent_since=0 WHERE id=?`, projectID); err != nil {
		return err
	}
	return nil
}

func (db *DB) CreateProject(ctx context.Context, name, root, defaultBranch string) (Project, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Project{}, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `INSERT INTO projects(name,root,created_at,last_activity_at) VALUES(?,?,?,?)`, name, root, now, now)
	if err != nil {
		return Project{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return Project{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO members(project_id,name,path,default_branch,origin_host,status,created_at,updated_at) VALUES(?,?,'.',?,'','active',?,?)`, id, name, defaultBranch, now, now); err != nil {
		return Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return Project{}, err
	}
	return Project{ID: id, Name: name, Root: root, DefaultBranch: defaultBranch, Kind: ProjectKindRepo, Status: "active", CreatedAt: now, LastActivityAt: now}, nil
}

// IsDown reports that the User stopped this Project with `posse down`.
// Nothing restarts its Lead or Workers until `posse up`.
func (p Project) IsDown() bool { return p.DownAt != 0 }

func (p Project) IsParked() bool { return p.Status == "parked" }

func (db *DB) MarkProjectDown(ctx context.Context, projectID int64) error {
	return db.queries.MarkProjectDown(ctx, dbgen.MarkProjectDownParams{DownAt: time.Now().UnixMilli(), ID: projectID})
}

// ClearDownProjectLead forgets the stopped Lead pane of a down Project.
func (db *DB) ClearDownProjectLead(ctx context.Context, projectID int64) error {
	return db.queries.ClearDownProjectLead(ctx, projectID)
}

func (db *DB) SetProjectLead(ctx context.Context, projectID int64, workspaceID, paneID, label string) error {
	return db.queries.SetProjectLead(ctx, dbgen.SetProjectLeadParams{HerdrWorkspaceID: workspaceID, LeadPaneID: paneID, LeadLabel: label, LastActivityAt: time.Now().UnixMilli(), ID: projectID})
}

func (db *DB) MoveProject(ctx context.Context, projectID int64, newRoot, defaultBranch string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := db.queries.WithTx(tx.Tx).MoveProject(ctx, dbgen.MoveProjectParams{Root: newRoot, LastActivityAt: time.Now().UnixMilli(), ID: projectID}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE members SET default_branch=?, updated_at=? WHERE project_id=? AND path='.'`, defaultBranch, time.Now().UnixMilli(), projectID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) ActiveWorkerCount(ctx context.Context, projectID int64) (int, error) {
	return db.ActiveWorkerCountExcept(ctx, projectID, 0)
}

func (db *DB) ActiveWorkerCountExcept(ctx context.Context, projectID, excludedTaskID int64) (int, error) {
	return activeWorkerCount(ctx, db.queries, projectID, excludedTaskID)
}

func activeWorkerCount(ctx context.Context, q *dbgen.Queries, projectID, excludedTaskID int64) (int, error) {
	count, err := q.ActiveWorkerCount(ctx, dbgen.ActiveWorkerCountParams{ProjectID: projectID, ExcludedTaskID: excludedTaskID})
	return int(count), err
}

func (db *DB) UpdateTaskLaunch(ctx context.Context, taskID int64, worktreePath, workspaceID, paneID, paneLabel, agentName string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if err := db.queries.WithTx(tx.Tx).UpdateTaskLaunch(ctx, dbgen.UpdateTaskLaunchParams{WorktreePath: worktreePath, HerdrWorkspaceID: workspaceID, PaneID: paneID, PaneLabel: paneLabel, AgentName: agentName, UpdatedAt: now, ID: taskID}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_members SET worktree_path=?,updated_at=? WHERE task_id=? AND repo=(SELECT p.name FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=? AND p.kind='repo')`, worktreePath, now, taskID, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) ChangeTaskProfile(ctx context.Context, taskID int64, oldProfile, newProfile string) error {
	if oldProfile == "" || newProfile == "" || oldProfile == newProfile {
		return fmt.Errorf("old and new Profiles must be non-empty and different")
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET profile=?, dispatch_rule=?, updated_at=? WHERE id=? AND profile=?`, newProfile, "relaunch --profile "+newProfile, now, taskID, oldProfile)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil {
		return err
	} else if count != 1 {
		return fmt.Errorf("%w: Task %d Profile changed concurrently", ErrStateRace, taskID)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_activity_at=? WHERE id=(SELECT project_id FROM tasks WHERE id=?)`, now, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) UpdateTaskMerge(ctx context.Context, taskID int64, prURL, mergedRef string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, `UPDATE task_members SET pr_url=?,landed_ref=?,state=CASE WHEN ?<>'' THEN 'merged' ELSE state END,updated_at=? WHERE task_id=? AND repo=(SELECT p.name FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=? AND p.kind='repo')`, prURL, mergedRef, mergedRef, now, taskID, taskID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, taskID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) SetTaskPRTitle(ctx context.Context, taskID int64, title string) error {
	result, err := db.queries.SetTaskPRTitle(ctx, dbgen.SetTaskPRTitleParams{PrTitle: title, UpdatedAt: time.Now().UnixMilli(), ID: taskID})
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return ErrNotFound
	}
	return nil
}

// Declaration is a Worker's done, ask or fail.
type Declaration struct {
	Verb    string
	Note    string
	Summary string
	Data    map[string]any
	Verdict *ReviewVerdictInput
	// LeaseBefore is set for a Worker's Signal, which is not recorded while
	// instructions wait for it. Claims older than it have expired.
	LeaseBefore int64
}

// Declare records a Worker declaration and its Lead inbox row in one
// transaction. Nothing about the Task refuses it; only waiting instructions do.
func (db *DB) Declare(ctx context.Context, task Task, d Declaration) (int64, error) {
	kind := map[string]string{"done": "task_done", "ask": "task_question", "fail": "task_failed"}[d.Verb]
	if kind == "" {
		return 0, fmt.Errorf("unknown declaration %q", d.Verb)
	}
	if d.Verdict != nil {
		if err := db.bindReview(ctx, task, &d); err != nil {
			return 0, err
		}
	}
	encoded, err := json.Marshal(d.Data)
	if err != nil {
		return 0, err
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	if d.LeaseBefore != 0 {
		if err := takeInstructionsTx(ctx, tx, task, d.LeaseBefore, now); err != nil {
			return 0, err
		}
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO events(project_id,task_id,source,kind,data_json,received_at)
 VALUES(?,?,'task',?,json_set(COALESCE(NULLIF(?,'null'),'{}'),'$.note',?),?)`, task.ProjectID, task.ID, d.Verb, string(encoded), d.Note, now)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	pr, _ := d.Data["pr_url"].(string)
	head, _ := d.Data["gated_head"].(string)
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=? WHERE id=?`, now, task.ID); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE task_members SET updated_at=?, pr_url=COALESCE(NULLIF(?,''),pr_url), gated_sha=COALESCE(NULLIF(?,''),gated_sha) WHERE task_id=? AND repo=(SELECT p.name FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=? AND p.kind='repo')`, now, pr, head, task.ID, task.ID); err != nil {
		return 0, err
	}
	memberPRs, _ := d.Data["pr_urls"].(map[string]string)
	for repo, url := range memberPRs {
		if _, err := tx.ExecContext(ctx, `UPDATE task_members SET updated_at=?, pr_url=? WHERE task_id=? AND repo=? AND state<>'merged'`, now, url, task.ID, repo); err != nil {
			return 0, err
		}
	}
	summary := d.Summary
	if summary == "" {
		summary = d.Note
	}
	if d.Verb == "fail" {
		reason := fmt.Sprintf(" can no longer be delivered because t%d declared fail. Relaunch with `posse relaunch t%d`; the relaunched Worker receives them in its relaunch prompt.", task.Seq, task.Seq)
		var queuedSummary sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT 'Queued messages ' || group_concat('#' || id, ', ' ORDER BY id) || ?
FROM messages WHERE task_id=? AND status IN ('queued','claimed') HAVING COUNT(*)>0`, reason, task.ID).Scan(&queuedSummary)
		if err != nil && err != sql.ErrNoRows {
			return 0, err
		}
		if queuedSummary.Valid {
			if err := insertNoticeTx(ctx, tx, Notice{ProjectID: task.ProjectID, TaskID: task.ID, Kind: "queued_message_undeliverable", Summary: queuedSummary.String, DataJSON: "{}", CreatedAt: now}); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET status='undeliverable',claim_token='',claimed_at=0 WHERE task_id=? AND status IN ('queued','claimed')`, task.ID); err != nil {
			return 0, err
		}
	}
	if d.Verb == "ask" {
		question, err := raiseDecisionTx(ctx, tx, DecisionRequest{ProjectID: task.ProjectID, TaskID: task.ID, Origin: fmt.Sprintf("signal:%d", id), Kind: "question", Question: d.Note})
		if err != nil {
			return 0, err
		}
		summary += fmt.Sprintf(" (Decision #%d)", question.ID)
	}
	summary = capNoticeSummary(summary, task.Seq)
	if err := insertNoticeTx(ctx, tx, Notice{ProjectID: task.ProjectID, TaskID: task.ID, Kind: kind, Summary: summary, DataJSON: string(encoded), CreatedAt: now}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return id, nil
}

type noticeTaskQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func noticeTaskSeq(ctx context.Context, db noticeTaskQuerier, taskID int64) int {
	if taskID == 0 {
		return 0
	}
	var seq int
	if err := db.QueryRowContext(ctx, `SELECT seq FROM tasks WHERE id=?`, taskID).Scan(&seq); err != nil {
		return 0
	}
	return seq
}

func capNoticeSummary(summary string, taskSeq int) string {
	if taskSeq <= 0 || len(summary) <= 2048 {
		return summary
	}
	pointer := "posse status"
	if taskSeq > 0 {
		pointer += fmt.Sprintf(" t%d", taskSeq)
	}
	marker := " [truncated; full note: " + pointer + "]"
	prefix := summary[:2048-len(marker)]
	for !utf8.ValidString(prefix) {
		prefix = prefix[:len(prefix)-1]
	}
	return prefix + marker
}

func (db *DB) TaskSignals(ctx context.Context, taskID int64, limit int) ([]Signal, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := db.queries.TaskSignals(ctx, dbgen.TaskSignalsParams{TaskID: nullableID(taskID), Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	signals := make([]Signal, 0, len(rows))
	for _, row := range rows {
		signals = append(signals, Signal{ID: row.ID, TaskID: taskID, Verb: row.Verb, Note: row.Note, DataJSON: row.DataJson, At: row.At})
	}
	return signals, nil
}

func (db *DB) queryMessages(ctx context.Context, query string, args ...any) ([]Message, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var messages []Message
	for rows.Next() {
		var message Message
		if err := rows.Scan(&message.ID, &message.TaskID, &message.Body, &message.CreatedAt, &message.DeliveredAt, &message.Status, &message.WaitForIdle); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

// TaskMessagesAfter returns delivered messages oldest first.
func (db *DB) TaskMessagesAfter(ctx context.Context, taskID int64, createdAt int64, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 33
	}
	messages, err := db.queryMessages(ctx, `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle
FROM messages WHERE task_id=? AND status='delivered' AND created_at>=? ORDER BY created_at DESC, id DESC LIMIT ?`, taskID, createdAt, limit)
	if err != nil {
		return nil, err
	}
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
	return messages, nil
}

func (db *DB) UnfinishedTaskMessages(ctx context.Context, taskID int64) ([]Message, error) {
	return db.queryMessages(ctx, `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle
FROM messages WHERE task_id=? AND status='delivered'
  AND delivered_at > COALESCE((SELECT MAX(received_at) FROM events WHERE task_id=? AND kind IN ('done','ask','fail')), 0)
  AND id NOT IN (
    SELECT json_extract(item.value, '$.message_id') FROM inbox, json_each(inbox.data_json, '$.messages') AS item
    WHERE inbox.task_id=? AND inbox.kind='instruction_aborted')
ORDER BY delivered_at, id`, taskID, taskID, taskID)
}

type Signal struct {
	ID       int64
	TaskID   int64
	Verb     string
	Note     string
	DataJSON string
	At       int64
}

func (db *DB) QueueMessage(ctx context.Context, taskID int64, body string, waitForIdle bool) (int64, error) {
	result, err := db.ExecContext(ctx, `INSERT INTO messages(task_id, body, created_at, status, wait_for_idle)
SELECT ?, ?, ?, 'queued', ?
WHERE EXISTS (
    SELECT 1 FROM tasks WHERE id=? AND state='active'
)`, taskID, body, time.Now().UnixMilli(), waitForIdle, taskID)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	if count != 1 {
		return 0, ErrStateRace
	}
	return result.LastInsertId()
}

type Message struct {
	ID          int64
	TaskID      int64
	Body        string
	CreatedAt   int64
	DeliveredAt int64
	Status      string
	WaitForIdle bool
}

func (db *DB) HasQueuedMessages(ctx context.Context, projectID int64) (bool, error) {
	var pending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages JOIN tasks ON tasks.id=messages.task_id WHERE tasks.project_id=? AND messages.status='queued')`, projectID).Scan(&pending)
	return pending, err
}

func (db *DB) OldestQueuedMessage(ctx context.Context, taskID int64) (Message, error) {
	return db.queuedMessage(ctx, taskID, "")
}

func (db *DB) OldestSteerableQueuedMessage(ctx context.Context, taskID int64) (Message, error) {
	return db.queuedMessage(ctx, taskID, " AND wait_for_idle=0")
}

// QueueInterruptMessage claims the Task's queued messages and the new redirect
// in one transaction, preventing background delivery from racing the abort.
func (db *DB) QueueInterruptMessage(ctx context.Context, taskID int64, body, token string, at, activeBefore int64) (int64, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var state, taskType string
	if err := tx.QueryRowContext(ctx, `SELECT state,type FROM tasks WHERE id=?`, taskID).Scan(&state, &taskType); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if State(state) != StateActive {
		return 0, ErrStateRace
	}
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE task_id=? AND status IN ('claimed','interrupting','submitting') AND (claimed_at=0 OR claimed_at>?)`, taskID, activeBefore).Scan(&active); err != nil {
		return 0, err
	}
	if active > 0 {
		return 0, ErrMessageDeliveryInProgress
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET status='claimed',claim_token=?,claimed_at=? WHERE task_id=? AND status='queued'`, token, at, taskID); err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO messages(task_id,body,created_at,status,wait_for_idle,claim_token,claimed_at) VALUES(?,?,?,'interrupting',0,?,?)`, taskID, body, at, token, at)
	if err != nil {
		return 0, err
	}
	messageID, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return messageID, nil
}

func (db *DB) WithdrawQueuedMessage(ctx context.Context, messageID int64) (Message, bool, error) {
	result, err := db.ExecContext(ctx, `UPDATE messages SET status='withdrawn' WHERE id=? AND status='queued'`, messageID)
	if err != nil {
		return Message{}, false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return Message{}, false, err
	}
	message, err := db.MessageByID(ctx, messageID)
	return message, count == 1, err
}

// DeliverUndeliverableMessages marks the messages a failed or lost Worker never
// received as delivered, because a relaunch hands them to its replacement in
// the relaunch prompt.
func (db *DB) DeliverUndeliverableMessages(ctx context.Context, taskID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET status='delivered', delivered_at=? WHERE task_id=? AND status='undeliverable'`, time.Now().UnixMilli(), taskID)
	return err
}

func (db *DB) WithdrawInterruptMessage(ctx context.Context, messageID int64, token string) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET status='withdrawn',claim_token='',claimed_at=0 WHERE id=? AND status='interrupting' AND claim_token=?`, messageID, token)
	return err
}

func (db *DB) RollbackInterruptMessage(ctx context.Context, messageID int64, token string) error {
	_, err := db.ExecContext(ctx, `UPDATE messages
SET status='queued', created_at=COALESCE((
	SELECT MIN(created_at)-1 FROM messages older
	WHERE older.task_id=messages.task_id AND older.id<>messages.id AND older.status IN ('queued','claimed')
), created_at), delivered_at=0, claim_token='', claimed_at=0
WHERE id=? AND status IN ('interrupting','submitting') AND claim_token=?`, messageID, token)
	return err
}

// HasDeliveryInProgress expires only the mutual-exclusion lease. Old submitting
// rows remain ambiguous evidence and are never reset for automatic replay.
func (db *DB) HasDeliveryInProgress(ctx context.Context, taskID, activeBefore int64) (bool, error) {
	var active bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE task_id=? AND status IN ('claimed','interrupting','submitting') AND (claimed_at=0 OR claimed_at>?))`, taskID, activeBefore).Scan(&active)
	return active, err
}

// RefreshMessageDeliveryClaims extends the lease while the command owns its
// submission. Interrupt redirects refresh their whole reserved queue; ordinary
// sends refresh only their own claim. Uncertain rows remain held after exit.
func (db *DB) RefreshMessageDeliveryClaims(ctx context.Context, taskID, messageID int64, token string, at int64) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET claimed_at=?
WHERE task_id=? AND claim_token=? AND status IN ('claimed','interrupting','submitting')
  AND EXISTS (SELECT 1 FROM messages owner WHERE owner.id=? AND owner.task_id=? AND owner.claim_token=? AND owner.status IN ('claimed','interrupting','submitting'))`, at, taskID, token, messageID, taskID, token)
	return err
}

func (db *DB) ReleaseMessageClaims(ctx context.Context, taskID int64, token string, exceptID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET status='queued',claim_token='',claimed_at=0 WHERE task_id=? AND status='claimed' AND claim_token=? AND (?=0 OR id<>?)`, taskID, token, exceptID, exceptID)
	return err
}

func (db *DB) RollbackMessageSubmission(ctx context.Context, messageID int64, token string) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET status='queued',delivered_at=0,claim_token='',claimed_at=0 WHERE id=? AND status='submitting' AND claim_token=?`, messageID, token)
	return err
}

func (db *DB) queuedMessage(ctx context.Context, taskID int64, predicate string) (Message, error) {
	var message Message
	query := `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle FROM messages WHERE task_id=? AND status='queued'` + predicate + ` ORDER BY created_at, id LIMIT 1`
	err := db.QueryRowContext(ctx, query, taskID).
		Scan(&message.ID, &message.TaskID, &message.Body, &message.CreatedAt, &message.DeliveredAt, &message.Status, &message.WaitForIdle)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	return message, err
}

func (db *DB) MessageByID(ctx context.Context, messageID int64) (Message, error) {
	var message Message
	err := db.QueryRowContext(ctx, `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle FROM messages WHERE id=?`, messageID).
		Scan(&message.ID, &message.TaskID, &message.Body, &message.CreatedAt, &message.DeliveredAt, &message.Status, &message.WaitForIdle)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	return message, err
}

func (db *DB) UndeliveredTaskMessages(ctx context.Context, taskID int64) ([]Message, error) {
	return db.queryMessages(ctx, `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle
FROM messages WHERE task_id=? AND status IN ('queued', 'claimed', 'interrupting', 'undeliverable', 'withdrawn') ORDER BY created_at, id`, taskID)
}

type ExpiredMessageSubmission struct {
	Message
	TaskSeq int
}

func (db *DB) ExpiredMessageSubmissions(ctx context.Context, projectID, taskID, before int64) ([]ExpiredMessageSubmission, error) {
	rows, err := db.QueryContext(ctx, `SELECT m.id, m.task_id, m.body, m.created_at, COALESCE(m.delivered_at, 0), m.status, m.wait_for_idle, t.seq
FROM messages m JOIN tasks t ON t.id=m.task_id
WHERE t.project_id=? AND (?=0 OR t.id=?) AND m.status='submitting' AND m.claimed_at>0 AND m.claimed_at<=?
ORDER BY m.claimed_at, m.id`, projectID, taskID, taskID, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var submissions []ExpiredMessageSubmission
	for rows.Next() {
		var submission ExpiredMessageSubmission
		if err := rows.Scan(&submission.ID, &submission.TaskID, &submission.Body, &submission.CreatedAt, &submission.DeliveredAt, &submission.Status, &submission.WaitForIdle, &submission.TaskSeq); err != nil {
			return nil, err
		}
		submissions = append(submissions, submission)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return submissions, nil
}

func (db *DB) UncertainTaskMessages(ctx context.Context, projectID, taskID, before int64) ([]Message, error) {
	return db.queryMessages(ctx, `SELECT m.id, m.task_id, m.body, m.created_at, COALESCE(m.delivered_at, 0), m.status, m.wait_for_idle
FROM messages m JOIN tasks t ON t.id=m.task_id
WHERE t.project_id=? AND t.id=? AND m.status='submitting'
  AND ((m.claimed_at>0 AND m.claimed_at<=?) OR EXISTS (
    SELECT 1 FROM inbox n WHERE n.project_id=t.project_id AND n.task_id=t.id
      AND n.kind='message_delivery_uncertain' AND json_extract(n.data_json, '$.message_id')=m.id
  ))
ORDER BY m.claimed_at, m.id`, projectID, taskID, before)
}

// MessageDeliveryUncertain reports whether a submitting message has no live
// owner left to confirm it: its delivery lease expired, or its owner raised a
// message_delivery_uncertain Notice. A submitting message with a live lease is
// still being delivered by another command or the Project watch.
func (db *DB) MessageDeliveryUncertain(ctx context.Context, messageID, activeBefore int64) (bool, error) {
	var uncertain bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND m.status='submitting' AND (m.claimed_at<=? OR EXISTS (
	SELECT 1 FROM inbox n WHERE n.task_id=m.task_id AND n.kind='message_delivery_uncertain' AND json_extract(n.data_json, '$.message_id')=m.id
)))`, messageID, activeBefore).Scan(&uncertain)
	return uncertain, err
}

func (db *DB) CreateMessageDeliveryUncertainNotice(ctx context.Context, projectID, taskID, messageID int64, summary, body string) (bool, error) {
	data, err := json.Marshal(map[string]any{"message_id": messageID, "instruction": body})
	if err != nil {
		return false, err
	}
	result, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO inbox(project_id, task_id, kind, summary, data_json, created_at)
SELECT t.project_id, t.id, 'message_delivery_uncertain', ?, ?, ?
FROM tasks t JOIN messages m ON m.task_id=t.id
WHERE t.project_id=? AND t.id=? AND m.id=? AND m.status='submitting'`, summary, string(data), time.Now().UnixMilli(), projectID, taskID, messageID)
	if err != nil {
		return false, err
	}
	created, err := result.RowsAffected()
	if err != nil || created != 1 {
		return created == 1, err
	}
	return true, nil
}

func (db *DB) MarkMessageDelivered(ctx context.Context, messageID int64, token string, at int64) error {
	return db.MarkClaimedMessageDelivered(ctx, messageID, token, at)
}

func (db *DB) ClaimMessage(ctx context.Context, messageID int64, token string, at, activeBefore int64) (bool, error) {
	result, err := db.ExecContext(ctx, `UPDATE messages SET status='claimed',claim_token=?,claimed_at=?
WHERE id=? AND status='queued' AND NOT EXISTS (
	SELECT 1 FROM messages active WHERE active.task_id=messages.task_id AND active.status IN ('claimed','interrupting','submitting') AND (active.claimed_at=0 OR active.claimed_at>?)
)`, token, at, messageID, activeBefore)
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if count == 1 {
		endDeferrableWrites(ctx)
	}
	return count == 1, err
}

// MarkMessageSubmitting persists the external side-effect boundary. Once this
// succeeds, recovery must not submit the message again because Herdr may have
// accepted it even if Posse crashes before recording delivery.
func (db *DB) MarkMessageSubmitting(ctx context.Context, messageID int64, token string) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var taskID int64
	var state State
	var taskType string
	if err := tx.QueryRowContext(ctx, `SELECT t.id,t.state,t.type FROM tasks t JOIN messages m ON m.task_id=t.id WHERE m.id=? AND m.status IN ('claimed','interrupting') AND m.claim_token=?`, messageID, token).Scan(&taskID, &state, &taskType); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStateRace
		}
		return err
	}
	if state != StateActive {
		return ErrStateRace
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET status='submitting',delivered_at=? WHERE id=? AND status IN ('claimed','interrupting') AND claim_token=?`, time.Now().UnixMilli(), messageID, token); err != nil {
		return err
	}
	if err := reopenGateTx(ctx, tx, taskID, taskType); err != nil {
		return err
	}
	return tx.Commit()
}

// A new instruction makes a repository Change's gated head stale.
func reopenGateTx(ctx context.Context, tx *writeTx, taskID int64, taskType string) error {
	if taskType != "change" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE task_members SET gated_sha='',state='open' WHERE task_id=? AND gated_sha<>'' AND repo=(SELECT p.name FROM projects p JOIN tasks t ON t.project_id=p.id WHERE t.id=? AND p.kind='repo')`, taskID, taskID)
	return err
}

var ErrDeliveryInProgress = errors.New("a message delivery is in progress")

// InstructionsWaiting means a Worker's Signal was not recorded and these
// messages are now delivered through its output.
type InstructionsWaiting struct{ Messages []Message }

func (*InstructionsWaiting) Error() string { return "instructions were waiting for the Worker" }

// TakeInstructions delivers the instructions waiting for a Signalling Worker and
// returns them as an InstructionsWaiting error.
func (db *DB) TakeInstructions(ctx context.Context, task Task, leaseBefore int64) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := takeInstructionsTx(ctx, tx, task, leaseBefore, time.Now().UnixMilli()); err != nil {
		return err
	}
	// An expired redirect stays withdrawn even if a later check refuses the Signal.
	return tx.Commit()
}

// takeInstructionsTx commits tx when it delivers messages. An expired claim is
// taken like a queued message; an expired submission stays uncertain, and an
// expired interrupt is withdrawn.
func takeInstructionsTx(ctx context.Context, tx *writeTx, task Task, leaseBefore, now int64) error {
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE task_id=? AND status IN ('claimed','interrupting','submitting') AND claimed_at>?)`, task.ID, leaseBefore).Scan(&held); err != nil {
		return err
	}
	if held {
		return ErrDeliveryInProgress
	}
	if _, err := tx.ExecContext(ctx, withdrawExpiredInterruptsSQL, leaseBefore, task.ID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `UPDATE messages SET status='delivered',delivered_at=?,claim_token='',claimed_at=0 WHERE task_id=? AND status IN ('queued','claimed') RETURNING id,body,created_at`, now, task.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var waiting InstructionsWaiting
	for rows.Next() {
		var message Message
		if err := rows.Scan(&message.ID, &message.Body, &message.CreatedAt); err != nil {
			return err
		}
		waiting.Messages = append(waiting.Messages, message)
	}
	if err := rows.Err(); err != nil || len(waiting.Messages) == 0 {
		return err
	}
	slices.SortFunc(waiting.Messages, func(a, b Message) int {
		return cmp.Or(cmp.Compare(a.CreatedAt, b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	if err := reopenGateTx(ctx, tx, task.ID, task.Type); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return &waiting
}

func (db *DB) RollbackMessageClaim(ctx context.Context, messageID int64, token string) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET status='queued',claim_token='',claimed_at=0 WHERE id=? AND status IN ('claimed','interrupting') AND claim_token=?`, messageID, token)
	return err
}

func (db *DB) MarkClaimedMessageDelivered(ctx context.Context, messageID int64, token string, at int64) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE messages SET status='delivered',delivered_at=CASE WHEN delivered_at>0 AND delivered_at<? THEN delivered_at ELSE ? END,claim_token='',claimed_at=0 WHERE id=? AND status='submitting' AND claim_token=?`, at, at, messageID, token)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrStateRace
	}
	if _, err := tx.ExecContext(ctx, `UPDATE inbox SET acked_at=COALESCE(acked_at,?) WHERE kind='message_delivery_uncertain' AND json_extract(data_json,'$.message_id')=?`, at, messageID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) OpenNoticeCount(ctx context.Context, projectID int64) (int64, error) {
	return db.queries.OpenNoticeCount(ctx, projectID)
}

func (db *DB) Notices(ctx context.Context, projectID int64, openOnly bool) ([]Notice, error) {
	notices := make([]Notice, 0)
	if openOnly {
		rows, err := db.queries.OpenNotices(ctx, projectID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			notices = append(notices, noticeFromDB(row.ID, row.ProjectID, row.TaskID, row.Kind, row.Summary, row.DataJson, row.CreatedAt, row.DeliveredAt, row.AckedAt))
		}
	} else {
		rows, err := db.queries.Notices(ctx, projectID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			notices = append(notices, noticeFromDB(row.ID, row.ProjectID, row.TaskID, row.Kind, row.Summary, row.DataJson, row.CreatedAt, row.DeliveredAt, row.AckedAt))
		}
	}
	return notices, nil
}

func noticeFromDB(id, projectID, taskID int64, kind, summary, dataJSON string, createdAt, deliveredAt, ackedAt int64) Notice {
	return Notice{ID: id, ProjectID: projectID, TaskID: taskID, Kind: kind, Summary: summary, DataJSON: dataJSON, CreatedAt: createdAt, DeliveredAt: deliveredAt, AckedAt: ackedAt}
}

// An interrupted redirect that never reached submission is withdrawn, not
// replayed. ?2 names one Task, or 0 for all.
const withdrawExpiredInterruptsSQL = `UPDATE messages SET status='withdrawn',claim_token='',claimed_at=0 WHERE status='interrupting' AND claimed_at>0 AND claimed_at<=?1 AND ?2 IN (0,task_id)`

func (db *DB) ReleaseExpiredDeliveryClaims(ctx context.Context, before int64) error {
	// Pre-submission delivery claims are safe to retry.
	if _, err := db.ExecContext(ctx, `UPDATE messages SET status='queued',claim_token='',claimed_at=0 WHERE status='claimed' AND claimed_at>0 AND claimed_at<=?`, before); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, withdrawExpiredInterruptsSQL, before, 0)
	return err
}

const projectColumns = `p.id,p.name,p.root,p.kind,CAST(COALESCE((SELECT default_branch FROM members WHERE project_id=p.id AND path='.'),'') AS TEXT),
 p.herdr_workspace_id,p.lead_pane_id,p.lead_label,p.lead_absent_since,p.lead_launches,p.status,p.down_at,p.created_at,p.last_activity_at`

func (db *DB) ProjectByRoot(ctx context.Context, root string) (Project, error) {
	return scanProject(db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects p WHERE p.root=?`, root))
}

func (db *DB) ProjectByName(ctx context.Context, name string) (Project, error) {
	return scanProject(db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects p WHERE p.name=?`, name))
}

func (db *DB) ProjectByID(ctx context.Context, id int64) (Project, error) {
	return scanProject(db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects p WHERE p.id=?`, id))
}

func (db *DB) ProjectByLeadPane(ctx context.Context, paneID string) (Project, error) {
	return scanProject(db.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects p WHERE p.lead_pane_id=?`, paneID))
}

func (db *DB) Projects(ctx context.Context) ([]Project, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+projectColumns+` FROM projects p ORDER BY p.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	projects := make([]Project, 0)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, err
		}
		projects = append(projects, project)
	}
	return projects, rows.Err()
}

func scanProject(row interface{ Scan(...any) error }) (Project, error) {
	var project Project
	err := row.Scan(&project.ID, &project.Name, &project.Root, &project.Kind, &project.DefaultBranch, &project.HerdrWorkspaceID,
		&project.LeadPaneID, &project.LeadLabel, &project.LeadAbsentSince, &project.LeadLaunches, &project.Status, &project.DownAt, &project.CreatedAt, &project.LastActivityAt)
	return project, err
}

type AmbiguousTaskName struct {
	Name string
	IDs  []string
}

func (e *AmbiguousTaskName) Error() string { return fmt.Sprintf("Task name %q is ambiguous", e.Name) }

func (db *DB) Task(ctx context.Context, projectID int64, identifier string) (Task, error) {
	row, err := db.queries.Task(ctx, dbgen.TaskParams{ProjectID: projectID, Identifier: identifier})
	if errors.Is(err, sql.ErrNoRows) {
		rows, lookupErr := db.QueryContext(ctx, `SELECT seq FROM tasks WHERE project_id=? AND (short_name=? OR (short_name='' AND title=?)) ORDER BY seq`, projectID, identifier, identifier)
		if lookupErr != nil {
			return Task{}, lookupErr
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var seq int
			if err := rows.Scan(&seq); err != nil {
				return Task{}, err
			}
			ids = append(ids, fmt.Sprintf("t%d", seq))
		}
		if err := rows.Err(); err != nil {
			return Task{}, err
		}
		if len(ids) > 1 {
			return Task{}, &AmbiguousTaskName{Name: identifier, IDs: ids}
		}
		if len(ids) == 1 {
			return db.Task(ctx, projectID, ids[0])
		}
	}
	return db.taskWithFacts(ctx, row, err)
}

func (db *DB) TaskStateBySeq(ctx context.Context, projectID int64, seq int) (Task, error) {
	row, err := db.queries.TaskStateBySeq(ctx, dbgen.TaskStateBySeqParams{ProjectID: projectID, Seq: int64(seq)})
	if err != nil {
		return Task{}, err
	}
	return Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), State: State(row.State)}, nil
}

func (db *DB) TaskExistsBySeq(ctx context.Context, projectID int64, seq int) (bool, error) {
	return db.queries.TaskExistsBySeq(ctx, dbgen.TaskExistsBySeqParams{ProjectID: projectID, Seq: int64(seq)})
}

func (db *DB) TaskByID(ctx context.Context, projectID, id int64) (Task, error) {
	row, err := db.queries.TaskByID(ctx, dbgen.TaskByIDParams{ProjectID: projectID, ID: id})
	return db.taskWithFacts(ctx, row, err)
}

func (db *DB) TaskByPane(ctx context.Context, paneID string) (Task, error) {
	row, err := db.queries.TaskByPane(ctx, paneID)
	return db.taskWithFacts(ctx, row, err)
}

func (db *DB) SandboxPaths(ctx context.Context) ([]string, error) {
	return db.queries.SandboxPaths(ctx)
}

func (db *DB) TaskByWorktree(ctx context.Context, path string) (Task, error) {
	row, err := db.queries.TaskByWorktree(ctx, path)
	return db.taskWithFacts(ctx, row, err)
}

func (db *DB) taskWithFacts(ctx context.Context, row dbgen.Task, err error) (Task, error) {
	task := db.taskFromDB(row)
	if err != nil {
		return task, err
	}
	tasks := []Task{task}
	err = db.loadFacts(ctx, tasks)
	return tasks[0], err
}

func (db *DB) loadTaskMemberFields(ctx context.Context, tasks []Task) error {
	if len(tasks) == 0 {
		return nil
	}
	ids := make([]int64, len(tasks))
	byID := make(map[int64]int, len(tasks))
	for index := range tasks {
		tasks[index].BaseRef, tasks[index].TargetBranch = "", ""
		tasks[index].MergeMode = "local"
		tasks[index].GatedSHA, tasks[index].PRURL, tasks[index].MergedRef = "", "", ""
		ids[index] = tasks[index].ID
		byID[tasks[index].ID] = index
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT task_id,repo,base_ref,target_branch,landing_mode,state,gated_sha,pr_url,landed_ref FROM task_members WHERE task_id IN (SELECT value FROM json_each(?)) ORDER BY task_id,repo`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	members := make(map[int64][]TaskRepo, len(tasks))
	for rows.Next() {
		var member TaskRepo
		if err := rows.Scan(&member.TaskID, &member.Repo, &member.BaseRef, &member.TargetBranch, &member.MergeMode, &member.State, &member.GatedSHA, &member.PRURL, &member.MergedRef); err != nil {
			return err
		}
		members[member.TaskID] = append(members[member.TaskID], member)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for taskID, rows := range members {
		task := &tasks[byID[taskID]]
		task.BaseRef, task.TargetBranch, task.MergeMode = "", "", "local"
		task.GatedSHA, task.PRURL, task.MergedRef = "", "", ""
		if len(rows) == 1 {
			task.BaseRef, task.TargetBranch, task.MergeMode = rows[0].BaseRef, rows[0].TargetBranch, rows[0].MergeMode
			task.GatedSHA, task.PRURL, task.MergedRef = rows[0].GatedSHA, rows[0].PRURL, rows[0].MergedRef
			continue
		}
		merged := make([]string, 0, len(rows))
		allSettled := true
		for _, member := range rows {
			if member.MergeMode == "greenhouse" || member.MergeMode == "pr" && task.MergeMode == "local" {
				task.MergeMode = member.MergeMode
			}
			switch member.State {
			case TaskRepoUnchanged:
			case TaskRepoMerged:
				merged = append(merged, member.Repo+"@"+member.MergedRef)
			default:
				allSettled = false
			}
		}
		if allSettled && len(merged) > 0 {
			task.MergedRef = strings.Join(merged, ",")
		}
	}
	return nil
}

// loadFacts reads the current declaration, refused done and pending merge of
// each active Task.
func (db *DB) loadFacts(ctx context.Context, tasks []Task) error {
	if len(tasks) == 0 {
		return nil
	}
	if err := db.loadTaskMemberFields(ctx, tasks); err != nil {
		return err
	}
	var name string
	if err := db.QueryRowContext(ctx, `SELECT name FROM projects WHERE id=?`, tasks[0].ProjectID).Scan(&name); err != nil {
		return err
	}
	for i := range tasks {
		tasks[i].project = name
	}
	index := map[int64]int{}
	ids := []int64{}
	for i, task := range tasks {
		if task.State == StateActive {
			index[task.ID] = i
			ids = append(ids, task.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT t.id, COALESCE(s.kind,''), `+mergingSQL+`,
		COALESCE((SELECT group_concat(j.value, ', ') FROM events e, json_each(COALESCE(json_extract(e.data_json, '$.skills'), json_array(json_extract(e.data_json, '$.reason')))) j
			WHERE e.id=(SELECT MAX(id) FROM events WHERE task_id=t.id AND kind='done_refused')
			AND e.received_at > COALESCE((SELECT MAX(received_at) FROM events WHERE task_id=t.id AND kind IN ('done','ask','fail')),0)
			AND e.received_at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)),'')
		FROM tasks t LEFT JOIN events s ON s.id=(SELECT id FROM events WHERE task_id=t.id AND kind IN ('done','ask','fail') ORDER BY id DESC LIMIT 1)
			AND s.received_at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)
			AND s.received_at >= COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=t.id),0)
		WHERE t.id IN (SELECT value FROM json_each(?))`, string(encoded))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var fact Task
		if err := rows.Scan(&id, &fact.Declared, &fact.Merging, &fact.DoneRefused); err != nil {
			return err
		}
		task := &tasks[index[id]]
		task.Declared, task.Merging, task.DoneRefused = fact.Declared, fact.Merging, fact.DoneRefused
	}
	return rows.Err()
}

const currentDeclarationSQL = `COALESCE((SELECT s.kind FROM events s WHERE s.id=(SELECT MAX(id) FROM events WHERE task_id=t.id AND kind IN ('done','ask','fail'))
	AND s.received_at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)
	AND s.received_at >= COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=t.id),0)),'')`

const currentDoneSQL = currentDeclarationSQL + `='done'`

const taskMergedSQL = `EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state='merged') AND NOT EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state NOT IN ('merged','unchanged'))`

const mergingSQL = `EXISTS(SELECT 1 FROM actions WHERE task_id=t.id AND state='pending' AND kind='merge') OR (EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state IN ('gated','merging')) AND NOT EXISTS(SELECT 1 FROM task_members r WHERE r.task_id=t.id AND r.state='open')) AND ` + currentDoneSQL

func (t Task) Done() bool { return t.Declared == "done" }

func (t Task) Merged() bool { return t.MergedRef != "" || t.CloseReason == ClosedMerged }

func (db *DB) Tasks(ctx context.Context, projectID int64, includeFinished bool) ([]Task, error) {
	rows, err := db.queries.Tasks(ctx, dbgen.TasksParams{ProjectID: projectID, IncludeFinished: includeFinished})
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, db.taskFromDB(row))
	}
	return tasks, db.loadFacts(ctx, tasks)
}

func (db *DB) OpenTasks(ctx context.Context, projectID int64) ([]Task, error) {
	rows, err := db.queries.OpenTasks(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		task := db.taskFromDB(row)
		action, err := db.ActionByTask(ctx, task.ID)
		if err != nil && !IsNotFound(err) {
			return nil, err
		}
		if err == nil && action.Command == "teardown" && action.OwnerAlive() {
			task.State = "tearing_down"
		}
		tasks = append(tasks, task)
	}
	return tasks, db.loadFacts(ctx, tasks)
}

// TasksInState reads one state's Tasks from the Project state index, so
// per-command maintenance does not load the Project's torn-down history.
func (db *DB) TasksInState(ctx context.Context, projectID int64, state State) ([]Task, error) {
	rows, err := db.queries.TasksInState(ctx, dbgen.TasksInStateParams{ProjectID: projectID, State: string(state)})
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, db.taskFromDB(row))
	}
	return tasks, db.loadFacts(ctx, tasks)
}

// TasksWithPaneLabels returns the Project's Tasks, in any state, whose pane
// label is one of labels. Callers matching live panes read only the Tasks
// those panes can belong to rather than the Project's whole history.
func (db *DB) TasksWithPaneLabels(ctx context.Context, projectID int64, labels []string) ([]Task, error) {
	if len(labels) == 0 {
		return []Task{}, nil
	}
	encoded, err := json.Marshal(labels)
	if err != nil {
		return nil, err
	}
	rows, err := db.queries.TasksWithPaneLabels(ctx, dbgen.TasksWithPaneLabelsParams{ProjectID: projectID, LabelsJson: string(encoded)})
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), Type: row.Type, Title: row.Title, ShortName: row.ShortName, State: State(row.State), WorktreePath: row.WorktreePath, PaneID: row.PaneID, PaneLabel: row.PaneLabel, AgentSessionKind: row.AgentSessionKind})
	}
	return tasks, nil
}

func (db *DB) SpawningLaunchTasks(ctx context.Context, projectID int64) ([]Task, error) {
	rows, err := db.queries.SpawningLaunchTasks(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		task := Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), State: State(row.State), Profile: row.Profile, Harness: row.Harness, Model: row.Model, SkillsJSON: row.SkillsJson, DispatchRule: row.DispatchRule, PaneID: row.PaneID, PaneLabel: row.PaneLabel, PlanRevision: int(row.PlanRevision)}
		task.db = db
		tasks = append(tasks, task)
	}
	return tasks, nil
}

func (db *DB) OpenTaskSummaries(ctx context.Context, projectID int64) ([]Task, error) {
	rows, err := db.queries.OpenTaskSummaries(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), Title: row.Title, ShortName: row.ShortName, State: State(row.State)})
	}
	return tasks, nil
}

func (db *DB) MergedTaskCandidates(ctx context.Context, projectID int64) ([]Task, error) {
	rows, err := db.queries.MergedTaskCandidates(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), Title: row.Title, State: State(row.State)})
	}
	if err := db.loadTaskMemberFields(ctx, tasks); err != nil {
		return nil, err
	}
	return tasks, nil
}

func (db *DB) QueuedMessageTaskIDs(ctx context.Context, projectID int64) ([]int64, error) {
	return db.queries.QueuedMessageTaskIDs(ctx, projectID)
}

func (db *DB) QueuedTaskIDs(ctx context.Context, projectID int64) ([]int64, error) {
	return db.queries.QueuedTaskIDs(ctx, projectID)
}

func (db *DB) MoveQueuedTaskToFront(ctx context.Context, projectID, taskID int64) error {
	rows, err := db.queries.MoveQueuedTaskToFront(ctx, dbgen.MoveQueuedTaskToFrontParams{ProjectID: projectID, ProjectID_2: projectID, ID: taskID})
	if err != nil {
		return err
	}
	if rows == 0 {
		task, err := db.TaskByID(ctx, projectID, taskID)
		if err != nil {
			return err
		}
		return fmt.Errorf("Task t%d is %s, not queued", task.Seq, task.State)
	}
	return nil
}

func (db *DB) ProjectNeedsPass(ctx context.Context, projectID int64) (bool, error) {
	var needed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks INDEXED BY tasks_project_state_idx
		WHERE project_id = ? AND state <> 'closed')
		OR EXISTS(SELECT 1 FROM inbox WHERE project_id = ? AND delivered_at IS NULL AND acked_at IS NULL)`, projectID, projectID).Scan(&needed)
	return needed, err
}

func (db *DB) LiveTasks(ctx context.Context, projectID int64) ([]Task, error) {
	rows, err := db.queries.LiveTasks(ctx, projectID)
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, db.taskFromLiveDB(row))
	}
	return tasks, db.loadFacts(ctx, tasks)
}

func (db *DB) taskFromLiveDB(row dbgen.LiveTasksRow) Task {
	task := Task{
		ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), Type: row.Type, ReviewsTaskID: nullableInt64(row.ReviewsTaskID),
		Title: row.Title, PRTitle: row.PrTitle, ShortName: row.ShortName, State: State(row.State), Profile: row.Profile, Harness: row.Harness, Model: row.Model, SkillsJSON: row.SkillsJson, DispatchRule: row.DispatchRule,
		AutonomyMerge: row.AutonomyMerge, Branch: row.Branch,
		WorktreePath: row.WorktreePath, Launches: int(row.Launches),
		HerdrWorkspaceID: row.HerdrWorkspaceID, PaneID: row.PaneID, PaneLabel: row.PaneLabel, AgentName: row.AgentName, AgentSession: row.AgentSession,
		AgentSessionKind: row.AgentSessionKind, AgentAbsentSince: row.AgentAbsentSince, AgentStatus: row.AgentStatus,
		AgentStatusSince: row.AgentStatusSince, AgentServerStartedAt: row.AgentServerStartedAt,
		LastWorktreeHash: row.LastWorktreeHash, LastProgressAt: row.LastProgressAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, PlanRevision: int(row.PlanRevision), ReportKind: row.ReportKind, ReportDigest: row.ReportDigest,
		ReportManifestJSON: row.ReportManifestJson,
		ContainmentMarker:  row.ContainmentMarker,
	}
	task.db = db
	return task
}

func nullableInt64(value sql.NullInt64) int64 {
	if value.Valid {
		return value.Int64
	}
	return 0
}

func (db *DB) taskFromDB(row dbgen.Task) Task {
	reviewsTaskID := int64(0)
	if row.ReviewsTaskID.Valid {
		reviewsTaskID = row.ReviewsTaskID.Int64
	}
	task := Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), Type: row.Type, ReviewsTaskID: reviewsTaskID,
		Title: row.Title, PRTitle: row.PrTitle, ShortName: row.ShortName, State: State(row.State), CloseReason: row.CloseReason, Profile: row.Profile, Harness: row.Harness, Model: row.Model, SkillsJSON: row.SkillsJson, DispatchRule: row.DispatchRule, PlanJSON: row.PlanJson, PlanRevision: int(row.PlanRevision),
		AutonomyMerge: row.AutonomyMerge,
		Branch:        row.Branch, WorktreePath: row.WorktreePath, Launches: int(row.Launches),
		HerdrWorkspaceID: row.HerdrWorkspaceID, PaneID: row.PaneID, PaneLabel: row.PaneLabel,
		AgentName: row.AgentName, AgentSession: row.AgentSession, AgentSessionKind: row.AgentSessionKind, AgentAbsentSince: row.AgentAbsentSince, AgentStatus: row.AgentStatus, AgentStatusSince: row.AgentStatusSince, AgentServerStartedAt: row.AgentServerStartedAt,
		LastWorktreeHash: row.LastWorktreeHash, LastProgressAt: row.LastProgressAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		ReportKind: row.ReportKind, ReportDigest: row.ReportDigest, ReportManifestJSON: row.ReportManifestJson,
		ContainmentMarker: row.ContainmentMarker, QueuePriority: row.QueuePriority}
	task.db = db
	return task
}

func (db *DB) UpdateTaskContainment(ctx context.Context, taskID int64, marker string) error {
	if marker == "" {
		return fmt.Errorf("Task containment requires a process marker")
	}
	return db.queries.SetTaskContainment(ctx, dbgen.SetTaskContainmentParams{ContainmentMarker: marker, UpdatedAt: time.Now().UnixMilli(), ID: taskID})
}

// TaskObservation is what reconcile last recorded about a Task's pane and
// agent. AgentStatus is the Herdr agent status, or AgentStatusNoPane and
// AgentStatusNoAgent; AgentStatusSince is when Posse first observed it.
type TaskObservation struct {
	PaneID               string
	WorkspaceID          string
	AgentSession         string
	AgentSessionKind     string
	AgentAbsentSince     int64
	AgentServerStartedAt string
	AgentStatus          string
	AgentStatusSince     int64
}

const (
	AgentStatusNoPane  = "no_pane"
	AgentStatusNoAgent = "no_agent"
)

// Observation returns the Task's recorded observation.
func (task Task) Observation() TaskObservation {
	return TaskObservation{
		PaneID: task.PaneID, WorkspaceID: task.HerdrWorkspaceID, AgentSession: task.AgentSession, AgentSessionKind: task.AgentSessionKind,
		AgentAbsentSince: task.AgentAbsentSince, AgentServerStartedAt: task.AgentServerStartedAt,
		AgentStatus: task.AgentStatus, AgentStatusSince: task.AgentStatusSince,
	}
}

func (db *DB) UpdateTaskObservation(ctx context.Context, taskID int64, observation TaskObservation) error {
	ctx, cancel := context.WithTimeout(ctx, ObservationWriteBudget)
	defer cancel()
	unchanged, err := db.taskObservationMatches(ctx, taskID, observation)
	if err != nil {
		return fmt.Errorf("check Task observation: %w", err)
	}
	if unchanged {
		return nil
	}
	if err := db.writeTaskObservation(ctx, taskID, observation, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("write Task observation: %w", err)
	}
	return nil
}

func (db *DB) writeTaskObservation(ctx context.Context, taskID int64, o TaskObservation, updatedAt int64) error {
	params := dbgen.UpdateTaskObservationParams{
		PaneID: o.PaneID, HerdrWorkspaceID: o.WorkspaceID, AgentSession: o.AgentSession, AgentSessionKind: o.AgentSessionKind,
		AgentAbsentSince: o.AgentAbsentSince, AgentServerStartedAt: o.AgentServerStartedAt,
		AgentStatus: o.AgentStatus, AgentStatusSince: o.AgentStatusSince,
		UpdatedAt: updatedAt, ID: taskID,
		PaneID_2: o.PaneID, HerdrWorkspaceID_2: o.WorkspaceID, AgentSession_2: o.AgentSession, AgentSessionKind_2: o.AgentSessionKind,
		AgentAbsentSince_2: o.AgentAbsentSince, AgentServerStartedAt_2: o.AgentServerStartedAt,
		AgentStatus_2: o.AgentStatus, AgentStatusSince_2: o.AgentStatusSince,
	}
	return db.withBusyTimeout(ctx, reconcileWriteBusyTimeoutMillis, func(conn *sql.Conn) error {
		return dbgen.New(conn).UpdateTaskObservation(ctx, params)
	})
}

func (db *DB) taskObservationMatches(ctx context.Context, taskID int64, observation TaskObservation) (bool, error) {
	var current TaskObservation
	err := db.QueryRowContext(ctx, `SELECT pane_id, herdr_workspace_id, agent_session, agent_session_kind, agent_absent_since, agent_server_started_at, agent_status, agent_status_since FROM tasks WHERE id=?`, taskID).Scan(
		&current.PaneID, &current.WorkspaceID, &current.AgentSession, &current.AgentSessionKind, &current.AgentAbsentSince, &current.AgentServerStartedAt, &current.AgentStatus, &current.AgentStatusSince)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, retryableContention(err)
	}
	return current == observation, nil
}

func (db *DB) UpdateProjectObservation(ctx context.Context, project Project, paneID, workspaceID string, absentSince int64) error {
	ctx, cancel := context.WithTimeout(ctx, ObservationWriteBudget)
	defer cancel()
	// Concurrent CLI commands often observe the same Lead pane. Skip the write
	// lock when another reconciliation already recorded this state.
	unchanged, err := db.projectObservationMatches(ctx, project.ID, paneID, workspaceID, absentSince)
	if err != nil || unchanged {
		return err
	}
	return db.writeProjectObservation(ctx, project, paneID, workspaceID, absentSince)
}

func (db *DB) writeProjectObservation(ctx context.Context, project Project, paneID, workspaceID string, absentSince int64) error {
	params := dbgen.UpdateProjectObservationParams{
		PaneID: paneID, WorkspaceID: workspaceID, LeadAbsentSince: absentSince, ProjectID: project.ID,
		ExpectedLeadPaneID: project.LeadPaneID, ExpectedWorkspaceID: project.HerdrWorkspaceID, ExpectedLeadLabel: project.LeadLabel,
	}
	return db.withBusyTimeout(ctx, reconcileWriteBusyTimeoutMillis, func(conn *sql.Conn) error {
		return dbgen.New(conn).UpdateProjectObservation(ctx, params)
	})
}

func (db *DB) projectObservationMatches(ctx context.Context, projectID int64, paneID, workspaceID string, absentSince int64) (bool, error) {
	var currentPaneID, currentWorkspaceID string
	var currentAbsentSince int64
	err := db.QueryRowContext(ctx, `SELECT lead_pane_id, herdr_workspace_id, lead_absent_since FROM projects WHERE id=?`, projectID).Scan(&currentPaneID, &currentWorkspaceID, &currentAbsentSince)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, retryableContention(err)
	}
	return currentPaneID == paneID && currentWorkspaceID == workspaceID && currentAbsentSince == absentSince, nil
}

func (db *DB) UpdateProjectStatus(ctx context.Context, projectID int64, status string) error {
	if status != "active" && status != "missing" && status != "parked" {
		return fmt.Errorf("invalid Project status %q", status)
	}
	if _, err := db.ExecContext(ctx, `UPDATE projects SET status=? WHERE id=?`, status, projectID); err != nil {
		return err
	}
	return nil
}

func (db *DB) ParkProjectIfIdle(ctx context.Context, project Project, now time.Time, grace time.Duration) (bool, error) {
	cutoff := now.Add(-grace).UnixMilli()
	result, err := db.ExecContext(ctx, `UPDATE projects SET status='parked'
		WHERE id=? AND status<>'parked' AND down_at=0 AND lead_pane_id=? AND lead_absent_since=? AND lead_absent_since>0 AND lead_absent_since<=?
		AND NOT EXISTS (SELECT 1 FROM tasks t WHERE t.project_id=projects.id AND (t.state='active' AND NOT (`+taskMergedSQL+`) AND `+currentDeclarationSQL+`='' OR t.agent_status='working'))`,
		project.ID, project.LeadPaneID, project.LeadAbsentSince, cutoff)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return false, err
	}
	return true, nil
}

func (db *DB) UpdateProgress(ctx context.Context, taskID int64, worktreeHash string, at int64) error {
	return db.queries.UpdateProgress(ctx, dbgen.UpdateProgressParams{LastWorktreeHash: worktreeHash, LastProgressAt: at, UpdatedAt: at, ID: taskID})
}

func (db *DB) ResetProgress(ctx context.Context, taskID int64) error {
	return db.queries.ResetProgress(ctx, dbgen.ResetProgressParams{UpdatedAt: time.Now().UnixMilli(), ID: taskID})
}

type Notice struct {
	ID                int64
	ProjectID         int64
	TaskID            int64
	Kind              string
	Summary           string
	DataJSON          string
	CreatedAt         int64
	DeliveredAt       int64
	AckedAt           int64
	CommandNotifiedAt int64
}

func (db *DB) CreateNotice(ctx context.Context, notice Notice) (int64, error) {
	result, err := insertNotice(ctx, db, notice)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, nil
}

// CreateNoticeIfNoneOpen inserts the Notice only when the Project has no
// unacknowledged Notice of the same kind, in one statement so concurrent
// processes cannot both insert. It reports whether a row was created.
func (db *DB) CreateNoticeIfNoneOpen(ctx context.Context, notice Notice) (bool, error) {
	if notice.DataJSON == "" {
		notice.DataJSON = "{}"
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE project_id=? AND kind=? AND acked_at IS NULL)`, notice.ProjectID, notice.Kind).Scan(&exists); err != nil || exists {
		return false, err
	}
	if err := insertNoticeTx(ctx, tx, notice); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

func IsNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }

var ErrProjectNotEmpty = errors.New("project has Tasks")

func (db *DB) DeleteEmptyProject(ctx context.Context, projectID int64) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var tasks int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE project_id=?`, projectID).Scan(&tasks); err != nil {
		return err
	}
	if tasks != 0 {
		return ErrProjectNotEmpty
	}
	if err := deleteProjectReferences(ctx, tx, projectID); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM projects WHERE id=?`, projectID)
	if err != nil {
		return projectReferenceConstraint(err)
	}
	if deleted, err := result.RowsAffected(); err != nil {
		return err
	} else if deleted == 0 {
		return sql.ErrNoRows
	}
	if err := projectReferenceConstraint(tx.Commit()); err != nil {
		return err
	}
	return nil
}
