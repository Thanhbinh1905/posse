package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing/fstest"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	dbgen "github.com/thanhbinh1905/posse/internal/store/sqlc"
	"github.com/thanhbinh1905/posse/internal/taskplan"
	"modernc.org/sqlite"
)

//go:embed migrations/*.sql upgrades/*.sql
var migrationFiles embed.FS

type DB struct {
	*sql.DB
	Path                 string
	queries              *dbgen.Queries
	planCacheMu          sync.Mutex
	planCache            map[taskPlanCacheKey]cachedTaskPlan
	planCacheBytes       int64
	snapshotDeferralMu   sync.Mutex
	snapshotDeferralLock *os.File
	snapshotCaptured     func(kind string)
}

func (db *DB) Close() error {
	db.snapshotDeferralMu.Lock()
	defer db.snapshotDeferralMu.Unlock()
	err := db.DB.Close()
	lock := db.snapshotDeferralLock
	db.snapshotDeferralLock = nil
	if lock != nil {
		err = errors.Join(err, lock.Close())
	}
	return err
}

var ErrNotFound = sql.ErrNoRows
var ErrStateRace = errors.New("Task state changed concurrently")
var ErrMessageDeliveryInProgress = errors.New("a message delivery is already in progress")
var ErrBusy = errors.New("database contention; retry the operation")

const sqliteBusyTimeoutMillis = 5000
const baselineMigrationVersion int64 = 20261120180000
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

func OpenAt(path string) (*DB, error) {
	return openAt(path, storeOpenMigrationBudget)
}

func openAt(path string, timeout time.Duration) (*DB, error) {
	return openAtWithBusyTimeout(path, timeout, sqliteBusyTimeoutMillis*time.Millisecond)
}

func openAtWithBusyTimeout(path string, timeout, busyTimeout time.Duration) (*DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	captureTemplate := seedNewStore(path)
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
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	result := &DB{DB: database, Path: path}
	result.queries = dbgen.New(result)
	if err := result.MigrateIfNeeded(ctx); err != nil {
		_ = database.Close()
		return nil, err
	}
	if captureTemplate {
		result.captureNewStoreTemplate(ctx)
	}
	return result, nil
}

func (db *DB) MigrateIfNeeded(ctx context.Context) (migrationErr error) {
	defer func() { migrationErr = retryableContention(migrationErr) }()
	sources, err := embeddedMigrations()
	if err != nil {
		return err
	}
	applied, err := db.appliedMigrations(ctx)
	if err != nil {
		return err
	}
	if len(applied) > 0 && !applied[baselineMigrationVersion] {
		latest := int64(0)
		for version := range applied {
			if version > latest {
				latest = version
			}
		}
		if latest < 95 {
			return fmt.Errorf("home schema version %d is too old for direct upgrade; update to posse v0.33.0 first", latest)
		}
		if !applied[95] {
			return fmt.Errorf("home schema does not include minimum supported migration 95; update to posse v0.33.0 first")
		}
	}
	if db.schemaCurrent(ctx, sources) {
		return nil
	}
	hasBaseline := applied[baselineMigrationVersion]
	hasAppliedUpgrade, hasMissingUpgrade := false, false
	for _, source := range sources {
		if source.version > 95 && source.version < baselineMigrationVersion {
			hasAppliedUpgrade = hasAppliedUpgrade || applied[source.version]
			hasMissingUpgrade = hasMissingUpgrade || !applied[source.version]
		}
	}
	runUpgrades := len(applied) > 0 && (!hasBaseline || hasAppliedUpgrade && hasMissingUpgrade)
	activeSources := make([]migrationSource, 0, len(sources))
	for _, source := range sources {
		if source.version >= baselineMigrationVersion || runUpgrades && source.version > 95 && source.version < baselineMigrationVersion {
			activeSources = append(activeSources, source)
		}
	}
	lock, err := awaitMigrationLock(ctx, db.Path)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer beatMigrationLock(db.Path)()
	var journalMode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalMode); err != nil {
		return err
	}
	if !strings.EqualFold(journalMode, "wal") {
		if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL"); err != nil {
			return err
		}
	}
	if err := db.checkSchema(ctx, sources, activeSources); err != nil {
		return err
	}
	dirs := []string{"migrations"}
	phases := [][]string{dirs}
	if runUpgrades {
		phases = [][]string{{"upgrades"}}
		if !hasBaseline {
			phases = append(phases, []string{"migrations"})
		}
	}
	for phaseIndex, phaseDirs := range phases {
		migrations := fstest.MapFS{}
		for _, dir := range phaseDirs {
			entries, err := fs.ReadDir(migrationFiles, dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				data, err := fs.ReadFile(migrationFiles, filepath.Join(dir, entry.Name()))
				if err != nil {
					return err
				}
				migrations[entry.Name()] = &fstest.MapFile{Data: data}
			}
		}
		var lastErr error
		appliedPhase := false
		for attempt := 0; attempt < 20; attempt++ {
			provider, err := goose.NewProvider(goose.DialectSQLite3, db.DB, migrations, goose.WithAllowOutofOrder(true))
			if err != nil {
				return err
			}
			missing, err := missingMigrationVersions(ctx, provider)
			if err == nil {
				var results []*goose.MigrationResult
				results, err = provider.Up(ctx)
				if err == nil {
					missingSet := make(map[int64]bool, len(missing))
					for _, version := range missing {
						missingSet[version] = true
					}
					var changed []string
					for _, result := range results {
						if missingSet[result.Source.Version] {
							changed = append(changed, strconv.FormatInt(result.Source.Version, 10))
						}
					}
					if len(changed) > 0 {
						log.Printf("posse: applied missing migrations: %s", strings.Join(changed, ", "))
					}
					appliedPhase = true
					break
				}
			}
			lastErr = err
			if !strings.Contains(strings.ToLower(err.Error()), "locked") && !strings.Contains(strings.ToLower(err.Error()), "busy") {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(attempt+1) * 25 * time.Millisecond):
			}
		}
		if !appliedPhase {
			return fmt.Errorf("migrate database after concurrent access: %w", lastErr)
		}
		if runUpgrades && !hasBaseline && phaseIndex == 0 {
			if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO task_plan_input_migration(id,completed) VALUES(1,0)`); err != nil {
				return err
			}
			if err := db.migrateTaskPlanInputsWhileLocked(ctx); err != nil {
				return err
			}
		}
	}
	return db.recordChecksums(ctx, activeSources)
}

func missingMigrationVersions(ctx context.Context, provider *goose.Provider) ([]int64, error) {
	current, err := provider.GetDBVersion(ctx)
	if err != nil {
		return nil, err
	}
	statuses, err := provider.Status(ctx)
	if err != nil {
		return nil, err
	}
	missing := make([]int64, 0)
	for _, status := range statuses {
		if status.State == goose.StatePending && status.Source.Version < current {
			missing = append(missing, status.Source.Version)
		}
	}
	return missing, nil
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
	if err := db.PersistTask(ctx, taskID); err != nil {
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
	if err := tx.Commit(); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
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
		if _, err := tx.ExecContext(ctx, `INSERT INTO approvals(task_id,action,user_quote,at) VALUES(?,'discard',?,?)`, taskID, quote, time.Now().UnixMilli()); err != nil {
			return err
		}
	} else {
		var approved bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM approvals WHERE task_id=? AND action='discard')`, taskID).Scan(&approved); err != nil {
			return err
		}
		if !approved {
			return fmt.Errorf("recorded User approval for discard is required")
		}
	}
	if err := closeTx(ctx, tx, taskID, ClosedDiscarded); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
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

func (db *DB) RecordMergeAuthority(ctx context.Context, taskID, projectID int64, quote, actor, grantSource, configKey, configValue, observedConfig string) error {
	if actor != "user" && actor != "lead" {
		return fmt.Errorf("invalid merge authority actor %q", actor)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO approvals(task_id,action,user_quote,at,actor,grant_source,config_approval_id,observed_config)
		VALUES(?,'merge',?,?,?, ?, (SELECT id FROM config_approvals WHERE project_id=? AND key=? AND action='set' AND value=? ORDER BY id DESC LIMIT 1),?)`, taskID, quote, time.Now().UnixMilli(), actor, grantSource, projectID, configKey, configValue, observedConfig); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) RecordApproval(ctx context.Context, taskID int64, action, quote string) error {
	if strings.TrimSpace(quote) == "" {
		return fmt.Errorf("user approval quote is required")
	}
	return db.queries.InsertApproval(ctx, dbgen.InsertApprovalParams{TaskID: taskID, Action: action, UserQuote: quote, At: time.Now().UnixMilli()})
}

func (db *DB) RecordApprovalWithBranch(ctx context.Context, taskID int64, action, quote, branchSHA string) error {
	if strings.TrimSpace(quote) == "" {
		return fmt.Errorf("user approval quote is required")
	}
	_, err := db.ExecContext(ctx, `INSERT INTO approvals(task_id,action,user_quote,branch_sha,at) VALUES(?,?,?,?,?)`, taskID, action, quote, branchSHA, time.Now().UnixMilli())
	return err
}

func (db *DB) LatestApprovalBranchSHA(ctx context.Context, taskID int64, action string) (string, error) {
	var branchSHA string
	err := db.QueryRowContext(ctx, `SELECT branch_sha FROM approvals WHERE task_id=? AND action=? ORDER BY at DESC,id DESC LIMIT 1`, taskID, action).Scan(&branchSHA)
	return branchSHA, err
}

func (db *DB) HasApproval(ctx context.Context, taskID int64, action string) (bool, error) {
	var count int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM approvals WHERE task_id=? AND action=?`, taskID, action).Scan(&count)
	return count > 0, err
}

func (db *DB) LatestApprovalQuote(ctx context.Context, taskID int64, action string) (string, error) {
	var quote string
	err := db.QueryRowContext(ctx, `SELECT user_quote FROM approvals WHERE task_id=? AND action=? ORDER BY at DESC,id DESC LIMIT 1`, taskID, action).Scan(&quote)
	return quote, err
}

// TransitionWithoutUnmergedWork tears a finished (done) Task down without a
// User-approved discard. The caller must have verified that the Task has

// TaskEverWorked reports whether a Worker of the Task ever started a turn or
// declared anything. The fail Posse records for a failed start does not count.
func (db *DB) TaskEverWorked(ctx context.Context, taskID int64) (bool, error) {
	var worked bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE task_id=? AND kind IN ('turn_start','worked')) OR EXISTS(SELECT 1 FROM signals WHERE task_id=? AND COALESCE(json_extract(data_json,'$.source'),'')<>'start')`, taskID, taskID).Scan(&worked)
	return worked, err
}

func (db *DB) CreateTask(ctx context.Context, projectID int64, task Task) (int64, error) {
	planJSON, err := db.bindTaskPlan(task, task.Seq)
	if err != nil {
		return 0, err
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
		Title: task.Title, PrTitle: task.PRTitle, ShortName: task.ShortName, State: string(task.State), Profile: task.Profile, DispatchRule: task.DispatchRule,
		MergeMode: task.MergeMode, AutonomyReview: task.AutonomyReview, AutonomyMerge: task.AutonomyMerge,
		Branch: task.Branch, BaseRef: task.BaseRef, TargetBranch: task.TargetBranch, WorktreePath: task.WorktreePath,
		HerdrWorkspaceID: task.HerdrWorkspaceID, PaneID: task.PaneID, PaneLabel: task.PaneLabel,
		AgentName: task.AgentName, AgentSession: task.AgentSession, AgentSessionKind: task.AgentSessionKind, PrUrl: task.PRURL, MergedRef: task.MergedRef,
		LastOutputHash: task.LastOutputHash, LastWorktreeHash: task.LastWorktreeHash,
		LastProgressAt: task.LastProgressAt, AgentAbsentSince: task.AgentAbsentSince, IdleSince: task.IdleSince, CreatedAt: now, UpdatedAt: now, PlanJson: planJSON,
		ReportKind: task.ReportKind, PaneShellIdentity: task.PaneShellIdentity, PlanRevision: int64(storedPlanRevision(planJSON)),
	})
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if planJSON != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, id, planJSON); err != nil {
			return 0, err
		}
	}
	if len(task.ReviewTargets) != 0 {
		if task.Type != "review" {
			return 0, ErrReviewVerdictType
		}
		if err := insertReviewTargets(ctx, tx, id, task.ReviewTargets); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if err := db.PersistTask(ctx, id); err != nil {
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

type TaskLaunchIdentity struct {
	TaskID          int64  `toml:"task_id" json:"task_id"`
	LaunchNumber    int    `toml:"launch_number" json:"launch_number"`
	PlanRevision    int    `toml:"plan_revision,omitempty" json:"plan_revision"`
	Profile         string `toml:"profile" json:"profile"`
	ConfiguredModel string `toml:"configured_model" json:"configured_model"`
	ModelKnown      bool   `toml:"model_known" json:"model_known"`
}

type Task struct {
	planLoader               func(string, int) (*taskplan.Plan, error) `toml:"-"`
	planJSONFingerprint      [32]byte                                  `toml:"-"`
	planJSONFingerprintValid bool                                      `toml:"-"`
	PlanRevision             int                                       `toml:"-"`
	QueuePriority            int64                                     `toml:"queue_priority,omitempty"`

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
	DoneRefused    string `toml:"-"`
	Profile        string `toml:"profile"`
	DispatchRule   string `toml:"dispatch_rule"`
	PlanJSON       string `toml:"plan_json,omitempty"`
	MergeMode      string `toml:"landing_mode"`
	AutonomyReview string `toml:"autonomy_review"`
	AutonomyMerge  string `toml:"autonomy_land"`
	Branch         string `toml:"branch"`
	BaseRef        string `toml:"base_ref"`
	TargetBranch   string `toml:"target_branch"`
	WorktreePath   string `toml:"worktree_path"`
	SandboxID      int64  `toml:"mount_id"`
	Launches       int    `toml:"launches"`
	// ReviewTargets is read only when a Review Task is created; the store keeps
	// the bound commits in review_targets.
	ReviewTargets        []ReviewTarget `toml:"-"`
	GatedSHA             string         `toml:"gated_sha"`
	HerdrWorkspaceID     string         `toml:"herdr_workspace_id"`
	PaneID               string         `toml:"pane_id"`
	PaneLabel            string         `toml:"pane_label"`
	PaneShellIdentity    string         `toml:"pane_shell_identity,omitempty"`
	AgentName            string         `toml:"agent_name"`
	AgentSession         string         `toml:"agent_session"`
	AgentSessionKind     string         `toml:"agent_session_kind"`
	AgentAbsentSince     int64          `toml:"agent_absent_since"`
	IdleSince            int64          `toml:"idle_since"`
	AgentStatus          string         `toml:"agent_status,omitempty"`
	AgentStatusSince     int64          `toml:"agent_status_since,omitempty"`
	AgentServerStartedAt string         `toml:"agent_server_started_at"`
	PRURL                string         `toml:"pr_url"`
	MergedRef            string         `toml:"landed_ref"`
	LastOutputHash       string         `toml:"last_output_hash"`
	LastWorktreeHash     string         `toml:"last_worktree_hash"`
	LastProgressAt       int64          `toml:"last_progress_at"`
	CreatedAt            int64          `toml:"created_at"`
	UpdatedAt            int64          `toml:"updated_at"`
	ReportKind           string         `toml:"report_kind,omitempty"`
	ReportDigest         string         `toml:"report_digest,omitempty"`
	ReportManifestJSON   string         `toml:"report_manifest_json,omitempty"`
	ContainmentMode      string         `toml:"containment_mode,omitempty"`
	ContainmentPath      string         `toml:"containment_path,omitempty"`
	ContainmentMarker    string         `toml:"containment_marker,omitempty"`
}

type Sandbox struct {
	ID         int64
	ProjectID  int64
	Number     int
	Path       string
	State      string
	TaskID     int64
	AcquiredAt int64
	ReleasedAt int64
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
	inPlace := false
	if plan, err := task.AdmittedPlan(); err != nil {
		return 0, 0, err
	} else if plan != nil && plan.Execution.Mode == "in-place" {
		inPlace = true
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
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0)+1 FROM tasks WHERE project_id=?`, projectID).Scan(&seq); err != nil {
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
	if task.Branch == "" && !inPlace && task.State != StateQueued {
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
	planJSON, err := db.bindTaskPlan(task, seq)
	if err != nil {
		return 0, 0, err
	}
	if err := validateTaskDependenciesTx(ctx, tx.Tx, projectID, seq, task.Type, planJSON); err != nil {
		return 0, 0, err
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
	err = tx.QueryRowContext(ctx, `INSERT INTO tasks(project_id,seq,type,reviews_task_id,title,short_name,state,profile,dispatch_rule,landing_mode,autonomy_review,autonomy_land,branch,base_ref,target_branch,worktree_path,pane_label,created_at,updated_at,plan_json,report_kind,workflow_run_id,plan_revision)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'posse:' || ? || ':t' || ?, ?, ?, ?, ?, ?, ?) RETURNING id`,
		projectID, seq, task.Type, nullableID(task.ReviewsTaskID), task.Title, task.ShortName, string(task.State), task.Profile, task.DispatchRule,
		task.MergeMode, task.AutonomyReview, task.AutonomyMerge, task.Branch, task.BaseRef, task.TargetBranch, task.WorktreePath,
		projectName, seq, now, now, planJSON, task.ReportKind, "", storedPlanRevision(planJSON)).Scan(&id)
	if err != nil {
		return 0, 0, err
	}
	if planJSON != "" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, id, planJSON); err != nil {
			return 0, 0, err
		}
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
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	if err := db.PersistTask(ctx, id); err != nil {
		return 0, 0, err
	}
	return id, seq, nil
}

func validateTaskDependenciesTx(ctx context.Context, tx *sql.Tx, projectID int64, taskSequence int, taskType, planJSON string, previousDependencies ...[]dispatch.Dependency) error {
	if planJSON == "" {
		return nil
	}
	plan, err := taskplan.Decode(planJSON)
	if err != nil {
		return err
	}
	if len(plan.Dependencies) == 0 {
		return nil
	}
	if taskType == "review" {
		return fmt.Errorf("review readiness comes from review_of; after is not valid for Review Tasks")
	}
	seen := make(map[int]bool, len(plan.Dependencies))
	for _, dependency := range plan.Dependencies {
		predecessorSequence, parseErr := strconv.Atoi(strings.TrimPrefix(dependency.TaskID, "t"))
		if parseErr != nil || predecessorSequence < 1 {
			return fmt.Errorf("invalid Task prerequisite %q", dependency.TaskID)
		}
		if predecessorSequence == taskSequence {
			return fmt.Errorf("Task cannot depend on itself")
		}
		if predecessorSequence > taskSequence {
			if len(previousDependencies) == 0 || !isLandedRethinkSuccessorTx(ctx, tx, projectID, taskSequence, predecessorSequence, dependency, previousDependencies[0]) {
				return fmt.Errorf("Task prerequisite %s cannot refer to a future Task", dependency.TaskID)
			}
		}
		if seen[predecessorSequence] {
			return fmt.Errorf("Task prerequisite %s is duplicated", dependency.TaskID)
		}
		seen[predecessorSequence] = true
		var predecessorType, reportKind string
		var predecessorState State
		err := tx.QueryRowContext(ctx, `SELECT type,state,report_kind FROM tasks WHERE project_id=? AND seq=?`, projectID, predecessorSequence).Scan(&predecessorType, &predecessorState, &reportKind)
		if err != nil {
			return fmt.Errorf("unknown Task prerequisite %s", dependency.TaskID)
		}
		switch dependency.Milestone {
		case "reported":
			if predecessorType != "research" && predecessorType != "review" {
				return fmt.Errorf("reported prerequisite %s must be a Research or Review Task", dependency.TaskID)
			}
		case "accepted":
			if predecessorType != "research" || reportKind != "spec" && reportKind != "tickets" {
				return fmt.Errorf("accepted prerequisite %s must be a publication-bound Research Task", dependency.TaskID)
			}
		case "landed":
			if predecessorType != "change" {
				return fmt.Errorf("landed prerequisite %s must be a Change Task", dependency.TaskID)
			}
		default:
			return fmt.Errorf("invalid prerequisite milestone %q", dependency.Milestone)
		}
	}
	return nil
}

// isLandedRethinkSuccessorTx keeps a prerequisite on a later Change Task that
// a revision admitted before `supersedes` was removed.
func isLandedRethinkSuccessorTx(ctx context.Context, tx *sql.Tx, projectID int64, queuedSequence, successorSequence int, replacement dispatch.Dependency, previous []dispatch.Dependency) bool {
	if replacement.Milestone != "landed" || !slices.Contains(previous, replacement) {
		return false
	}
	var landedRef string
	if err := tx.QueryRowContext(ctx, `SELECT landed_ref FROM tasks WHERE project_id=? AND seq=? AND type='change'`, projectID, successorSequence).Scan(&landedRef); err != nil || landedRef == "" {
		return false
	}
	cyclic, err := taskDependencyPathTx(ctx, tx, projectID, successorSequence, queuedSequence, make(map[int]bool))
	return err == nil && !cyclic
}

func taskDependencyPathTx(ctx context.Context, tx *sql.Tx, projectID int64, fromSequence, targetSequence int, seen map[int]bool) (bool, error) {
	if fromSequence == targetSequence {
		return true, nil
	}
	if seen[fromSequence] {
		return false, nil
	}
	seen[fromSequence] = true
	var planJSON string
	if err := tx.QueryRowContext(ctx, `SELECT plan_json FROM tasks WHERE project_id=? AND seq=?`, projectID, fromSequence).Scan(&planJSON); err != nil {
		return false, err
	}
	if planJSON == "" {
		return false, nil
	}
	plan, err := taskplan.Decode(planJSON)
	if err != nil {
		return false, err
	}
	for _, dependency := range plan.Dependencies {
		path, err := taskDependencyPathTx(ctx, tx, projectID, mustTaskSequence(dependency.TaskID), targetSequence, seen)
		if err != nil || path {
			return path, err
		}
	}
	return false, nil
}

func (db *DB) UnmetTaskDependencies(ctx context.Context, projectID int64, dependencies []dispatch.Dependency) ([]string, error) {
	unmet := make([]string, 0)
	for _, dependency := range dependencies {
		var predecessorID int64
		var state State
		var mergedRef, reportDigest string
		if err := db.QueryRowContext(ctx, `SELECT id,state,landed_ref,report_digest FROM tasks WHERE project_id=? AND seq=?`, projectID, mustTaskSequence(dependency.TaskID)).Scan(&predecessorID, &state, &mergedRef, &reportDigest); err != nil {
			return nil, fmt.Errorf("unknown Task prerequisite %s", dependency.TaskID)
		}
		ready := false
		switch dependency.Milestone {
		case "reported":
			ready = reportDigest != ""
		case "accepted":
			var accepted bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM report_acceptances WHERE report_task_id=?)`, predecessorID).Scan(&accepted); err != nil {
				return nil, err
			}
			ready = accepted
		case "landed":
			ready = mergedRef != ""
		}
		if !ready {
			reason := dependency.TaskID + ":" + dependency.Milestone
			if state == StateClosed {
				reason += " (predecessor closed)"
			}
			unmet = append(unmet, reason)
		}
	}
	return unmet, nil
}

func mustTaskSequence(taskID string) int {
	sequence, _ := strconv.Atoi(strings.TrimPrefix(taskID, "t"))
	return sequence
}

// BeginSandboxRelease records that the checkout has been reset and no longer
// contains Task work. Its Git lock may now be removed without ever exposing
// an unlocked checkout that the database still describes as held.
func (db *DB) BeginSandboxRelease(ctx context.Context, sandboxID, taskID int64) error {
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM mounts WHERE id=? AND task_id=? AND state='held'`, sandboxID, taskID).Scan(&projectID); err != nil {
		return err
	}
	result, err := db.ExecContext(ctx, `UPDATE mounts SET state='releasing' WHERE id=? AND task_id=? AND state='held'`, sandboxID, taskID)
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
	return db.PersistProject(ctx, projectID)
}

// FinishSandboxRelease is retryable after a crash. A failed Task snapshot write
// may follow the committed idle transition; callers must never relock it.
func (db *DB) FinishSandboxRelease(ctx context.Context, sandboxID, taskID int64) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE mounts SET state='idle',task_id=NULL,released_at=? WHERE id=? AND task_id=? AND state='releasing'`, now, sandboxID, taskID)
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
	result, err = tx.ExecContext(ctx, `UPDATE tasks SET mount_id=NULL,updated_at=? WHERE id=? AND mount_id=?`, now, taskID, sandboxID)
	if err != nil {
		return err
	}
	count, err = result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrStateRace
	}
	if err := db.releaseSandboxLeaseTx(ctx, tx, sandboxID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) UpdateTaskSandboxPath(ctx context.Context, taskID, sandboxID int64, path string) error {
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET mount_id=NULLIF(?,0),worktree_path=?,updated_at=? WHERE id=?`, sandboxID, path, time.Now().UnixMilli(), taskID); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) UpdateTaskWorkspace(ctx context.Context, taskID int64, workspaceID, paneID string) error {
	if err := db.queries.UpdateTaskWorkspace(ctx, dbgen.UpdateTaskWorkspaceParams{HerdrWorkspaceID: workspaceID, PaneID: paneID, UpdatedAt: time.Now().UnixMilli(), ID: taskID}); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) UpdateTaskAgentServerGeneration(ctx context.Context, taskID int64, generation string) error {
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET agent_server_started_at=?,updated_at=? WHERE id=?`, generation, time.Now().UnixMilli(), taskID); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) BreakSandbox(ctx context.Context, sandboxID, taskID int64) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE mounts SET state='broken',task_id=NULL,released_at=? WHERE id=? AND task_id=? AND state='held'`, now, sandboxID, taskID)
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
	result, err = tx.ExecContext(ctx, `UPDATE tasks SET mount_id=NULL,updated_at=? WHERE id=? AND mount_id=?`, now, taskID, sandboxID)
	if err != nil {
		return err
	}
	count, err = result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return ErrStateRace
	}
	// A quarantined Sandbox holds no resource lease; only a Task-owned Sandbox does.
	if err := db.releaseSandboxLeaseTx(ctx, tx, sandboxID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) Sandboxes(ctx context.Context, projectID int64) ([]Sandbox, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,n,path,state,COALESCE(task_id,0),acquired_at,released_at FROM mounts WHERE project_id=? ORDER BY n`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	sandboxes := []Sandbox{}
	for rows.Next() {
		var sandbox Sandbox
		if err := rows.Scan(&sandbox.ID, &sandbox.ProjectID, &sandbox.Number, &sandbox.Path, &sandbox.State, &sandbox.TaskID, &sandbox.AcquiredAt, &sandbox.ReleasedAt); err != nil {
			return nil, err
		}
		sandboxes = append(sandboxes, sandbox)
	}
	return sandboxes, rows.Err()
}

func (db *DB) SandboxByTask(ctx context.Context, taskID int64) (Sandbox, error) {
	var sandbox Sandbox
	err := db.QueryRowContext(ctx, `SELECT id,project_id,n,path,state,COALESCE(task_id,0),acquired_at,released_at FROM mounts WHERE task_id=?`, taskID).Scan(&sandbox.ID, &sandbox.ProjectID, &sandbox.Number, &sandbox.Path, &sandbox.State, &sandbox.TaskID, &sandbox.AcquiredAt, &sandbox.ReleasedAt)
	return sandbox, err
}

func (db *DB) SetTaskGatedSHA(ctx context.Context, taskID int64, sha string) error {
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET gated_sha=?,updated_at=? WHERE id=? AND state='active'`, sha, time.Now().UnixMilli(), taskID); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

// ClearTaskGatedSHA forgets the recorded merge head, for the Task and for
// each workspace member not already merging through a pull request.
func (db *DB) ClearTaskGatedSHA(ctx context.Context, taskID int64) error {
	now := time.Now().UnixMilli()
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET gated_sha='',updated_at=? WHERE id=?`, now, taskID); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `UPDATE task_repos SET state='open',gated_sha='',updated_at=? WHERE task_id=? AND state IN ('gated','unchanged')`, now, taskID); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

type Project struct {
	ID               int64  `toml:"id"`
	UUID             string `toml:"uuid" json:"-"`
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
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	var launches int
	if err := tx.QueryRowContext(ctx, `UPDATE tasks SET launches=launches+1,updated_at=? WHERE id=? RETURNING launches`, now, taskID).Scan(&launches); err != nil {
		return 0, err
	}
	if modelKnown && strings.TrimSpace(configuredModel) == "" {
		modelKnown = false
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_launch_identities(task_id,launch_number,profile_name,configured_model,model_known,plan_revision) SELECT id,?,?,?,?,plan_revision FROM tasks WHERE id=?`, launches, profile, configuredModel, modelKnown, taskID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return launches, db.PersistTask(ctx, taskID)
}

// TaskLaunchIdentities returns the configured Profile and model values recorded
// for each launch. Missing rows remain visible through the caller's comparison
// of these rows with Task.Launches; they are not reconstructed from current config.
func (db *DB) TaskLaunchIdentities(ctx context.Context, taskID int64) ([]TaskLaunchIdentity, error) {
	rows, err := db.QueryContext(ctx, `SELECT task_id,launch_number,profile_name,configured_model,model_known,plan_revision FROM task_launch_identities WHERE task_id=? ORDER BY launch_number`, taskID)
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

func (db *DB) NextLeadLaunch(ctx context.Context, projectID int64) (int, error) {
	var launches int
	err := db.QueryRowContext(ctx, `UPDATE projects SET lead_launches=lead_launches+1 WHERE id=? RETURNING lead_launches`, projectID).Scan(&launches)
	if err != nil {
		return 0, err
	}
	return launches, db.PersistProject(ctx, projectID)
}

func (db *DB) ClearLead(ctx context.Context, projectID int64) error {
	if _, err := db.ExecContext(ctx, `UPDATE projects SET lead_pane_id='',lead_label='',lead_absent_since=0 WHERE id=?`, projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

func (db *DB) CreateProject(ctx context.Context, name, root, defaultBranch string) (Project, error) {
	uuid, err := newProjectUUID()
	if err != nil {
		return Project{}, err
	}
	now := time.Now().UnixMilli()
	result, err := db.queries.InsertProject(ctx, dbgen.InsertProjectParams{Name: name, Root: root, DefaultBranch: defaultBranch, CreatedAt: now, LastActivityAt: now, ProjectUuid: uuid})
	if err != nil {
		return Project{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return Project{}, err
	}
	project := Project{ID: id, UUID: uuid, Name: name, Root: root, DefaultBranch: defaultBranch, Kind: ProjectKindRepo, Status: "active", CreatedAt: now, LastActivityAt: now}
	if err := db.PersistProject(ctx, id); err != nil {
		return Project{}, err
	}
	return project, nil
}

// IsDown reports that the User stopped this Project with `posse down`.
// Nothing restarts its Lead or Workers until `posse up`.
func (p Project) IsDown() bool { return p.DownAt != 0 }

func (p Project) IsParked() bool { return p.Status == "parked" }

func (db *DB) MarkProjectDown(ctx context.Context, projectID int64) error {
	if err := db.queries.MarkProjectDown(ctx, dbgen.MarkProjectDownParams{DownAt: time.Now().UnixMilli(), ID: projectID}); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

// ClearDownProjectLead forgets the stopped Lead pane of a down Project.
func (db *DB) ClearDownProjectLead(ctx context.Context, projectID int64) error {
	if err := db.queries.ClearDownProjectLead(ctx, projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

func (db *DB) SetProjectLead(ctx context.Context, projectID int64, workspaceID, paneID, label string) error {
	if err := db.queries.SetProjectLead(ctx, dbgen.SetProjectLeadParams{HerdrWorkspaceID: workspaceID, LeadPaneID: paneID, LeadLabel: label, LastActivityAt: time.Now().UnixMilli(), ID: projectID}); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

func (db *DB) SetProjectWorkspace(ctx context.Context, projectID int64, workspaceID string) error {
	if _, err := db.ExecContext(ctx, `UPDATE projects SET herdr_workspace_id=?,lead_pane_id='',lead_label='',lead_absent_since=0 WHERE id=?`, workspaceID, projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
}

type LeadStartClaim struct {
	ClaimedAt int64
	Holder    string
	PID       int64
}

func (db *DB) ClaimLeadStart(ctx context.Context, projectID int64, now, staleBefore int64, holder string, pid int) (bool, error) {
	result, err := db.queries.InsertLeadStartClaim(ctx, dbgen.InsertLeadStartClaimParams{ProjectID: projectID, ClaimedAt: now, Holder: holder, Pid: int64(pid)})
	if err != nil {
		return false, retryableContention(err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 1 {
		return rows == 1, err
	}
	claim, err := db.queries.LeadStartClaim(ctx, projectID)
	if err != nil {
		return false, retryableContention(err)
	}
	if claim.ClaimedAt > staleBefore && processAlive(int(claim.Pid)) {
		return false, nil
	}
	result, err = db.queries.ReclaimLeadStartClaim(ctx, dbgen.ReclaimLeadStartClaimParams{
		ClaimedAt: now, Holder: holder, Pid: int64(pid), ProjectID: projectID,
		ClaimedAt_2: claim.ClaimedAt, Holder_2: claim.Holder, Pid_2: claim.Pid,
	})
	if err != nil {
		return false, retryableContention(err)
	}
	rows, err = result.RowsAffected()
	return rows == 1, err
}

func (db *DB) LeadStartClaim(ctx context.Context, projectID int64) (LeadStartClaim, error) {
	claim, err := db.queries.LeadStartClaim(ctx, projectID)
	return LeadStartClaim{ClaimedAt: claim.ClaimedAt, Holder: claim.Holder, PID: claim.Pid}, err
}

func (db *DB) ReleaseLeadStart(ctx context.Context, projectID int64, holder string, pid int) error {
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		err = retryableContention(db.queries.ReleaseLeadStart(ctx, dbgen.ReleaseLeadStartParams{ProjectID: projectID, Holder: holder, Pid: int64(pid)}))
		if !errors.Is(err, ErrBusy) {
			return err
		}
		if attempt == 3 {
			break
		}
		timer := time.NewTimer(time.Duration(attempt+1) * 100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(err, ctx.Err())
		case <-timer.C:
		}
	}
	return fmt.Errorf("release Lead start claim after retries: %w", err)
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if _, err := os.Stat(filepath.Join("/proc", strconv.Itoa(pid))); err == nil || !os.IsNotExist(err) {
		return true
	}
	// On systems without procfs, retain the time-based lease rather than
	// risking reclaiming a live process's claim.
	if _, err := os.Stat("/proc"); os.IsNotExist(err) {
		return true
	}
	return false
}

func (db *DB) MoveProject(ctx context.Context, projectID int64, newRoot, defaultBranch string) error {
	lock, err := db.projectSnapshotLock(ctx, projectID, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := db.queries.MoveProject(ctx, dbgen.MoveProjectParams{Root: newRoot, DefaultBranch: defaultBranch, LastActivityAt: time.Now().UnixMilli(), ID: projectID}); err != nil {
		return err
	}
	if err := db.persistProject(ctx, projectID, true); err != nil {
		return err
	}
	if err := lock.Close(); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM tasks WHERE project_id=? ORDER BY id`, projectID)
	if err != nil {
		return err
	}
	var taskIDs []int64
	for rows.Next() {
		var taskID int64
		if err := rows.Scan(&taskID); err != nil {
			_ = rows.Close()
			return err
		}
		taskIDs = append(taskIDs, taskID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, taskID := range taskIDs {
		if err := db.persistTask(ctx, taskID, false); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) NextTaskSeq(ctx context.Context, projectID int64) (int, error) {
	sequence, err := db.queries.NextTaskSeq(ctx, projectID)
	return int(sequence), err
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
	if err := db.queries.UpdateTaskLaunch(ctx, dbgen.UpdateTaskLaunchParams{WorktreePath: worktreePath, HerdrWorkspaceID: workspaceID, PaneID: paneID, PaneLabel: paneLabel, AgentName: agentName, UpdatedAt: time.Now().UnixMilli(), ID: taskID}); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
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
	if err := tx.Commit(); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) UpdateTaskMerge(ctx context.Context, taskID int64, prURL, mergedRef string) error {
	if err := db.queries.UpdateTaskMerge(ctx, dbgen.UpdateTaskMergeParams{PrUrl: prURL, MergedRef: mergedRef, UpdatedAt: time.Now().UnixMilli(), ID: taskID}); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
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
	return db.PersistTask(ctx, taskID)
}

func (db *DB) AddSignal(ctx context.Context, taskID int64, verb, note string, data any) (int64, error) {
	dataJSON := "{}"
	if data != nil {
		encoded, err := json.Marshal(data)
		if err != nil {
			return 0, err
		}
		dataJSON = string(encoded)
	}
	result, err := db.queries.InsertSignal(ctx, dbgen.InsertSignalParams{TaskID: taskID, Verb: verb, Note: note, DataJson: dataJSON, At: time.Now().UnixMilli()})
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// Declaration is a Worker's done, ask or fail. ReportReview binds a Review
// Task's verdict to the Report it read.
type Declaration struct {
	Verb         string
	Note         string
	Summary      string
	Data         map[string]any
	Verdict      *ReviewVerdictInput
	ReportReview *ReportReviewInput
}

// Declare records a Worker declaration and its Lead inbox row in one
// transaction. Nothing about the Task refuses it.
func (db *DB) Declare(ctx context.Context, task Task, d Declaration) (int64, error) {
	kind := map[string]string{"done": "task_done", "ask": "task_question", "fail": "task_failed"}[d.Verb]
	if kind == "" {
		return 0, fmt.Errorf("unknown declaration %q", d.Verb)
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
	result, err := tx.ExecContext(ctx, `INSERT INTO signals(task_id,verb,note,data_json,at) VALUES(?,?,?,?,?)`, task.ID, d.Verb, d.Note, string(encoded), now)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if d.Verdict != nil {
		if err := recordReviewVerdictTx(ctx, tx, task.ID, id, *d.Verdict); err != nil {
			return 0, err
		}
	}
	if d.ReportReview != nil {
		if _, err := recordReportReviewTx(ctx, tx, d.ReportReview.ReportTaskID, task.ID, d.ReportReview.ReportDigest, d.ReportReview.Verdict); err != nil {
			return 0, err
		}
	}
	pr, _ := d.Data["pr_url"].(string)
	head, _ := d.Data["gated_head"].(string)
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET updated_at=?, pr_url=COALESCE(NULLIF(?,''),pr_url), gated_sha=COALESCE(NULLIF(?,''),gated_sha) WHERE id=?`, now, pr, head, task.ID); err != nil {
		return 0, err
	}
	summary := d.Summary
	if summary == "" {
		summary = d.Note
	}
	if d.Verb == "ask" {
		question, err := raiseDecisionTx(ctx, tx, DecisionRequest{ProjectID: task.ProjectID, TaskID: task.ID, Origin: fmt.Sprintf("signal:%d", id), Kind: "question", Question: d.Note})
		if err != nil {
			return 0, err
		}
		summary += fmt.Sprintf(" (Decision #%d)", question.ID)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO notices(project_id,task_id,kind,summary,data_json,created_at) VALUES(?,?,?,?,?,?)`, task.ProjectID, task.ID, kind, summary, string(encoded), now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if err := db.PersistTask(ctx, task.ID); err != nil {
		log.Printf("posse: %s committed for Task %d, but recovery snapshot refresh failed: %v", d.Verb, task.ID, err)
	}
	if d.ReportReview != nil {
		if err := db.PersistTask(ctx, d.ReportReview.ReportTaskID); err != nil {
			log.Printf("posse: Report review committed for Task %d, but recovery snapshot refresh failed: %v", d.ReportReview.ReportTaskID, err)
		}
	}
	return id, nil
}

func (db *DB) TaskSignals(ctx context.Context, taskID int64, limit int) ([]Signal, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := db.queries.TaskSignals(ctx, dbgen.TaskSignalsParams{TaskID: taskID, Limit: int64(limit)})
	if err != nil {
		return nil, err
	}
	signals := make([]Signal, 0, len(rows))
	for _, row := range rows {
		signals = append(signals, Signal{ID: row.ID, TaskID: row.TaskID, Verb: row.Verb, Note: row.Note, DataJSON: row.DataJson, At: row.At})
	}
	return signals, nil
}

func (db *DB) TaskMessagesAfter(ctx context.Context, taskID int64, createdAt int64, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 33
	}
	rows, err := db.QueryContext(ctx, `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle
FROM messages WHERE task_id=? AND status='delivered' AND created_at>=? ORDER BY created_at DESC, id DESC LIMIT ?`, taskID, createdAt, limit)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for left, right := 0, len(messages)-1; left < right; left, right = left+1, right-1 {
		messages[left], messages[right] = messages[right], messages[left]
	}
	return messages, nil
}

func (db *DB) UnfinishedTaskMessages(ctx context.Context, taskID int64) ([]Message, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle
FROM messages WHERE task_id=? AND status='delivered'
  AND delivered_at > COALESCE((SELECT MAX(at) FROM signals WHERE task_id=? AND verb IN ('done','ask','fail')), 0)
  AND id NOT IN (
    SELECT json_extract(item.value, '$.message_id') FROM notices, json_each(notices.data_json, '$.messages') AS item
    WHERE notices.task_id=? AND notices.kind='instruction_aborted')
ORDER BY delivered_at, id`, taskID, taskID, taskID)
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

const pendingInstructionStatuses = `'queued','claimed','interrupting'`

func hasPendingTaskInstructions(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, taskID int64) (bool, error) {
	var pending bool
	err := queryer.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages WHERE task_id=? AND status IN (`+pendingInstructionStatuses+`))`, taskID).Scan(&pending)
	return pending, err
}

func (db *DB) HasPendingTaskInstructions(ctx context.Context, taskID int64) (bool, error) {
	return hasPendingTaskInstructions(ctx, db.DB, taskID)
}

func (db *DB) PendingTaskInstructions(ctx context.Context, taskID int64) ([]Message, error) {
	return db.pendingTaskInstructions(ctx, taskID, "")
}

func (db *DB) HasPendingReleaseBlockingInstructions(ctx context.Context, taskID int64) (bool, error) {
	var pending bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE m.task_id=? AND m.status IN (`+pendingInstructionStatuses+`)
AND (m.status IN ('claimed','interrupting') OR NOT EXISTS (SELECT 1 FROM validation_fix_rounds r WHERE r.message_id=m.id)))`, taskID).Scan(&pending)
	return pending, err
}

func (db *DB) PendingReleaseBlockingInstructions(ctx context.Context, taskID int64) ([]Message, error) {
	return db.pendingTaskInstructions(ctx, taskID, `AND (m.status IN ('claimed','interrupting') OR NOT EXISTS (SELECT 1 FROM validation_fix_rounds r WHERE r.message_id=m.id))`)
}

func (db *DB) pendingTaskInstructions(ctx context.Context, taskID int64, extraWhere string) ([]Message, error) {
	rows, err := db.QueryContext(ctx, `SELECT m.id, m.task_id, m.body, m.created_at, COALESCE(m.delivered_at, 0), m.status, m.wait_for_idle
FROM messages m WHERE m.task_id=? AND m.status IN (`+pendingInstructionStatuses+`) `+extraWhere+` ORDER BY m.created_at, m.id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		var message Message
		if err := rows.Scan(&message.ID, &message.TaskID, &message.Body, &message.CreatedAt, &message.DeliveredAt, &message.Status, &message.WaitForIdle); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func (db *DB) UndeliveredTaskMessages(ctx context.Context, taskID int64) ([]Message, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, task_id, body, created_at, COALESCE(delivered_at, 0), status, wait_for_idle
FROM messages WHERE task_id=? AND status IN ('queued', 'claimed', 'interrupting', 'undeliverable', 'withdrawn') ORDER BY created_at, id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		var message Message
		if err := rows.Scan(&message.ID, &message.TaskID, &message.Body, &message.CreatedAt, &message.DeliveredAt, &message.Status, &message.WaitForIdle); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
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
	rows, err := db.QueryContext(ctx, `SELECT m.id, m.task_id, m.body, m.created_at, COALESCE(m.delivered_at, 0), m.status, m.wait_for_idle
FROM messages m JOIN tasks t ON t.id=m.task_id
WHERE t.project_id=? AND t.id=? AND m.status='submitting'
  AND ((m.claimed_at>0 AND m.claimed_at<=?) OR EXISTS (
    SELECT 1 FROM notices n WHERE n.project_id=t.project_id AND n.task_id=t.id
      AND n.kind='message_delivery_uncertain' AND json_extract(n.data_json, '$.message_id')=m.id
  ))
ORDER BY m.claimed_at, m.id`, projectID, taskID, before)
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
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return messages, nil
}

// MessageDeliveryUncertain reports whether a submitting message has no live
// owner left to confirm it: its delivery lease expired, or its owner raised a
// message_delivery_uncertain Notice. A submitting message with a live lease is
// still being delivered by another command or the Project watch.
func (db *DB) MessageDeliveryUncertain(ctx context.Context, messageID, activeBefore int64) (bool, error) {
	var uncertain bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND m.status='submitting' AND (m.claimed_at<=? OR EXISTS (
	SELECT 1 FROM notices n WHERE n.task_id=m.task_id AND n.kind='message_delivery_uncertain' AND json_extract(n.data_json, '$.message_id')=m.id
)))`, messageID, activeBefore).Scan(&uncertain)
	return uncertain, err
}

func (db *DB) CreateMessageDeliveryUncertainNotice(ctx context.Context, projectID, taskID, messageID int64, summary, body string) (bool, error) {
	data, err := json.Marshal(map[string]any{"message_id": messageID, "instruction": body})
	if err != nil {
		return false, err
	}
	result, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO notices(project_id, task_id, kind, summary, data_json, created_at)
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
	return true, db.PersistProject(ctx, projectID)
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
	if taskType == "change" {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET gated_sha='' WHERE id=? AND gated_sha<>''`, taskID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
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
	if _, err := tx.ExecContext(ctx, `UPDATE notices SET acked_at=COALESCE(acked_at,?) WHERE kind='message_delivery_uncertain' AND json_extract(data_json,'$.message_id')=?`, at, messageID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=(SELECT task_id FROM messages WHERE id=?)`, messageID).Scan(&projectID); err != nil {
		return err
	}
	return db.PersistProject(ctx, projectID)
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

func (db *DB) ReleaseExpiredDeliveryClaims(ctx context.Context, before int64) error {
	// Pre-submission delivery claims are safe to retry. An interrupted redirect
	// that never reached submission expires as withdrawn, not as a normal queue item.
	if _, err := db.ExecContext(ctx, `UPDATE messages SET status='queued',claim_token='',claimed_at=0 WHERE status='claimed' AND claimed_at>0 AND claimed_at<=?`, before); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE messages SET status='withdrawn',claim_token='',claimed_at=0 WHERE status='interrupting' AND claimed_at>0 AND claimed_at<=?`, before)
	return err
}

// AckUndeliveredNotices quietly handles undelivered Notices of one kind that
// no longer need the Lead, such as restore_needed after a restore.
func (db *DB) AckUndeliveredNotices(ctx context.Context, projectID int64, kind string, at int64) (int64, error) {
	result, err := db.ExecContext(ctx, `UPDATE notices SET acked_at=?
		WHERE project_id=? AND kind=? AND acked_at IS NULL AND claimed_at=0`, at, projectID, kind)
	if err != nil {
		return 0, err
	}
	count, err := result.RowsAffected()
	if err != nil || count == 0 {
		return count, err
	}
	return count, db.PersistProject(ctx, projectID)
}

func (db *DB) ProjectByRoot(ctx context.Context, root string) (Project, error) {
	row, err := db.queries.ProjectByRoot(ctx, root)
	return projectFromDB(row), err
}

func (db *DB) ProjectByName(ctx context.Context, name string) (Project, error) {
	row, err := db.queries.ProjectByName(ctx, name)
	return projectFromDB(row), err
}

func (db *DB) ProjectByID(ctx context.Context, id int64) (Project, error) {
	row, err := db.queries.ProjectByID(ctx, id)
	return projectFromDB(row), err
}

func (db *DB) ProjectByLeadPane(ctx context.Context, paneID string) (Project, error) {
	row, err := db.queries.ProjectByLeadPane(ctx, paneID)
	return projectFromDB(row), err
}

func (db *DB) Projects(ctx context.Context) ([]Project, error) {
	rows, err := db.queries.Projects(ctx)
	if err != nil {
		return nil, err
	}
	projects := make([]Project, 0, len(rows))
	for _, row := range rows {
		projects = append(projects, projectFromDB(row))
	}
	return projects, nil
}

func projectFromDB(row dbgen.Project) Project {
	return Project{ID: row.ID, UUID: row.ProjectUuid, Name: row.Name, Root: row.Root, DefaultBranch: row.DefaultBranch, Kind: row.Kind, HerdrWorkspaceID: row.HerdrWorkspaceID, LeadPaneID: row.LeadPaneID, LeadLabel: row.LeadLabel, LeadLaunches: int(row.LeadLaunches), LeadAbsentSince: row.LeadAbsentSince, Status: row.Status, DownAt: row.DownAt, CreatedAt: row.CreatedAt, LastActivityAt: row.LastActivityAt}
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

// loadFacts reads the current declaration, refused done and pending merge of
// each active Task.
func (db *DB) loadFacts(ctx context.Context, tasks []Task) error {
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
	rows, err := db.QueryContext(ctx, `SELECT t.id, COALESCE(s.verb,''), `+mergingSQL+`,
		COALESCE((SELECT group_concat(j.value, ', ') FROM events e, json_each(e.data_json, '$.skills') j
			WHERE e.id=(SELECT MAX(id) FROM events WHERE task_id=t.id AND kind='done_refused')
			AND e.received_at > COALESCE((SELECT MAX(at) FROM signals WHERE task_id=t.id AND verb IN ('done','ask','fail')),0)
			AND e.received_at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)),'')
		FROM tasks t LEFT JOIN signals s ON s.id=(SELECT id FROM signals WHERE task_id=t.id AND verb IN ('done','ask','fail') ORDER BY id DESC LIMIT 1)
			AND s.at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)
			AND s.at > COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=t.id),0)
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

const currentDeclarationSQL = `COALESCE((SELECT s.verb FROM signals s WHERE s.id=(SELECT MAX(id) FROM signals WHERE task_id=t.id AND verb IN ('done','ask','fail'))
	AND s.at > COALESCE((SELECT MAX(created_at) FROM actions WHERE task_id=t.id AND kind IN ('launch','relaunch')),0)
	AND s.at > COALESCE((SELECT MAX(delivered_at) FROM messages WHERE task_id=t.id),0)),'')`

const currentDoneSQL = currentDeclarationSQL + `='done'`

const mergingSQL = `EXISTS(SELECT 1 FROM actions WHERE task_id=t.id AND state='pending' AND kind='merge') OR (t.gated_sha<>'' OR EXISTS(SELECT 1 FROM task_repos r WHERE r.task_id=t.id AND r.state IN ('gated','merging')) AND NOT EXISTS(SELECT 1 FROM task_repos r WHERE r.task_id=t.id AND r.state='open')) AND ` + currentDoneSQL

func (t Task) Done() bool { return t.Declared == "done" }

func (t Task) Merged() bool { return t.MergedRef != "" || t.CloseReason == ClosedMerged }

func (db *DB) Tasks(ctx context.Context, projectID int64, includeFinished bool) ([]Task, error) {
	var rows []dbgen.Task
	var err error
	if includeFinished {
		rows, err = db.queries.AllTasks(ctx, projectID)
	} else {
		rows, err = db.queries.Tasks(ctx, projectID)
	}
	if err != nil {
		return nil, err
	}
	tasks := make([]Task, 0, len(rows))
	for _, row := range rows {
		tasks = append(tasks, db.taskFromDB(row))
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
		task := Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), State: State(row.State), Profile: row.Profile, DispatchRule: row.DispatchRule, PaneID: row.PaneID, PaneLabel: row.PaneLabel, PlanRevision: int(row.PlanRevision)}
		db.attachPlanLoader(&task, row.HasAdmittedPlan)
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
		tasks = append(tasks, Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), Title: row.Title, State: State(row.State), MergeMode: row.MergeMode, PRURL: row.PrUrl})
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
	return db.PersistTask(ctx, taskID)
}

func (db *DB) ProjectNeedsPass(ctx context.Context, projectID int64) (bool, error) {
	var needed bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks INDEXED BY tasks_project_state_idx
		WHERE project_id = ? AND state <> 'closed')
		OR EXISTS(SELECT 1 FROM notices WHERE project_id = ? AND delivered_at IS NULL AND acked_at IS NULL)`, projectID, projectID).Scan(&needed)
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
		Title: row.Title, PRTitle: row.PrTitle, ShortName: row.ShortName, State: State(row.State), Profile: row.Profile, DispatchRule: row.DispatchRule,
		MergeMode: row.MergeMode, AutonomyReview: row.AutonomyReview, AutonomyMerge: row.AutonomyMerge, Branch: row.Branch, BaseRef: row.BaseRef,
		TargetBranch: row.TargetBranch, WorktreePath: row.WorktreePath, SandboxID: nullableInt64(row.SandboxID), Launches: int(row.Launches), GatedSHA: row.GatedSha,
		HerdrWorkspaceID: row.HerdrWorkspaceID, PaneID: row.PaneID, PaneLabel: row.PaneLabel, AgentName: row.AgentName, AgentSession: row.AgentSession,
		AgentSessionKind: row.AgentSessionKind, AgentAbsentSince: row.AgentAbsentSince, IdleSince: row.IdleSince, AgentStatus: row.AgentStatus,
		AgentStatusSince: row.AgentStatusSince, AgentServerStartedAt: row.AgentServerStartedAt, PRURL: row.PrUrl, MergedRef: row.MergedRef,
		LastOutputHash: row.LastOutputHash, LastWorktreeHash: row.LastWorktreeHash, LastProgressAt: row.LastProgressAt,
		CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt, PlanRevision: int(row.PlanRevision), ReportKind: row.ReportKind, ReportDigest: row.ReportDigest,
		ReportManifestJSON: row.ReportManifestJson, ContainmentMode: row.ContainmentMode, ContainmentPath: row.ContainmentPath,
		ContainmentMarker: row.ContainmentMarker, PaneShellIdentity: row.PaneShellIdentity,
	}
	db.attachPlanLoader(&task, row.HasAdmittedPlan)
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
	sandboxID := int64(0)
	if row.SandboxID.Valid {
		sandboxID = row.SandboxID.Int64
	}
	task := Task{ID: row.ID, ProjectID: row.ProjectID, Seq: int(row.Seq), Type: row.Type, ReviewsTaskID: reviewsTaskID,
		Title: row.Title, PRTitle: row.PrTitle, ShortName: row.ShortName, State: State(row.State), CloseReason: row.CloseReason, Profile: row.Profile, DispatchRule: row.DispatchRule, PlanJSON: row.PlanJson, PlanRevision: int(row.PlanRevision),
		MergeMode: row.MergeMode, AutonomyReview: row.AutonomyReview, AutonomyMerge: row.AutonomyMerge,
		Branch: row.Branch, BaseRef: row.BaseRef, TargetBranch: row.TargetBranch, WorktreePath: row.WorktreePath, SandboxID: sandboxID, Launches: int(row.Launches), GatedSHA: row.GatedSha,
		HerdrWorkspaceID: row.HerdrWorkspaceID, PaneID: row.PaneID, PaneLabel: row.PaneLabel,
		AgentName: row.AgentName, AgentSession: row.AgentSession, AgentSessionKind: row.AgentSessionKind, AgentAbsentSince: row.AgentAbsentSince, IdleSince: row.IdleSince, AgentStatus: row.AgentStatus, AgentStatusSince: row.AgentStatusSince, AgentServerStartedAt: row.AgentServerStartedAt,
		PRURL: row.PrUrl, MergedRef: row.MergedRef, LastOutputHash: row.LastOutputHash,
		LastWorktreeHash: row.LastWorktreeHash, LastProgressAt: row.LastProgressAt, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt,
		ReportKind: row.ReportKind, ReportDigest: row.ReportDigest, ReportManifestJSON: row.ReportManifestJson,
		ContainmentMode: row.ContainmentMode, ContainmentPath: row.ContainmentPath, ContainmentMarker: row.ContainmentMarker,
		PaneShellIdentity: row.PaneShellIdentity, QueuePriority: row.QueuePriority}
	db.attachPlanLoader(&task, false)
	return task
}

func (db *DB) attachPlanLoader(task *Task, hasPlan bool) {
	if task.PlanJSON == "" && task.PlanRevision < 1 && !hasPlan {
		return
	}
	if task.PlanJSON != "" {
		task.planJSONFingerprint = sha256.Sum256([]byte(task.PlanJSON))
		task.planJSONFingerprintValid = true
	}
	task.planLoader = func(data string, revision int) (*taskplan.Plan, error) {
		return db.loadAdmittedPlan(task.ID, data, revision)
	}
}

func (db *DB) UpdateTaskPaneShellIdentity(ctx context.Context, taskID int64, identity string) error {
	if identity == "" {
		return fmt.Errorf("Task pane shell identity cannot be empty")
	}
	if err := db.queries.SetTaskPaneShellIdentity(ctx, dbgen.SetTaskPaneShellIdentityParams{PaneShellIdentity: identity, UpdatedAt: time.Now().UnixMilli(), ID: taskID}); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
}

func (db *DB) UpdateTaskContainment(ctx context.Context, taskID int64, mode, path, marker string) error {
	if mode != "" && mode != "cgroup" && mode != "marker" {
		return fmt.Errorf("invalid Task containment mode %q", mode)
	}
	if marker == "" {
		return fmt.Errorf("Task containment requires a process marker")
	}
	if err := db.queries.SetTaskContainment(ctx, dbgen.SetTaskContainmentParams{ContainmentMode: mode, ContainmentPath: path, ContainmentMarker: marker, UpdatedAt: time.Now().UnixMilli(), ID: taskID}); err != nil {
		return err
	}
	return db.PersistTask(ctx, taskID)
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
	IdleSince            int64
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
		AgentAbsentSince: task.AgentAbsentSince, IdleSince: task.IdleSince, AgentServerStartedAt: task.AgentServerStartedAt,
		AgentStatus: task.AgentStatus, AgentStatusSince: task.AgentStatusSince,
	}
}

// ObservedState reports whether reconcile records an agent observation for a
// Task in this state.
func ObservedState(state State) bool {
	return state == StateActive
}

func (db *DB) UpdateTaskObservation(ctx context.Context, taskID int64, observation TaskObservation) error {
	ctx, cancel := context.WithTimeout(ctx, ObservationWriteBudget)
	defer cancel()
	unchanged, err := db.taskObservationMatches(ctx, taskID, observation)
	if err != nil {
		return fmt.Errorf("check Task observation: %w", err)
	}
	if unchanged {
		// A prior database update may have committed before its snapshot write failed.
		return db.persistTaskRow(ctx, taskID)
	}
	if err := db.writeTaskObservation(ctx, taskID, observation, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("write Task observation: %w", err)
	}
	return db.persistTaskRow(ctx, taskID)
}

// persistTaskRow refreshes only the Task snapshot after a write confined to
// the Task row. The Project snapshot holds no Task rows, and rebuilding it
// reads every open Notice, so per-Task observation writes leave it to
// PersistProject callers.
func (db *DB) persistTaskRow(ctx context.Context, taskID int64) error {
	return db.persistTask(ctx, taskID, false)
}

func (db *DB) writeTaskObservation(ctx context.Context, taskID int64, o TaskObservation, updatedAt int64) error {
	params := dbgen.UpdateTaskObservationParams{
		PaneID: o.PaneID, HerdrWorkspaceID: o.WorkspaceID, AgentSession: o.AgentSession, AgentSessionKind: o.AgentSessionKind,
		AgentAbsentSince: o.AgentAbsentSince, AgentServerStartedAt: o.AgentServerStartedAt, IdleSince: o.IdleSince,
		AgentStatus: o.AgentStatus, AgentStatusSince: o.AgentStatusSince,
		UpdatedAt: updatedAt, ID: taskID,
		PaneID_2: o.PaneID, HerdrWorkspaceID_2: o.WorkspaceID, AgentSession_2: o.AgentSession, AgentSessionKind_2: o.AgentSessionKind,
		AgentAbsentSince_2: o.AgentAbsentSince, AgentServerStartedAt_2: o.AgentServerStartedAt, IdleSince_2: o.IdleSince,
		AgentStatus_2: o.AgentStatus, AgentStatusSince_2: o.AgentStatusSince,
	}
	return db.withBusyTimeout(ctx, reconcileWriteBusyTimeoutMillis, func(conn *sql.Conn) error {
		return dbgen.New(conn).UpdateTaskObservation(ctx, params)
	})
}

func (db *DB) taskObservationMatches(ctx context.Context, taskID int64, observation TaskObservation) (bool, error) {
	var current TaskObservation
	err := db.QueryRowContext(ctx, `SELECT pane_id, herdr_workspace_id, agent_session, agent_session_kind, agent_absent_since, idle_since, agent_server_started_at, agent_status, agent_status_since FROM tasks WHERE id=?`, taskID).Scan(
		&current.PaneID, &current.WorkspaceID, &current.AgentSession, &current.AgentSessionKind, &current.AgentAbsentSince, &current.IdleSince, &current.AgentServerStartedAt, &current.AgentStatus, &current.AgentStatusSince)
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
	if err := db.writeProjectObservation(ctx, project, paneID, workspaceID, absentSince); err != nil {
		return err
	}
	return db.PersistProject(ctx, project.ID)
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
	return db.PersistProject(ctx, projectID)
}

func (db *DB) ParkProjectIfIdle(ctx context.Context, project Project, now time.Time, grace time.Duration) (bool, error) {
	cutoff := now.Add(-grace).UnixMilli()
	result, err := db.ExecContext(ctx, `UPDATE projects SET status='parked'
		WHERE id=? AND status<>'parked' AND down_at=0 AND lead_pane_id=? AND lead_absent_since=? AND lead_absent_since>0 AND lead_absent_since<=?
		AND NOT EXISTS (SELECT 1 FROM tasks t WHERE t.project_id=projects.id AND (t.state='active' AND t.landed_ref='' AND `+currentDeclarationSQL+`='' OR t.agent_status='working'))`,
		project.ID, project.LeadPaneID, project.LeadAbsentSince, cutoff)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return false, err
	}
	if err := db.PersistProject(ctx, project.ID); err != nil {
		return false, err
	}
	return true, nil
}

func (db *DB) UpdateProgress(ctx context.Context, taskID int64, worktreeHash string, at int64) error {
	if err := db.queries.UpdateProgress(ctx, dbgen.UpdateProgressParams{LastWorktreeHash: worktreeHash, LastProgressAt: at, UpdatedAt: at, ID: taskID}); err != nil {
		return err
	}
	return db.persistTaskRow(ctx, taskID)
}

func (db *DB) ResetProgress(ctx context.Context, taskID int64) error {
	if err := db.queries.ResetProgress(ctx, dbgen.ResetProgressParams{UpdatedAt: time.Now().UnixMilli(), ID: taskID}); err != nil {
		return err
	}
	return db.persistTaskRow(ctx, taskID)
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
	if notice.DataJSON == "" {
		notice.DataJSON = "{}"
	}
	createdAt := notice.CreatedAt
	if createdAt == 0 {
		createdAt = time.Now().UnixMilli()
	}
	var nullableTaskID sql.NullInt64
	if notice.TaskID != 0 {
		nullableTaskID = sql.NullInt64{Int64: notice.TaskID, Valid: true}
	}
	result, err := db.queries.InsertNotice(ctx, dbgen.InsertNoticeParams{ProjectID: notice.ProjectID, TaskID: nullableTaskID, Kind: notice.Kind, Summary: notice.Summary, DataJson: notice.DataJSON, CreatedAt: createdAt})
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, err
	}
	if err := db.PersistProject(ctx, notice.ProjectID); err != nil {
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
	createdAt := notice.CreatedAt
	if createdAt == 0 {
		createdAt = time.Now().UnixMilli()
	}
	result, err := db.ExecContext(ctx, `INSERT INTO notices(project_id,kind,summary,data_json,created_at) SELECT ?,?,?,?,? WHERE NOT EXISTS (SELECT 1 FROM notices WHERE project_id=? AND kind=? AND acked_at IS NULL)`, notice.ProjectID, notice.Kind, notice.Summary, notice.DataJSON, createdAt, notice.ProjectID, notice.Kind)
	if err != nil {
		return false, err
	}
	changed, err := result.RowsAffected()
	if err != nil || changed == 0 {
		return false, err
	}
	return true, db.PersistProject(ctx, notice.ProjectID)
}

func IsNotFound(err error) bool { return errors.Is(err, sql.ErrNoRows) }

// ErrProjectNotEmpty reports a Project that still has Tasks or Sandboxes.
var ErrProjectNotEmpty = errors.New("project has Tasks or Sandboxes")

// ProjectContents counts a Project's Tasks (of any state) and Sandboxes.
func (db *DB) ProjectContents(ctx context.Context, projectID int64) (tasks, sandboxes int, err error) {
	err = db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM tasks WHERE project_id=?), (SELECT COUNT(*) FROM mounts WHERE project_id=?)`, projectID, projectID).Scan(&tasks, &sandboxes)
	return tasks, sandboxes, err
}

// DeleteEmptyProject removes a Project that never had a Task or a Sandbox, with
// its Project-level rows, in one transaction. A Project with either is refused
// with ErrProjectNotEmpty, so no Task history or worktree is ever dropped.
func (db *DB) DeleteEmptyProject(ctx context.Context, projectID int64) error {
	var projectName string
	if err := db.QueryRowContext(ctx, `SELECT name FROM projects WHERE id=?`, projectID).Scan(&projectName); err != nil {
		return err
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var tasks, sandboxes int
	if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM tasks WHERE project_id=?), (SELECT COUNT(*) FROM mounts WHERE project_id=?)`, projectID, projectID).Scan(&tasks, &sandboxes); err != nil {
		return err
	}
	if tasks != 0 || sandboxes != 0 {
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
	if err := os.Remove(db.ProjectSnapshotPath(projectName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
