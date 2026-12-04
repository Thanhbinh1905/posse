package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	dbgen "github.com/thanhbinh1905/posse/internal/store/sqlc"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func (db *DB) approvalSnapshots(ctx context.Context, taskID int64) ([]ApprovalSnapshot, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,task_id,action,user_quote,branch_sha,at,actor,grant_source,config_approval_id,observed_config FROM approvals WHERE task_id=? ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var approvals []ApprovalSnapshot
	for rows.Next() {
		var approval ApprovalSnapshot
		var actor, grantSource, observedConfig sql.NullString
		var configApprovalID sql.NullInt64
		if err := rows.Scan(&approval.ID, &approval.TaskID, &approval.Action, &approval.UserQuote, &approval.BranchSHA, &approval.At, &actor, &grantSource, &configApprovalID, &observedConfig); err != nil {
			return nil, err
		}
		if actor.Valid {
			approval.Actor = actor.String
		}
		if grantSource.Valid {
			approval.GrantSource = grantSource.String
		}
		if configApprovalID.Valid {
			approval.ConfigApprovalID = configApprovalID.Int64
		}
		if observedConfig.Valid {
			approval.ObservedConfig = observedConfig.String
		}
		approvals = append(approvals, approval)
	}
	return approvals, rows.Err()
}

type ApprovalSnapshot struct {
	ID               int64  `toml:"id"`
	TaskID           int64  `toml:"task_id"`
	Action           string `toml:"action"`
	UserQuote        string `toml:"user_quote"`
	BranchSHA        string `toml:"branch_sha"`
	At               int64  `toml:"at"`
	Actor            string `toml:"actor,omitempty"`
	GrantSource      string `toml:"grant_source,omitempty"`
	ConfigApprovalID int64  `toml:"config_approval_id,omitempty"`
	ObservedConfig   string `toml:"observed_config,omitempty"`
}

type TaskSnapshot struct {
	Version          int     `toml:"version"`
	Project          Project `toml:"project"`
	Task             Task    `toml:"task"`
	WorkerTurnToken  string  `toml:"worker_turn_token,omitempty"`
	DependencyTaskID int64   `toml:"dependency_task_id,omitempty"`
	// LaunchIdentities retain the configured author and reviewer identity for
	// every recorded Task launch. Missing numbers are left missing so rebuilds
	// can report legacy or interrupted history as unknown rather than infer it.
	LaunchIdentities          []TaskLaunchIdentity `toml:"launch_identities,omitempty"`
	BranchAuthors             []BranchAuthorClaim  `toml:"branch_authors,omitempty"`
	TaskAdoptions             []TaskAdoption       `toml:"task_adoptions,omitempty"`
	Approvals                 []ApprovalSnapshot   `toml:"approvals,omitempty"`
	InvalidatedReviewVerdicts []int64              `toml:"invalidated_review_verdicts,omitempty"`
	ReportReviews             []ReportReview       `toml:"report_reviews,omitempty"`
	ReportAcceptance          *ReportAcceptance    `toml:"report_acceptance,omitempty"`
	PRBodyMarkers             []PRBodyMarker       `toml:"pr_body_markers,omitempty"`
	PRWatchFailures           []PRTaskWatchFailure `toml:"pr_watch_failures,omitempty"`
	// Deliveries and their steward operations keep forge-effect history, so
	// rerun limits and unknown outcomes survive a rebuild.
	Deliveries         []Delivery          `toml:"deliveries,omitempty"`
	DeliveryOperations []DeliveryOperation `toml:"delivery_operations,omitempty"`
	// Members and TaskRepos are set for a workspace Project only.
	Members           []ProjectRepo                `toml:"members,omitempty"`
	TaskRepos         []TaskRepo                   `toml:"task_repos,omitempty"`
	TargetChanges     []TaskTargetChange           `toml:"target_changes,omitempty"`
	PlanRevisions     []string                     `toml:"plan_revisions,omitempty"`
	BudgetUsage       []BudgetUsageRecord          `toml:"budget_usage,omitempty"`
	BudgetCrossings   []BudgetCrossing             `toml:"budget_crossings,omitempty"`
	LaunchUsage       []TaskLaunchUsage            `toml:"launch_usage,omitempty"`
	ReviewRequests    []GreenhouseReviewRequest    `toml:"greenhouse_review_requests,omitempty"`
	ReviewRetryEpochs []GreenhouseReviewRetryEpoch `toml:"greenhouse_review_retry_epochs,omitempty"`
	ReviewUsage       []TaskReviewUsage            `toml:"review_usage,omitempty"`
	// ReviewTargets and ReviewVerdict are set for a Review Task only.
	ReviewTargets []ReviewTarget `toml:"review_targets,omitempty"`
	ReviewVerdict *ReviewVerdict `toml:"review_verdict,omitempty"`
	// ReviewReceipts are the no-mistakes receipts that qualified a Change Task
	// before no-mistakes was removed; they are kept as history.
	ReviewReceipts           []ReviewReceipt           `toml:"review_receipts,omitempty"`
	ProviderFindingPatterns  []ProviderFindingPattern  `toml:"provider_finding_patterns,omitempty"`
	ProviderFindings         []ProviderFindingRecord   `toml:"provider_findings,omitempty"`
	ProviderFindingEvents    []ProviderFindingEvent    `toml:"provider_finding_events,omitempty"`
	FixRoundProviderFindings []FixRoundProviderFinding `toml:"fix_round_provider_findings,omitempty"`
	ReviewRounds             []ReviewRound             `toml:"review_rounds,omitempty"`
	ReviewPatterns           []ReviewPattern           `toml:"review_patterns,omitempty"`
	ReviewFindings           []ReviewFinding           `toml:"review_findings,omitempty"`
	ReviewFindingEvents      []ReviewFindingEvent      `toml:"review_finding_events,omitempty"`
	ReviewCarries            []ReviewCarry             `toml:"review_carries,omitempty"`
	ReviewCapGrant           *ReviewCapGrant           `toml:"review_cap_grant,omitempty"`
	ReviewDispositions       []ReviewDisposition       `toml:"review_dispositions,omitempty"`
	ValidationFixRounds      []ValidationFixRound      `toml:"validation_fix_rounds,omitempty"`
	ValidationCandidates     []ValidationCandidate     `toml:"validation_candidates,omitempty"`
	ValidationStages         []ValidationStageResult   `toml:"validation_stages,omitempty"`
}

type projectSnapshot struct {
	Version int `toml:"version"`
	// StateDigest covers everything except the capture time. It precedes every
	// table, so an unchanged check reads only the header of a large snapshot.
	StateDigest string               `toml:"state_digest,omitempty"`
	Project     Project              `toml:"project"`
	Members     []ProjectRepo        `toml:"members,omitempty"`
	State       projectStateSnapshot `toml:"state"`
}

type ConfigApprovalSnapshot struct {
	ID        int64  `toml:"id"`
	ProjectID int64  `toml:"project_id"`
	Key       string `toml:"key"`
	Action    string `toml:"action"`
	Value     string `toml:"value,omitempty"`
	UserQuote string `toml:"user_quote"`
	At        int64  `toml:"at"`
}

type projectStateSnapshot struct {
	CapturedAt           int64                    `toml:"captured_at"`
	ConfigApprovals      []ConfigApprovalSnapshot `toml:"config_approvals,omitempty"`
	Sandboxes            []sandboxSnapshot        `toml:"mounts,omitempty"`
	ResourceLeases       []resourceLeaseSnapshot  `toml:"resource_leases,omitempty"`
	Decisions            []decisionSnapshot       `toml:"decisions,omitempty"`
	Notices              []noticeSnapshot         `toml:"notices,omitempty"`
	DecisionNoticeCursor int64                    `toml:"decision_notice_cursor"`
	// HistoryRevision changes with every write to the Project's Notices or
	// Decisions (migration 00069). The digest covers it instead of that
	// history, which can hold thousands of open Notices. Zero means unknown.
	HistoryRevision int64 `toml:"-"`
}

// Project snapshots are recovery input, not an unbounded audit log. Keep all
// actionable records and a bounded tail of historical records so a busy
// Project does not spend every persistence pass encoding its entire history.
const projectSnapshotHistoryLimit = 128

type sandboxSnapshot struct {
	ID         int64  `toml:"id"`
	ProjectID  int64  `toml:"project_id"`
	Number     int    `toml:"number"`
	Path       string `toml:"path"`
	State      string `toml:"state"`
	TaskID     int64  `toml:"task_id"`
	AcquiredAt int64  `toml:"acquired_at"`
	ReleasedAt int64  `toml:"released_at"`
}

type resourceLeaseSnapshot struct {
	ID             int64  `toml:"id"`
	ResourceType   string `toml:"resource_type"`
	ScopeRoot      string `toml:"scope_root"`
	ScopePath      string `toml:"scope_path"`
	OwnerProjectID int64  `toml:"owner_project_id"`
	OwnerTaskID    int64  `toml:"owner_task_id"`
	Owner          string `toml:"owner"`
	SourceKey      string `toml:"source_key"`
	CustodyToken   string `toml:"custody_token"`
	IntentID       int64  `toml:"intent_id"`
	SandboxID      int64  `toml:"mount_id"`
	OwnerPID       int    `toml:"owner_pid"`
	OwnerBootID    string `toml:"owner_boot_id"`
	OwnerStartTime string `toml:"owner_start_time"`
	Custody        string `toml:"custody"`
	AcquiredAt     int64  `toml:"acquired_at"`
}

func resourceLeaseSnapshotFromLease(lease ResourceLease) resourceLeaseSnapshot {
	return resourceLeaseSnapshot(lease)
}

type decisionSnapshot struct {
	ID             int64    `toml:"id"`
	ProjectID      int64    `toml:"project_id"`
	TaskID         int64    `toml:"task_id"`
	Origin         string   `toml:"origin"`
	Question       string   `toml:"question"`
	Options        []string `toml:"options"`
	Answer         string   `toml:"answer"`
	UserQuote      string   `toml:"user_quote"`
	AnswerActor    string   `toml:"answer_actor"`
	AnswerReason   string   `toml:"answer_reason"`
	CreatedAt      int64    `toml:"created_at"`
	AnsweredAt     int64    `toml:"answered_at"`
	Kind           string   `toml:"kind"`
	TaskLaunches   int      `toml:"task_launches"`
	ObsoleteAt     int64    `toml:"obsolete_at"`
	ObsoleteReason string   `toml:"obsolete_reason"`
	Evidence       []byte   `toml:"evidence,omitempty"`
	EvidenceDigest string   `toml:"evidence_digest,omitempty"`
}

type noticeSnapshot struct {
	ID                int64  `toml:"id"`
	ProjectID         int64  `toml:"project_id"`
	TaskID            int64  `toml:"task_id"`
	Kind              string `toml:"kind"`
	Summary           string `toml:"summary"`
	DataJSON          string `toml:"data_json"`
	CreatedAt         int64  `toml:"created_at"`
	DeliveredAt       int64  `toml:"delivered_at"`
	AckedAt           int64  `toml:"acked_at"`
	CommandNotifiedAt int64  `toml:"command_notified_at"`
}

func sameProjectIdentity(a, b Project) bool {
	if a.UUID != "" && b.UUID != "" {
		return a.UUID == b.UUID
	}
	if a.Name != b.Name {
		return false
	}
	if filepath.Clean(a.Root) == filepath.Clean(b.Root) {
		return true
	}
	return a.CreatedAt != 0 && a.CreatedAt == b.CreatedAt
}

func projectIdentityKey(project Project) string {
	if project.UUID != "" {
		return "uuid\x00" + project.UUID
	}
	if project.CreatedAt != 0 {
		return fmt.Sprintf("legacy\x00%s\x00%d", project.Name, project.CreatedAt)
	}
	return "legacy\x00" + project.Name + "\x00" + filepath.Clean(project.Root)
}

func projectIdentityConflict(a, b Project) error {
	return fmt.Errorf("Project identity conflict: ID %d has conflicting snapshots %q at %q (UUID %q) and %q at %q (UUID %q)",
		a.ID, a.Name, a.Root, a.UUID, b.Name, b.Root, b.UUID)
}

func databaseProjectIdentityConflict(snapshot, current Project) error {
	return fmt.Errorf("Project identity conflict: snapshot Project %q at %q (ID %d, UUID %q) conflicts with current database Project %q at %q (ID %d, UUID %q)",
		snapshot.Name, snapshot.Root, snapshot.ID, snapshot.UUID, current.Name, current.Root, current.ID, current.UUID)
}

func IsCorruptDatabaseFile(path string) bool {
	databaseURL := (&url.URL{Scheme: "file", Path: path}).String()
	database, err := sql.Open("sqlite", databaseURL+"?mode=ro&_pragma=busy_timeout(100)")
	if err != nil {
		return false
	}
	defer database.Close()
	var result string
	if err := database.QueryRow("PRAGMA quick_check").Scan(&result); err != nil {
		message := strings.ToLower(err.Error())
		return strings.Contains(message, "not a database") || strings.Contains(message, "malformed") || strings.Contains(message, "corrupt")
	}
	return result != "ok"
}

func IsTaskWorktreeSnapshot(home, root string) bool {
	paths, err := filepath.Glob(filepath.Join(home, "projects", "*", "tasks", "t*", "task.toml"))
	if err != nil {
		return false
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var snapshot TaskSnapshot
		if _, err := toml.Decode(string(data), &snapshot); err == nil && snapshot.Task.WorktreePath != "" && filepath.Clean(snapshot.Task.WorktreePath) == filepath.Clean(root) {
			return true
		}
	}
	return false
}

func OpenReadOnly(home string) (*DB, error) {
	if home == "" {
		return nil, fmt.Errorf("POSSE_HOME is empty")
	}
	path := filepath.Join(home, "posse.db")
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	fileURL := (&url.URL{Scheme: "file", Path: path}).String()
	database, err := sql.Open("sqlite", fileURL+"?mode=ro&_pragma=busy_timeout(100)")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	if err := database.Ping(); err != nil {
		_ = database.Close()
		return nil, err
	}
	return &DB{DB: database, Path: path, queries: dbgen.New(database)}, nil
}

func (db *DB) TaskSnapshotPath(project string, sequence int) string {
	return filepath.Join(filepath.Dir(db.Path), "projects", project, "tasks", fmt.Sprintf("t%d", sequence), "task.toml")
}

// ProjectSnapshotLockPath is the lock file that serializes a Project
// snapshot's writers and readers.
func ProjectSnapshotLockPath(databasePath string, projectID int64) string {
	return databasePath + ".project-" + strconv.FormatInt(projectID, 10) + ".snapshot.lock"
}

// TaskSnapshotLockPath is the lock file that serializes writers of one Task
// snapshot.
func TaskSnapshotLockPath(snapshotPath string) string {
	return snapshotPath + ".lock"
}

func (db *DB) ProjectSnapshotPath(project string) string {
	return filepath.Join(filepath.Dir(db.Path), "projects", project, "project.toml")
}

func (db *DB) NoticeDeliverySnapshotPath(project string) string {
	return filepath.Join(filepath.Dir(db.Path), "projects", project, "notice-delivery.toml")
}

func (db *DB) PersistTask(ctx context.Context, taskID int64) error {
	return db.persistTask(ctx, taskID, true)
}

// ConfinedHome reports whether this process runs under a Worker confinement
// policy that keeps home read-only apart from its database files.
func ConfinedHome(home string) bool {
	marker := os.Getenv(confine.MarkerEnv)
	if marker == "" || home == "" {
		return false
	}
	return resolvedPath(marker) == resolvedPath(home)
}

func resolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func (db *DB) snapshotWritesDeferred() bool {
	return ConfinedHome(filepath.Dir(db.Path))
}

func (db *DB) BeginSnapshotDeferral(ctx context.Context) error {
	db.snapshotDeferralMu.Lock()
	defer db.snapshotDeferralMu.Unlock()
	if db.snapshotDeferralLock != nil {
		return nil
	}
	lock, err := acquireSnapshotDeferralLock(ctx, db.Path+"-wal")
	if err != nil {
		return err
	}
	db.snapshotDeferralLock = lock
	return nil
}

func snapshotStaleGeneration(ctx context.Context, db *DB, query string, id int64) (int64, error) {
	var generation int64
	err := db.QueryRowContext(ctx, query, id).Scan(&generation)
	return generation, err
}

func (db *DB) clearStaleProjectSnapshot(ctx context.Context, projectID, generation int64) error {
	if generation == 0 {
		return nil
	}
	_, err := db.ExecContext(ctx, `DELETE FROM stale_project_snapshots WHERE project_id=? AND generation=?`, projectID, generation)
	return err
}

func (db *DB) markTaskSnapshotStale(ctx context.Context, taskID int64, persistProject bool) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var projectID int64
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO stale_task_snapshots(task_id) VALUES(?) ON CONFLICT(task_id) DO UPDATE SET generation=generation+1`, taskID); err != nil {
		return err
	}
	if persistProject {
		if _, err := tx.ExecContext(ctx, `INSERT INTO stale_project_snapshots(project_id) VALUES(?) ON CONFLICT(project_id) DO UPDATE SET generation=generation+1`, projectID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) markProjectSnapshotStale(ctx context.Context, projectID int64) error {
	_, err := db.ExecContext(ctx, `INSERT INTO stale_project_snapshots(project_id) VALUES(?) ON CONFLICT(project_id) DO UPDATE SET generation=generation+1`, projectID)
	return err
}

func (db *DB) persistTask(ctx context.Context, taskID int64, persistProject bool) error {
	if db.snapshotWritesDeferred() {
		return db.markTaskSnapshotStale(ctx, taskID, persistProject)
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, taskID).Scan(&projectID); err != nil {
		return err
	}
	task, err := db.TaskByID(ctx, projectID, taskID)
	if err != nil {
		return err
	}
	project, err := db.ProjectByID(ctx, projectID)
	if err != nil {
		return err
	}
	// Serialize every writer of this snapshot across processes, refresh
	// included. Capture and write happen under the lock, so a writer that
	// started before a newer revision cannot overwrite that revision's file or
	// clear its stale marker.
	path := db.TaskSnapshotPath(project.Name, task.Seq)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	lock, err := acquireStoreFileLock(ctx, TaskSnapshotLockPath(path), "Task snapshot")
	if err != nil {
		return err
	}
	defer lock.Close()
	staleGeneration, err := snapshotStaleGeneration(ctx, db, `SELECT COALESCE((SELECT generation FROM stale_task_snapshots WHERE task_id=?),0)`, taskID)
	if err != nil {
		return err
	}
	task, err = db.TaskByID(ctx, projectID, taskID)
	if err != nil {
		return err
	}
	admitted, err := task.AdmittedPlan()
	if err != nil {
		return err
	}
	identities, err := db.TaskLaunchIdentities(ctx, taskID)
	if err != nil {
		return err
	}
	adoptions, err := db.TaskAdoptions(ctx, taskID)
	if err != nil {
		return err
	}
	approvals, err := db.approvalSnapshots(ctx, taskID)
	if err != nil {
		return err
	}
	branchAuthors, err := db.BranchAuthorsForTask(ctx, taskID)
	if err != nil {
		return err
	}
	invalidatedReviewVerdicts, err := db.InvalidatedReviewVerdictsForChange(ctx, taskID)
	if err != nil {
		return err
	}
	// A launch or revision may commit while this snapshot is being captured.
	// Include only history belonging to the Task row captured above.
	if admitted != nil {
		captured := identities[:0]
		for _, identity := range identities {
			if identity.LaunchNumber <= task.Launches && identity.PlanRevision <= admitted.Revision {
				captured = append(captured, identity)
			}
		}
		identities = captured
	}
	reportReviews, err := db.ReportReviewsForTask(ctx, taskID)
	if err != nil {
		return err
	}
	reportAcceptance, err := db.ReportAcceptanceForTask(ctx, taskID)
	if err != nil {
		return err
	}
	markers, err := db.PRBodyMarkersForTask(ctx, taskID)
	if err != nil {
		return err
	}
	watchFailures, err := db.PRTaskWatchFailuresForTask(ctx, taskID)
	if err != nil {
		return err
	}
	targetChanges, err := db.TaskTargetChanges(ctx, taskID)
	if err != nil {
		return err
	}
	deliveries, err := db.TaskDeliveries(ctx, taskID)
	if err != nil {
		return err
	}
	deliveryOperations, err := db.taskDeliveryOperations(ctx, taskID)
	if err != nil {
		return err
	}
	snapshotPath := db.TaskSnapshotPath(project.Name, task.Seq)
	if data, readErr := os.ReadFile(snapshotPath); readErr == nil {
		var previous TaskSnapshot
		if _, err := toml.Decode(string(data), &previous); err != nil {
			return fmt.Errorf("decode existing Task snapshot %s: %w", snapshotPath, err)
		}
		known := make(map[string]struct{}, len(markers))
		for _, marker := range markers {
			known[marker.Repo] = struct{}{}
		}
		for _, marker := range previous.PRBodyMarkers {
			if marker.TaskID == taskID {
				if _, exists := known[marker.Repo]; !exists {
					markers = append(markers, marker)
					known[marker.Repo] = struct{}{}
				}
			}
		}
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return readErr
	}
	sort.Slice(markers, func(i, j int) bool { return markers[i].Repo < markers[j].Repo })
	plans, err := db.TaskPlanRevisions(ctx, taskID)
	if err != nil {
		return err
	}
	budgetUsage, err := db.TaskBudgetUsage(ctx, taskID)
	if err != nil {
		return err
	}
	budgetCrossings, err := db.TaskBudgetCrossings(ctx, taskID)
	if err != nil {
		return err
	}
	launchUsage, err := db.TaskLaunchUsages(ctx, taskID)
	if err != nil {
		return err
	}
	reviewUsage, err := db.TaskReviewUsages(ctx, taskID)
	if err != nil {
		return err
	}
	projectReviewRequests, err := db.GreenhouseReviewRequests(ctx, projectID)
	if err != nil {
		return err
	}
	var reviewRequests []GreenhouseReviewRequest
	for _, request := range projectReviewRequests {
		if request.TaskID == taskID {
			reviewRequests = append(reviewRequests, request)
		}
	}
	retryEpochs, err := db.GreenhouseReviewRetryEpochs(ctx, taskID)
	if err != nil {
		return err
	}
	turnToken, err := db.TaskTurnToken(ctx, taskID)
	if err != nil {
		return err
	}
	if admitted != nil {
		if len(plans) < admitted.Revision {
			return fmt.Errorf("missing plan revision history for Task %d", taskID)
		}
		plans = plans[:admitted.Revision]
	}
	var dependencyID int64
	if task.State == StateBlocked {
		wait, err := db.dependencyWait(ctx, taskID)
		if err != nil {
			return err
		}
		dependencyID = wait.id
	}
	snapshot := TaskSnapshot{Version: 1, Project: project, Task: task, WorkerTurnToken: turnToken, DependencyTaskID: dependencyID, LaunchIdentities: identities, BranchAuthors: branchAuthors, TaskAdoptions: adoptions, Approvals: approvals, InvalidatedReviewVerdicts: invalidatedReviewVerdicts, ReportReviews: reportReviews, ReportAcceptance: reportAcceptance, PRBodyMarkers: markers, PRWatchFailures: watchFailures, Deliveries: deliveries, DeliveryOperations: deliveryOperations, TargetChanges: targetChanges, PlanRevisions: plans, BudgetUsage: budgetUsage, BudgetCrossings: budgetCrossings, LaunchUsage: launchUsage, ReviewRequests: reviewRequests, ReviewRetryEpochs: retryEpochs, ReviewUsage: reviewUsage}
	if task.Type == "review" {
		if snapshot.ReviewTargets, err = db.ReviewTargets(ctx, taskID); err != nil {
			return err
		}
		if verdict, err := db.ReviewVerdict(ctx, taskID); err == nil {
			snapshot.ReviewVerdict = &verdict
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if snapshot.ReviewReceipts, err = db.ReviewReceipts(ctx, taskID); err != nil {
		return err
	}
	if task.Type == "change" {
		if snapshot.ValidationCandidates, err = db.ValidationCandidates(ctx, taskID); err != nil {
			return err
		}
		if snapshot.ValidationStages, err = db.ValidationStages(ctx, taskID); err != nil {
			return err
		}
		validationState, err := db.validationStateForTask(ctx, taskID)
		if err != nil {
			return err
		}
		snapshot.ReviewRounds = validationState.ReviewRounds
		snapshot.ReviewPatterns = validationState.ReviewPatterns
		snapshot.ReviewFindings = validationState.ReviewFindings
		snapshot.ReviewFindingEvents = validationState.ReviewFindingEvents
		snapshot.ProviderFindingPatterns = validationState.ProviderFindingPatterns
		snapshot.ProviderFindings = validationState.ProviderFindings
		snapshot.ProviderFindingEvents = validationState.ProviderFindingEvents
		snapshot.FixRoundProviderFindings = validationState.FixRoundProviderFindings
		snapshot.ReviewCarries = validationState.ReviewCarries
		snapshot.ReviewDispositions = validationState.ReviewDispositions
		grant, err := db.ReviewCapGrant(ctx, taskID)
		if err == nil {
			snapshot.ReviewCapGrant = &grant
		} else if !IsNotFound(err) {
			return err
		}
		snapshot.ValidationFixRounds = validationState.ValidationFixRounds
	}
	if project.IsWorkspace() {
		if snapshot.Members, err = db.ProjectRepos(ctx, projectID); err != nil {
			return err
		}
		if snapshot.TaskRepos, err = db.TaskRepos(ctx, taskID); err != nil {
			return err
		}
	}
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(snapshot); err != nil {
		return err
	}
	if db.snapshotCaptured != nil {
		db.snapshotCaptured("task")
	}
	if err := atomicfile.Write(db.TaskSnapshotPath(project.Name, task.Seq), encoded.Bytes(), 0o600); err != nil {
		return err
	}
	if staleGeneration > 0 {
		if _, err := db.ExecContext(ctx, `DELETE FROM stale_task_snapshots WHERE task_id=? AND generation=?`, taskID, staleGeneration); err != nil {
			return err
		}
	}
	if persistProject {
		return db.PersistProject(ctx, projectID)
	}
	return nil
}

func (db *DB) StaleSnapshotCount(ctx context.Context, projectID int64) (int, error) {
	var count int
	err := db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM stale_task_snapshots stale JOIN tasks task ON task.id=stale.task_id WHERE ?=0 OR task.project_id=?) +
		(SELECT COUNT(*) FROM stale_project_snapshots WHERE ?=0 OR project_id=?) +
		(SELECT COUNT(*) FROM snapshot_refresh_required)`, projectID, projectID, projectID, projectID).Scan(&count)
	return count, err
}

func (db *DB) PersistStaleSnapshots(ctx context.Context, projectID int64) error {
	if db.snapshotWritesDeferred() {
		return nil
	}
	lockCtx := ctx
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); !ok {
		lockCtx, cancel = context.WithTimeout(ctx, time.Duration(sqliteBusyTimeoutMillis)*time.Millisecond)
		defer cancel()
	}
	lock, err := acquireSnapshotRefreshLock(lockCtx, db.Path+"-wal")
	if err != nil {
		if cancel != nil && errors.Is(err, context.DeadlineExceeded) {
			return nil
		}
		return err
	}
	defer lock.Close()
	var globalGeneration int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT generation FROM snapshot_refresh_required WHERE singleton=1),0)`).Scan(&globalGeneration); err != nil {
		return err
	}
	taskQuery := `SELECT stale.task_id FROM stale_task_snapshots stale JOIN tasks task ON task.id=stale.task_id WHERE ?=0 OR task.project_id=? ORDER BY task.project_id,task.seq`
	var taskArgs []any = []any{projectID, projectID}
	if globalGeneration > 0 {
		taskQuery = `SELECT id FROM tasks ORDER BY project_id,seq`
		taskArgs = nil
	}
	taskRows, err := db.QueryContext(ctx, taskQuery, taskArgs...)
	if err != nil {
		return err
	}
	var taskIDs []int64
	for taskRows.Next() {
		var taskID int64
		if err := taskRows.Scan(&taskID); err != nil {
			_ = taskRows.Close()
			return err
		}
		taskIDs = append(taskIDs, taskID)
	}
	if err := errors.Join(taskRows.Err(), taskRows.Close()); err != nil {
		return err
	}
	for _, taskID := range taskIDs {
		if err := db.persistTask(ctx, taskID, false); err != nil {
			return fmt.Errorf("refresh stale Task snapshot %d: %w", taskID, err)
		}
	}
	projectQuery := `SELECT project_id FROM stale_project_snapshots WHERE ?=0 OR project_id=? ORDER BY project_id`
	var projectArgs []any = []any{projectID, projectID}
	if globalGeneration > 0 {
		projectQuery = `SELECT id FROM projects ORDER BY id`
		projectArgs = nil
	}
	projectRows, err := db.QueryContext(ctx, projectQuery, projectArgs...)
	if err != nil {
		return err
	}
	var projectIDs []int64
	for projectRows.Next() {
		var staleProjectID int64
		if err := projectRows.Scan(&staleProjectID); err != nil {
			_ = projectRows.Close()
			return err
		}
		projectIDs = append(projectIDs, staleProjectID)
	}
	if err := errors.Join(projectRows.Err(), projectRows.Close()); err != nil {
		return err
	}
	for _, staleProjectID := range projectIDs {
		if err := db.PersistProject(ctx, staleProjectID); err != nil {
			return fmt.Errorf("refresh stale Project snapshot %d: %w", staleProjectID, err)
		}
	}
	if globalGeneration > 0 {
		if _, err := db.ExecContext(ctx, `DELETE FROM snapshot_refresh_required WHERE singleton=1 AND generation=?`, globalGeneration); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) PersistProject(ctx context.Context, projectID int64) error {
	if db.snapshotWritesDeferred() {
		return db.markProjectSnapshotStale(ctx, projectID)
	}
	return db.persistProject(ctx, projectID, false)
}

func (db *DB) captureProjectSnapshot(ctx context.Context, projectID int64) (projectSnapshot, bool, error) {
	project, err := db.ProjectByID(ctx, projectID)
	if err != nil {
		return projectSnapshot{}, false, err
	}
	snapshot := projectSnapshot{Version: 1, Project: project}
	if project.IsWorkspace() {
		if snapshot.Members, err = db.ProjectRepos(ctx, projectID); err != nil {
			return projectSnapshot{}, false, err
		}
	}
	if snapshot.State, err = db.projectLiveStateSnapshot(ctx, projectID); err != nil {
		return projectSnapshot{}, false, err
	}
	historyRead := snapshot.State.HistoryRevision == 0
	if historyRead {
		if err := db.readProjectHistorySnapshot(ctx, projectID, &snapshot.State); err != nil {
			return projectSnapshot{}, false, err
		}
	}
	snapshot.StateDigest = projectSnapshotDigest(snapshot)
	return snapshot, historyRead, nil
}

func (db *DB) persistProject(ctx context.Context, projectID int64, projectLockHeld bool) error {
	staleGeneration, err := snapshotStaleGeneration(ctx, db, `SELECT COALESCE((SELECT generation FROM stale_project_snapshots WHERE project_id=?),0)`, projectID)
	if err != nil {
		return err
	}
	snapshot, historyRead, err := db.captureProjectSnapshot(ctx, projectID)
	if err != nil {
		return err
	}
	project := snapshot.Project
	snapshot.StateDigest = projectSnapshotDigest(snapshot)
	path := db.ProjectSnapshotPath(project.Name)
	// Unchanged state keeps its capture time, so the write below is skipped.
	// Recovery orders snapshots by that time; equal state cannot reorder them.
	// A Project with thousands of open Notices must not decode its whole
	// snapshot or read its history on every Task write, so only the recorded
	// digest is compared.
	if recordedProjectSnapshotDigest(path) == snapshot.StateDigest {
		return db.clearStaleProjectSnapshot(ctx, projectID, staleGeneration)
	}
	// History read after its revision can only be newer than the digest
	// claims, which costs at most one more rewrite.
	if !historyRead {
		if err := db.readProjectHistorySnapshot(ctx, projectID, &snapshot.State); err != nil {
			return err
		}
	}
	if projectLockHeld {
		return db.writeProjectSnapshotLockedWithGeneration(ctx, projectID, snapshot, staleGeneration)
	}
	return db.writeProjectSnapshotWithGeneration(ctx, projectID, snapshot, staleGeneration)
}

// writeProjectSnapshot serializes only the final Project identity check and
// atomic write. Snapshot collection can involve slow database queries; holding
// the file lock across them could prevent `posse down` from stopping a wedged
// Watch process. Re-read the Project while holding the lock so a snapshot
// captured before a Project move cannot overwrite its new root afterward.
func (db *DB) writeProjectSnapshot(ctx context.Context, projectID int64, snapshot projectSnapshot) error {
	generation, err := snapshotStaleGeneration(ctx, db, `SELECT COALESCE((SELECT generation FROM stale_project_snapshots WHERE project_id=?),0)`, projectID)
	if err != nil {
		return err
	}
	return db.writeProjectSnapshotWithGeneration(ctx, projectID, snapshot, generation)
}

func (db *DB) writeProjectSnapshotWithGeneration(ctx context.Context, projectID int64, snapshot projectSnapshot, generation int64) error {
	if db.snapshotCaptured != nil {
		db.snapshotCaptured("project")
	}
	lock, err := db.projectSnapshotLock(ctx, projectID, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	return db.writeProjectSnapshotLockedWithGeneration(ctx, projectID, snapshot, generation)
}

func (db *DB) projectSnapshotLock(ctx context.Context, projectID int64, exclusive bool) (*os.File, error) {
	lockPath := ProjectSnapshotLockPath(db.Path, projectID)
	lockCtx, cancel := context.WithTimeout(ctx, time.Duration(sqliteBusyTimeoutMillis)*time.Millisecond)
	defer cancel()
	var lock *os.File
	var err error
	if exclusive {
		lock, err = acquireStoreFileLock(lockCtx, lockPath, "Project snapshot")
	} else {
		lock, err = acquireStoreFileLockShared(lockCtx, lockPath, "Project snapshot")
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: Project snapshot lock", ErrBusy)
		}
		return nil, err
	}
	return lock, nil
}

func (db *DB) writeProjectSnapshotLockedWithGeneration(ctx context.Context, projectID int64, snapshot projectSnapshot, staleGeneration int64) error {
	// The caller's capture stays valid only while the state it digested is
	// unchanged. Recapture under the lock so a slower writer cannot replace a
	// newer snapshot or clear its stale marker.
	current, historyRead, err := db.captureProjectSnapshot(ctx, projectID)
	if err != nil {
		return err
	}
	if current.StateDigest != snapshot.StateDigest || snapshot.StateDigest == "" {
		if !historyRead {
			if err := db.readProjectHistorySnapshot(ctx, projectID, &current.State); err != nil {
				return err
			}
		}
		snapshot = current
	}
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(snapshot); err != nil {
		return err
	}
	if err := atomicfile.Write(db.ProjectSnapshotPath(snapshot.Project.Name), encoded.Bytes(), 0o600); err != nil {
		return err
	}
	return db.clearStaleProjectSnapshot(ctx, projectID, staleGeneration)
}

func projectSnapshotDigest(snapshot projectSnapshot) string {
	snapshot.StateDigest = ""
	snapshot.State.CapturedAt = 0
	if snapshot.State.HistoryRevision != 0 {
		snapshot.State.Decisions, snapshot.State.Notices = nil, nil
	}
	// %#v covers every field whatever its encoding tags, and these snapshot
	// types hold only values, so equal state always prints identically.
	digest := sha256.New()
	fmt.Fprintf(digest, "%#v", snapshot)
	return hex.EncodeToString(digest.Sum(nil))
}

// recordedProjectSnapshotDigest returns "" when the snapshot is missing,
// unreadable or written before digests were recorded.
func recordedProjectSnapshotDigest(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	header := make([]byte, 512)
	n, _ := io.ReadFull(file, header)
	scalars, _, found := bytes.Cut(header[:n], []byte("\n["))
	if !found {
		return ""
	}
	var recorded struct {
		Version     int    `toml:"version"`
		StateDigest string `toml:"state_digest"`
	}
	if _, err := toml.Decode(string(scalars), &recorded); err != nil || recorded.Version != 1 {
		return ""
	}
	return recorded.StateDigest
}

func (db *DB) projectStateSnapshot(ctx context.Context, projectID int64) (projectStateSnapshot, error) {
	state, err := db.projectLiveStateSnapshot(ctx, projectID)
	if err != nil {
		return projectStateSnapshot{}, err
	}
	if err := db.readProjectHistorySnapshot(ctx, projectID, &state); err != nil {
		return projectStateSnapshot{}, err
	}
	return state, nil
}

// projectLiveStateSnapshot reads the Project state other than its Notice and
// Decision history, and the revision of that history.
func (db *DB) configApprovalSnapshots(ctx context.Context, projectID int64) ([]ConfigApprovalSnapshot, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,project_id,key,action,COALESCE(value,''),user_quote,at FROM config_approvals WHERE project_id=? ORDER BY id`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var approvals []ConfigApprovalSnapshot
	for rows.Next() {
		var approval ConfigApprovalSnapshot
		if err := rows.Scan(&approval.ID, &approval.ProjectID, &approval.Key, &approval.Action, &approval.Value, &approval.UserQuote, &approval.At); err != nil {
			return nil, err
		}
		approvals = append(approvals, approval)
	}
	return approvals, rows.Err()
}

func (db *DB) projectLiveStateSnapshot(ctx context.Context, projectID int64) (projectStateSnapshot, error) {
	state := projectStateSnapshot{CapturedAt: time.Now().UnixNano()}
	var err error
	if state.ConfigApprovals, err = db.configApprovalSnapshots(ctx, projectID); err != nil {
		return projectStateSnapshot{}, err
	}
	err = db.QueryRowContext(ctx, `SELECT revision FROM project_history_revisions WHERE project_id=?`, projectID).Scan(&state.HistoryRevision)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return projectStateSnapshot{}, err
	}
	sandboxes, err := db.Sandboxes(ctx, projectID)
	if err != nil {
		return projectStateSnapshot{}, err
	}
	for _, sandbox := range sandboxes {
		state.Sandboxes = append(state.Sandboxes, sandboxSnapshot(sandbox))
	}
	leases, err := db.ResourceLeases(ctx, projectID)
	if err != nil {
		return projectStateSnapshot{}, err
	}
	for _, lease := range leases {
		state.ResourceLeases = append(state.ResourceLeases, resourceLeaseSnapshotFromLease(lease))
	}
	err = db.QueryRowContext(ctx, `SELECT last_notice_id FROM decision_notice_cursors WHERE project_id=?`, projectID).Scan(&state.DecisionNoticeCursor)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return projectStateSnapshot{}, err
	}
	return state, nil
}

// readProjectHistorySnapshot adds unanswered and recent Decisions and open and
// recent Notices to state.
func (db *DB) readProjectHistorySnapshot(ctx context.Context, projectID int64, state *projectStateSnapshot) error {
	decisionRows, err := db.QueryContext(ctx, decisionSelect+` WHERE project_id=? AND
		(answered_at=0 AND obsolete_at=0 OR id IN (SELECT decision_id FROM review_cap_grants) OR id IN (
			SELECT id FROM decisions WHERE project_id=? ORDER BY id DESC LIMIT ?
		)) ORDER BY id`, projectID, projectID, projectSnapshotHistoryLimit)
	if err != nil {
		return err
	}
	for decisionRows.Next() {
		decision, err := decisionRow(decisionRows)
		if err != nil {
			_ = decisionRows.Close()
			return err
		}
		state.Decisions = append(state.Decisions, decisionSnapshot(decision))
	}
	if err := decisionRows.Err(); err != nil {
		_ = decisionRows.Close()
		return err
	}
	if err := decisionRows.Close(); err != nil {
		return err
	}
	// Read open Notices from their index range and the recent tail from the
	// Project id index. A single OR filter made SQLite walk every Notice of
	// the Project on each snapshot.
	notices := map[int64]Notice{}
	for _, query := range []struct {
		sql  string
		args []any
	}{
		{`SELECT id,project_id,task_id,kind,summary,data_json,created_at,delivered_at,acked_at,command_notified_at
			FROM notices INDEXED BY notices_open_idx WHERE project_id=? AND acked_at IS NULL`, []any{projectID}},
		{`SELECT id,project_id,task_id,kind,summary,data_json,created_at,delivered_at,acked_at,command_notified_at
			FROM notices INDEXED BY notices_project_id_idx WHERE project_id=? ORDER BY id DESC LIMIT ?`, []any{projectID, projectSnapshotHistoryLimit}},
		{`SELECT id,project_id,task_id,kind,summary,data_json,created_at,delivered_at,acked_at,command_notified_at
			FROM notices INDEXED BY notices_task_kind_idx WHERE task_id IN (SELECT id FROM tasks WHERE project_id=?) AND kind='review_waived'`, []any{projectID}},
	} {
		noticeRows, err := db.QueryContext(ctx, query.sql, query.args...)
		if err != nil {
			return err
		}
		for noticeRows.Next() {
			var notice Notice
			var taskID, deliveredAt, ackedAt sql.NullInt64
			if err := noticeRows.Scan(&notice.ID, &notice.ProjectID, &taskID, &notice.Kind, &notice.Summary, &notice.DataJSON, &notice.CreatedAt, &deliveredAt, &ackedAt, &notice.CommandNotifiedAt); err != nil {
				_ = noticeRows.Close()
				return err
			}
			if taskID.Valid {
				notice.TaskID = taskID.Int64
			}
			if deliveredAt.Valid {
				notice.DeliveredAt = deliveredAt.Int64
			}
			if ackedAt.Valid {
				notice.AckedAt = ackedAt.Int64
			}
			notices[notice.ID] = notice
		}
		if err := noticeRows.Err(); err != nil {
			_ = noticeRows.Close()
			return err
		}
		if err := noticeRows.Close(); err != nil {
			return err
		}
	}
	noticeIDs := make([]int64, 0, len(notices))
	for id := range notices {
		noticeIDs = append(noticeIDs, id)
	}
	slices.Sort(noticeIDs)
	for _, id := range noticeIDs {
		state.Notices = append(state.Notices, noticeSnapshot(notices[id]))
	}
	return nil
}

func (db *DB) BackupDaily(now time.Time) error {
	directory := filepath.Join(filepath.Dir(db.Path), "backup")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	backup := filepath.Join(directory, "posse-"+now.Format("2006-01-02")+".db")
	if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
		lockPath := filepath.Join(directory, ".backup.lock")
		lock, lockErr := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(lockErr, os.ErrExist) {
			if info, statErr := os.Stat(lockPath); statErr == nil && now.Sub(info.ModTime()) > time.Hour {
				if removeErr := os.Remove(lockPath); removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
					lock, lockErr = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				}
			}
			if errors.Is(lockErr, os.ErrExist) {
				return nil
			}
		}
		if lockErr != nil {
			return lockErr
		}
		_ = lock.Close()
		defer os.Remove(lockPath)
		if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
			quoted := strings.ReplaceAll(backup, "'", "''")
			if _, err := db.ExecContext(context.Background(), "VACUUM INTO '"+quoted+"'"); err != nil {
				_ = os.Remove(backup)
				return fmt.Errorf("create daily database backup: %w", err)
			}
			if err := os.Chmod(backup, 0o600); err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	}
	entries, err := filepath.Glob(filepath.Join(directory, "posse-[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9].db"))
	if err != nil {
		return err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(entries)))
	if len(entries) > 7 {
		for _, stale := range entries[7:] {
			if err := os.Remove(stale); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (db *DB) BackupBeforeRebuild(ctx context.Context, now time.Time) (string, error) {
	directory := filepath.Join(filepath.Dir(db.Path), "backup")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return "", err
	}
	backup := filepath.Join(directory, "posse-before-rebuild-"+now.UTC().Format("20060102T150405.000000000")+".db")
	quoted := strings.ReplaceAll(backup, "'", "''")
	if _, err := db.ExecContext(ctx, "VACUUM INTO '"+quoted+"'"); err != nil {
		_ = os.Remove(backup)
		return "", fmt.Errorf("create pre-rebuild database backup: %w", err)
	}
	if err := os.Chmod(backup, 0o600); err != nil {
		return "", err
	}
	return backup, nil
}

func (db *DB) RebuildFromSnapshots(ctx context.Context, home string) (int, error) {
	staleCount, err := db.StaleSnapshotCount(ctx, 0)
	if err != nil {
		return 0, err
	}
	if staleCount > 0 {
		return 0, fmt.Errorf("cannot rebuild from snapshots while %d snapshots are stale; the database is authoritative", staleCount)
	}
	lock, err := acquireSnapshotRefreshLock(ctx, db.Path+"-wal")
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	staleCount, err = db.StaleSnapshotCount(ctx, 0)
	if err != nil {
		return 0, err
	}
	if staleCount > 0 {
		return 0, fmt.Errorf("cannot rebuild from snapshots while %d snapshots are stale; the database is authoritative", staleCount)
	}
	if _, err := db.BackupBeforeRebuild(ctx, time.Now()); err != nil {
		return 0, err
	}
	paths, err := filepath.Glob(filepath.Join(home, "projects", "*", "tasks", "t*", "task.toml"))
	if err != nil {
		return 0, err
	}
	projectPaths, err := filepath.Glob(filepath.Join(home, "projects", "*", "project.toml"))
	if err != nil {
		return 0, err
	}
	snapshots := make([]TaskSnapshot, 0, len(paths))
	projects := map[int64]Project{}
	members := map[int64][]ProjectRepo{}
	type deliverySnapshotCandidate struct {
		path     string
		snapshot NoticeDeliverySnapshot
	}
	deliveryCandidates := map[string][]deliverySnapshotCandidate{}
	projectStates := map[int64]projectStateSnapshot{}
	projectSnapshotAt := map[int64]int64{}
	projectIDsByIdentity := map[string]int64{}
	// Legacy Workspaces without project.toml recover Members from their newest Task snapshot.
	memberSnapshotAt := map[int64]int64{}
	memberSnapshotSeq := map[int64]int{}
	for _, path := range projectPaths {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		var snapshot projectSnapshot
		if _, err := toml.Decode(string(data), &snapshot); err != nil {
			return 0, fmt.Errorf("decode %s: %w", path, err)
		}
		normalizeProjectSnapshotVocabulary(&snapshot.State)
		if snapshot.Version != 1 || snapshot.Project.ID == 0 || snapshot.Project.Name == "" || snapshot.State.CapturedAt == 0 {
			return 0, fmt.Errorf("invalid Project snapshot %s", path)
		}
		if filepath.Clean(path) != filepath.Clean(db.ProjectSnapshotPath(snapshot.Project.Name)) {
			return 0, fmt.Errorf("Project snapshot path does not match its identity: %s", path)
		}
		identity := projectIdentityKey(snapshot.Project)
		if existing, ok := projects[snapshot.Project.ID]; ok && !sameProjectIdentity(existing, snapshot.Project) {
			return 0, projectIdentityConflict(existing, snapshot.Project)
		}
		if existingID, ok := projectIDsByIdentity[identity]; ok && existingID != snapshot.Project.ID {
			return 0, fmt.Errorf("Project identity conflict: snapshot Project %q at %q has IDs %d and %d", snapshot.Project.Name, snapshot.Project.Root, existingID, snapshot.Project.ID)
		}
		projectIDsByIdentity[identity] = snapshot.Project.ID
		if snapshot.State.CapturedAt > projectSnapshotAt[snapshot.Project.ID] {
			projects[snapshot.Project.ID] = snapshot.Project
			members[snapshot.Project.ID] = snapshot.Members
			projectStates[snapshot.Project.ID] = snapshot.State
			projectSnapshotAt[snapshot.Project.ID] = snapshot.State.CapturedAt
		}
	}
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		var snapshot TaskSnapshot
		if _, err := toml.Decode(string(data), &snapshot); err != nil {
			return 0, fmt.Errorf("decode %s: %w", path, err)
		}
		snapshot.Task.Type = currentTaskType(snapshot.Task.Type)
		snapshot.Task.State = State(currentTaskState(string(snapshot.Task.State)))
		for i := range snapshot.TaskRepos {
			snapshot.TaskRepos[i].State = currentTaskState(snapshot.TaskRepos[i].State)
		}
		if snapshot.Version != 1 || snapshot.Project.ID == 0 || snapshot.Project.Name == "" || snapshot.Task.ID == 0 || snapshot.Task.Seq < 1 || snapshot.Task.ProjectID != snapshot.Project.ID {
			return 0, fmt.Errorf("invalid Task snapshot %s", path)
		}
		if filepath.Clean(path) != filepath.Clean(db.TaskSnapshotPath(snapshot.Project.Name, snapshot.Task.Seq)) {
			return 0, fmt.Errorf("Task snapshot path does not match its identity: %s", path)
		}
		identity := projectIdentityKey(snapshot.Project)
		if existing, ok := projects[snapshot.Project.ID]; ok && !sameProjectIdentity(existing, snapshot.Project) {
			return 0, projectIdentityConflict(existing, snapshot.Project)
		}
		if existingID, ok := projectIDsByIdentity[identity]; ok && existingID != snapshot.Project.ID {
			return 0, fmt.Errorf("Project identity conflict: snapshot Project %q at %q has IDs %d and %d", snapshot.Project.Name, snapshot.Project.Root, existingID, snapshot.Project.ID)
		}
		projectIDsByIdentity[identity] = snapshot.Project.ID
		if projectSnapshotAt[snapshot.Project.ID] == 0 {
			projects[snapshot.Project.ID] = snapshot.Project
		}
		if projectSnapshotAt[snapshot.Project.ID] == 0 && len(snapshot.Members) > 0 &&
			(snapshot.Task.UpdatedAt > memberSnapshotAt[snapshot.Project.ID] ||
				snapshot.Task.UpdatedAt == memberSnapshotAt[snapshot.Project.ID] && snapshot.Task.Seq > memberSnapshotSeq[snapshot.Project.ID]) {
			members[snapshot.Project.ID] = snapshot.Members
			memberSnapshotAt[snapshot.Project.ID] = snapshot.Task.UpdatedAt
			memberSnapshotSeq[snapshot.Project.ID] = snapshot.Task.Seq
		}
		snapshots = append(snapshots, snapshot)
	}
	deliveryPaths, err := filepath.Glob(filepath.Join(home, "projects", "*", "notice-delivery.toml"))
	if err != nil {
		return 0, err
	}
	for _, path := range deliveryPaths {
		data, err := os.ReadFile(path)
		if err != nil {
			return 0, err
		}
		var snapshot NoticeDeliverySnapshot
		if _, err := toml.Decode(string(data), &snapshot); err != nil {
			return 0, fmt.Errorf("decode %s: %w", path, err)
		}
		if snapshot.Version != 1 || snapshot.Project.ID == 0 || snapshot.Project.Name == "" || filepath.Base(path) != "notice-delivery.toml" {
			return 0, fmt.Errorf("invalid Notice delivery snapshot %s", path)
		}
		deliveryCandidates[snapshot.Project.UUID] = append(deliveryCandidates[snapshot.Project.UUID], deliverySnapshotCandidate{path: path, snapshot: snapshot})
	}
	maxID := int64(0)
	known := make(map[string]bool, len(snapshots))
	for _, snapshot := range snapshots {
		known[fmt.Sprintf("%d:%d", snapshot.Project.ID, snapshot.Task.Seq)] = true
		if snapshot.Task.ID > maxID {
			maxID = snapshot.Task.ID
		}
	}
	// A freshly initialized DB may have reused a snapshot ID for another Project.
	currentRows, err := db.QueryContext(ctx, `SELECT id FROM projects`)
	if err != nil {
		return 0, err
	}
	var currentProjectIDs []int64
	for currentRows.Next() {
		var id int64
		if err := currentRows.Scan(&id); err != nil {
			_ = currentRows.Close()
			return 0, err
		}
		currentProjectIDs = append(currentProjectIDs, id)
	}
	if err := currentRows.Err(); err != nil {
		_ = currentRows.Close()
		return 0, err
	}
	if err := currentRows.Close(); err != nil {
		return 0, err
	}
	for _, projectID := range currentProjectIDs {
		current, err := db.ProjectByID(ctx, projectID)
		if err != nil {
			return 0, err
		}
		snapshot, exists := projects[current.ID]
		if exists && !sameProjectIdentity(snapshot, current) {
			return 0, databaseProjectIdentityConflict(snapshot, current)
		}
		if snapshotID, found := projectIDsByIdentity[projectIdentityKey(current)]; found && snapshotID != current.ID {
			return 0, fmt.Errorf("Project identity conflict: snapshot Project %q at %q has ID %d, but the current database has ID %d", current.Name, current.Root, snapshotID, current.ID)
		}
		if !exists {
			continue
		}
		projects[current.ID] = current
		if current.IsWorkspace() && projectSnapshotAt[current.ID] == 0 && len(members[current.ID]) == 0 {
			members[current.ID], err = db.ProjectRepos(ctx, current.ID)
			if err != nil {
				return 0, err
			}
		}
		state, err := db.projectStateSnapshot(ctx, current.ID)
		if err != nil {
			return 0, err
		}
		projectStates[current.ID] = state
	}
	for projectID, project := range projects {
		if project.UUID == "" {
			project.UUID, err = newProjectUUID()
			if err != nil {
				return 0, err
			}
			projects[projectID] = project
		}
	}
	for index := range snapshots {
		if project, ok := projects[snapshots[index].Project.ID]; ok {
			snapshots[index].Project = project
		}
	}
	projectIDsByUUID := make(map[string]int64, len(projects))
	for projectID, project := range projects {
		if existingID, exists := projectIDsByUUID[project.UUID]; project.UUID != "" && exists && existingID != projectID {
			return 0, fmt.Errorf("Project UUID %q identifies both Project IDs %d and %d", project.UUID, existingID, projectID)
		}
		if project.UUID != "" {
			projectIDsByUUID[project.UUID] = projectID
		}
	}
	deliverySnapshots := make(map[int64]NoticeDeliverySnapshot, len(deliveryCandidates))
	for projectUUID, candidates := range deliveryCandidates {
		projectID, exists := projectIDsByUUID[projectUUID]
		if !exists {
			return 0, fmt.Errorf("Notice delivery snapshot Project UUID %q does not match any Project", projectUUID)
		}
		project := projects[projectID]
		selected := -1
		for index, candidate := range candidates {
			if filepath.Base(filepath.Dir(candidate.path)) == project.Name {
				selected = index
				break
			}
		}
		if selected < 0 {
			selected = 0
			for index := 1; index < len(candidates); index++ {
				if latestDeliveryUpdate(candidates[index].snapshot) > latestDeliveryUpdate(candidates[selected].snapshot) {
					selected = index
				}
			}
		}
		snapshot := candidates[selected].snapshot
		if snapshot.Project.UUID == "" || snapshot.Project.UUID != project.UUID {
			return 0, fmt.Errorf("Notice delivery snapshot Project UUID %q does not match recovered Project UUID %q", snapshot.Project.UUID, project.UUID)
		}
		if snapshot.Project.ID != project.ID {
			return 0, fmt.Errorf("Notice delivery snapshot Project UUID %q has ID %d, current Project ID is %d", projectUUID, snapshot.Project.ID, project.ID)
		}
		deliverySnapshots[projectID] = snapshot
	}
	for _, project := range projects {
		recovered, err := recoverBranchSnapshots(ctx, project, known, maxID)
		if err != nil {
			return 0, err
		}
		for _, snapshot := range recovered {
			maxID = snapshot.Task.ID
			known[fmt.Sprintf("%d:%d", snapshot.Project.ID, snapshot.Task.Seq)] = true
			snapshots = append(snapshots, snapshot)
		}
	}
	for _, snapshot := range snapshots {
		if snapshot.Task.SandboxID == 0 {
			continue
		}
		state := projectStates[snapshot.Project.ID]
		found := false
		for _, sandbox := range state.Sandboxes {
			if sandbox.ID == snapshot.Task.SandboxID {
				found = true
				break
			}
		}
		if found {
			continue
		}
		number := snapshot.Task.Seq
		if value, err := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(filepath.Base(snapshot.Task.WorktreePath), "mount-"), "sandbox-")); err == nil && value > 0 {
			number = value
		}
		state.Sandboxes = append(state.Sandboxes, sandboxSnapshot{
			ID: snapshot.Task.SandboxID, ProjectID: snapshot.Project.ID, Number: number,
			Path: snapshot.Task.WorktreePath, State: "held", TaskID: snapshot.Task.ID,
		})
		projectStates[snapshot.Project.ID] = state
	}
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].Task.ID < snapshots[j].Task.ID })
	if err := db.rebuild(ctx, snapshots, projects, members, projectStates, deliverySnapshots); err != nil {
		return 0, err
	}
	for _, snapshot := range snapshots {
		if err := db.PersistTask(ctx, snapshot.Task.ID); err != nil {
			return 0, err
		}
	}
	return len(snapshots), nil
}

func recoverBranchSnapshots(ctx context.Context, project Project, known map[string]bool, maxID int64) ([]TaskSnapshot, error) {
	branches, err := execgroup.CommandContext(ctx, "git", "-C", project.Root, "branch", "--list", "--format=%(refname:short)", "posse/t*").CombinedOutput()
	if err != nil {
		return nil, nil
	}
	worktrees := map[string]string{}
	output, err := execgroup.CommandContext(ctx, "git", "-C", project.Root, "worktree", "list", "--porcelain").CombinedOutput()
	if err == nil {
		path := ""
		for _, line := range strings.Split(string(output), "\n") {
			if strings.HasPrefix(line, "worktree ") {
				path = strings.TrimPrefix(line, "worktree ")
			} else if strings.HasPrefix(line, "branch refs/heads/") && path != "" {
				worktrees[strings.TrimPrefix(line, "branch refs/heads/")] = path
			}
		}
	}
	var recovered []TaskSnapshot
	for _, branch := range strings.Fields(string(branches)) {
		if !strings.HasPrefix(branch, "posse/t") {
			continue
		}
		sequence, parseErr := strconv.Atoi(strings.TrimPrefix(branch, "posse/t"))
		if parseErr != nil || sequence < 1 || known[fmt.Sprintf("%d:%d", project.ID, sequence)] {
			continue
		}
		path := worktrees[branch]
		maxID++
		task := Task{ID: maxID, ProjectID: project.ID, Seq: sequence, Type: "recovered", Title: "Recovered branch " + branch, State: StateLost, MergeMode: "local", AutonomyReview: "ask", AutonomyMerge: "ask", Branch: branch, BaseRef: project.DefaultBranch, WorktreePath: path, CreatedAt: time.Now().UnixMilli(), UpdatedAt: time.Now().UnixMilli()}
		recovered = append(recovered, TaskSnapshot{Version: 1, Project: project, Task: task})
	}
	return recovered, nil
}

func latestDeliveryUpdate(snapshot NoticeDeliverySnapshot) int64 {
	latest := snapshot.CapturedAt
	for _, delivery := range snapshot.Deliveries {
		updatedAt := delivery.UpdatedAt * int64(time.Millisecond)
		if updatedAt > latest {
			latest = updatedAt
		}
	}
	return latest
}

func (db *DB) rebuild(ctx context.Context, snapshots []TaskSnapshot, projects map[int64]Project, members map[int64][]ProjectRepo, projectStates map[int64]projectStateSnapshot, deliverySnapshots map[int64]NoticeDeliverySnapshot) error {
	snapshotTasks := make(map[int64]TaskSnapshot, len(snapshots))
	for _, snapshot := range snapshots {
		if _, exists := snapshotTasks[snapshot.Task.ID]; exists {
			return fmt.Errorf("duplicate Task snapshot ID %d", snapshot.Task.ID)
		}
		snapshotTasks[snapshot.Task.ID] = snapshot
	}
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys=ON`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS greenhouse_review_requests_no_delete`); err != nil {
		return err
	}
	for _, table := range []string{"task_review_usage", "greenhouse_review_retry_epochs", "greenhouse_review_requests", "task_launch_usage", "provider_finding_events", "fix_round_provider_findings", "provider_findings", "provider_finding_patterns", "review_cap_grants", "task_adoptions", "merge_queue_entries", "notice_notifications", "approvals", "events", "messages", "notice_delivery_receipts", "notices", "decision_evidence", "decisions", "decision_notice_cursors", "report_acceptances", "report_reviews", "signals", "completed_rider_busy", "transitions", "intents", "resource_leases", "mounts", "project_runtime", "lead_start_claims", "validation_stage_results", "validation_candidates", "validation_fix_rounds", "branch_author_invalidated_verdicts", "branch_authorship", "review_dispositions", "review_carries", "review_finding_events", "review_findings", "review_patterns", "review_rounds", "review_receipts", "review_verdicts", "review_targets", "task_launch_identities", "task_plan_revisions", "task_target_changes", "pr_body_markers", "pr_task_watch_failures", "delivery_operations", "deliveries", "task_repos", "project_repos", "repo_watch_state", "pr_observations", "project_watch_state"} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE tasks SET reviews_task_id=NULL"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM tasks"); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM projects"); err != nil {
		return err
	}
	for _, project := range projects {
		kind := project.Kind
		if kind == "" {
			kind = ProjectKindRepo
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO projects(id,name,root,default_branch,kind,herdr_workspace_id,lead_pane_id,lead_label,lead_absent_since,status,created_at,last_activity_at,lead_launches,down_at,project_uuid) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			project.ID, project.Name, project.Root, project.DefaultBranch, kind, project.HerdrWorkspaceID, project.LeadPaneID, project.LeadLabel, project.LeadAbsentSince, project.Status, project.CreatedAt, project.LastActivityAt, project.LeadLaunches, project.DownAt, project.UUID); err != nil {
			return err
		}
		for _, approval := range projectStates[project.ID].ConfigApprovals {
			if approval.ProjectID != project.ID || approval.ID < 1 || approval.Key == "" || approval.UserQuote == "" || approval.At < 1 {
				return fmt.Errorf("invalid config approval in Project snapshot for %s", project.Name)
			}
			var value any
			if approval.Action != "unset" {
				value = approval.Value
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO config_approvals(id,project_id,key,action,value,user_quote,at) VALUES(?,?,?,?,?,?,?)`, approval.ID, project.ID, approval.Key, approval.Action, value, approval.UserQuote, approval.At); err != nil {
				return fmt.Errorf("restore config approval %d: %w", approval.ID, err)
			}
		}
		for _, member := range members[project.ID] {
			if _, err := tx.ExecContext(ctx, `INSERT INTO project_repos(project_id,name,path,default_branch,status,created_at,updated_at,origin_host) VALUES(?,?,?,?,?,?,?,?)`, project.ID, member.Name, member.Path, member.DefaultBranch, member.Status, project.CreatedAt, project.LastActivityAt, member.OriginHost); err != nil {
				return err
			}
		}
	}
	for _, snapshot := range snapshots {
		task := snapshot.Task
		if snapshot.DependencyTaskID != 0 {
			dependency, found := snapshotTasks[snapshot.DependencyTaskID]
			if task.State != StateBlocked || !found || task.ProjectID != dependency.Task.ProjectID || dependency.Task.Type != "change" || task.ID == dependency.Task.ID {
				return fmt.Errorf("invalid dependency wait in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_dependency_waits(task_id,dependency_id) VALUES(?,?)`, task.ID, dependency.Task.ID); err != nil {
				return err
			}
		}
		if task.PlanJSON != "" {
			task.PlanJSON, err = db.externalizePlanJSON(task.PlanJSON)
			if err != nil {
				return err
			}
			db.attachPlanLoader(&task, true)
		}
		if task.ReportKind != "" && (task.Type != "research" || task.ReportKind != "spec" && task.ReportKind != "tickets") {
			return fmt.Errorf("invalid Report kind in snapshot for t%d", task.Seq)
		}
		if (task.ReportDigest == "") != (task.ReportManifestJSON == "") || task.ReportDigest != "" && reportManifestDigest(task.ReportManifestJSON) != task.ReportDigest {
			return fmt.Errorf("invalid Report bundle digest in snapshot for t%d", task.Seq)
		}
		var reviewed any
		if task.ReviewsTaskID != 0 {
			reviewed = task.ReviewsTaskID
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tasks(id,project_id,seq,type,reviews_task_id,title,pr_title,short_name,state,profile,dispatch_rule,landing_mode,autonomy_review,autonomy_land,branch,base_ref,target_branch,worktree_path,herdr_workspace_id,pane_id,pane_label,agent_name,agent_session,agent_session_kind,pr_url,landed_ref,last_output_hash,last_worktree_hash,last_progress_at,agent_absent_since,idle_since,agent_status,agent_status_since,launches,gated_sha,created_at,updated_at,mount_id,plan_json,report_kind,report_digest,report_manifest_json,containment_mode,containment_path,containment_marker,pane_shell_identity,workflow_run_id,plan_revision,queue_priority) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			task.ID, task.ProjectID, task.Seq, task.Type, reviewed, task.Title, task.PRTitle, task.ShortName, task.State, task.Profile, task.DispatchRule, task.MergeMode, task.AutonomyReview, task.AutonomyMerge, task.Branch, task.BaseRef, task.TargetBranch, task.WorktreePath, task.HerdrWorkspaceID, task.PaneID, task.PaneLabel, task.AgentName, task.AgentSession, task.AgentSessionKind, task.PRURL, task.MergedRef, task.LastOutputHash, task.LastWorktreeHash, task.LastProgressAt, task.AgentAbsentSince, task.IdleSince, task.AgentStatus, task.AgentStatusSince, task.Launches, task.GatedSHA, task.CreatedAt, task.UpdatedAt, nullableID(task.SandboxID), task.PlanJSON, task.ReportKind, task.ReportDigest, task.ReportManifestJSON, task.ContainmentMode, task.ContainmentPath, task.ContainmentMarker, task.PaneShellIdentity, storedWorkflowRunID(task.PlanJSON), storedPlanRevision(task.PlanJSON), task.QueuePriority); err != nil {
			return err
		}
		for _, usage := range snapshot.LaunchUsage {
			if usage.TaskID != 0 && usage.TaskID != task.ID || usage.Launch < 1 || usage.Launch > max(task.Launches, 1) || usage.SessionID == "" || usage.SessionKind == "" || usage.Input < 0 || usage.Output < 0 || usage.CacheRead < 0 || usage.CacheWrite < 0 || usage.CostUSD != nil && (*usage.CostUSD < 0 || math.IsNaN(*usage.CostUSD) || math.IsInf(*usage.CostUSD, 0)) {
				return fmt.Errorf("invalid Task launch usage in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_launch_usage(task_id,launch,session_id,session_kind,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,cost_usd,profile,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, task.ID, usage.Launch, usage.SessionID, usage.SessionKind, usage.Input, usage.Output, usage.CacheRead, usage.CacheWrite, usage.CostUSD, usage.Profile, task.UpdatedAt); err != nil {
				return err
			}
		}
		for _, epoch := range snapshot.ReviewRetryEpochs {
			if epoch.TaskID != task.ID || epoch.ID < 1 || epoch.Repository == "" || len(epoch.RequestedHead) != 40 && len(epoch.RequestedHead) != 64 || epoch.RetriedAt < 1 || epoch.FailureCountBefore < 0 {
				return fmt.Errorf("invalid Greenhouse review retry epoch in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO greenhouse_review_retry_epochs(id,task_id,repo,requested_head,retried_at,failure_count_before) VALUES(?,?,?,?,?,?)`, epoch.ID, task.ID, epoch.Repository, epoch.RequestedHead, epoch.RetriedAt, epoch.FailureCountBefore); err != nil {
				return err
			}
		}
		for _, request := range snapshot.ReviewRequests {
			if request.TaskID != task.ID || request.ProjectID != task.ProjectID || request.ID < 1 || request.Repository == "" || request.RequestedHead == "" || request.Provider != GreenhouseReviewProvider || request.RequestedAt < 1 || request.SettledAt < request.RequestedAt {
				return fmt.Errorf("invalid Greenhouse review request in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO greenhouse_review_requests(id,project_id,task_id,repo,requested_head,provider,requested_at,settled_at,outcome,verdict_id,grant_id,failure_count) VALUES(?,?,?,?,?,?,?,?,?,?,NULLIF(?,''),?)`, request.ID, task.ProjectID, task.ID, request.Repository, request.RequestedHead, request.Provider, request.RequestedAt, request.SettledAt, request.Outcome, request.VerdictID, request.Grant, request.FailureCount); err != nil {
				return err
			}
		}
		for _, usage := range snapshot.ReviewUsage {
			if usage.TaskID != 0 && usage.TaskID != task.ID || usage.RequestID < 1 || usage.Input < 0 || usage.Output < 0 || usage.CacheRead < 0 || usage.CacheWrite < 0 || usage.UsageJSON == "" || usage.CostUSD != nil && (*usage.CostUSD < 0 || math.IsNaN(*usage.CostUSD) || math.IsInf(*usage.CostUSD, 0)) {
				return fmt.Errorf("invalid Greenhouse review usage in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_review_usage(request_id,task_id,input_tokens,output_tokens,cache_read_tokens,cache_write_tokens,cost_usd,usage_json) VALUES(?,?,?,?,?,?,?,?)`, usage.RequestID, task.ID, usage.Input, usage.Output, usage.CacheRead, usage.CacheWrite, usage.CostUSD, usage.UsageJSON); err != nil {
				return err
			}
		}
		for _, approval := range snapshot.Approvals {
			if approval.TaskID != task.ID || approval.ID < 1 || approval.Action == "" || approval.At < 1 {
				return fmt.Errorf("invalid approval in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO approvals(id,task_id,action,user_quote,branch_sha,at,actor,grant_source,config_approval_id,observed_config) VALUES(?,?,?,?,?,?,?,?,NULLIF(?,0),?)`, approval.ID, task.ID, approval.Action, approval.UserQuote, approval.BranchSHA, approval.At, nullableText(approval.Actor), nullableText(approval.GrantSource), approval.ConfigApprovalID, approval.ObservedConfig); err != nil {
				return fmt.Errorf("restore approval %d: %w", approval.ID, err)
			}
		}
		for _, a := range snapshot.TaskAdoptions {
			if a.TaskID != task.ID && a.SourceTaskID != task.ID {
				return fmt.Errorf("invalid adoption lineage for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO task_adoptions(task_id,source_task_id,repository,branch,pr_url,head_sha,generation,created_at) VALUES(?,?,?,?,?,?,?,?)`, a.TaskID, a.SourceTaskID, a.Repository, a.Branch, a.PRURL, a.HeadSHA, a.Generation, a.CreatedAt); err != nil {
				return err
			}
			var matches bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_adoptions WHERE task_id=? AND source_task_id=? AND repository=? AND branch=? AND pr_url=? AND head_sha=? AND generation=? AND created_at=?)`, a.TaskID, a.SourceTaskID, a.Repository, a.Branch, a.PRURL, a.HeadSHA, a.Generation, a.CreatedAt).Scan(&matches); err != nil {
				return err
			}
			if !matches {
				return fmt.Errorf("conflicting adoption lineage for t%d", task.Seq)
			}
		}
		for _, claim := range snapshot.BranchAuthors {
			if claim.TaskID != task.ID || claim.Repository == "" || claim.Branch == "" || claim.Generation < 1 || claim.Attempt < 1 || !validBranchAuthorHead(claim.HeadSHA) {
				return fmt.Errorf("invalid branch author claim in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO branch_authorship(repository,branch,task_id,attempt,generation,head_sha,updated_at) VALUES(?,?,?,?,?,?,?)`, claim.Repository, claim.Branch, task.ID, claim.Attempt, claim.Generation, claim.HeadSHA, task.UpdatedAt); err != nil {
				return err
			}
		}
		for _, reviewTaskID := range snapshot.InvalidatedReviewVerdicts {
			if reviewTaskID < 1 {
				return fmt.Errorf("invalid invalidated Review verdict in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO branch_author_invalidated_verdicts(task_id,change_task_id,invalidated_at) VALUES(?,?,?)`, reviewTaskID, task.ID, task.UpdatedAt); err != nil {
				return err
			}
		}
		for _, usage := range snapshot.BudgetUsage {
			if usage.TaskID != 0 && usage.TaskID != task.ID || usage.Launch < 1 || usage.Launch > max(task.Launches, 1) || usage.SessionID == "" || usage.SessionKind == "" || usage.Tokens < 0 || usage.DayTokens < 0 || usage.LocalDay == "" {
				return fmt.Errorf("invalid budget usage in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_budget_usage(task_id,launch,session_id,session_kind,tokens,local_day,day_tokens) VALUES(?,?,?,?,?,?,?)`, task.ID, usage.Launch, usage.SessionID, usage.SessionKind, usage.Tokens, usage.LocalDay, usage.DayTokens); err != nil {
				return err
			}
		}
		for _, crossing := range snapshot.BudgetCrossings {
			if crossing.TaskID != 0 && crossing.TaskID != task.ID || crossing.ProjectID != 0 && crossing.ProjectID != task.ProjectID || crossing.Scope != "task" && crossing.Scope != "daily" || crossing.ScopeKey == "" {
				return fmt.Errorf("invalid budget crossing in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO budget_crossings(project_id,scope,scope_key,task_id,created_at) VALUES(?,?,?,?,?)`, task.ProjectID, crossing.Scope, crossing.ScopeKey, task.ID, crossing.CreatedAt); err != nil {
				return err
			}
		}
		var previous *taskplan.Plan
		for index, data := range snapshot.PlanRevisions {
			plan, err := db.loadAdmittedPlan(task.ID, data, index+1)
			if err != nil {
				return fmt.Errorf("rebuild t%d plan: %w", task.Seq, err)
			}
			if plan.Revision != index+1 || index == 0 && plan.PreviousSHA256 != "" || previous != nil && plan.PreviousSHA256 != previous.SHA256() {
				return fmt.Errorf("invalid execution plan revision history for t%d", task.Seq)
			}
			storedData, err := db.externalizePlanJSON(data)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,?,?)`, task.ID, plan.Revision, storedData); err != nil {
				return err
			}
			previous = plan
		}
		if task.PlanJSON != "" || previous != nil {
			plan, err := task.AdmittedPlan()
			if err != nil {
				return err
			}
			if plan == nil || previous == nil || plan.SHA256() != previous.SHA256() {
				return fmt.Errorf("execution plan history does not match t%d", task.Seq)
			}
		}
		for _, marker := range snapshot.PRBodyMarkers {
			if marker.TaskID != 0 && marker.TaskID != task.ID {
				return fmt.Errorf("PR body marker in snapshot for t%d belongs to Task %d", task.Seq, marker.TaskID)
			}
			if marker.Token == "" {
				return fmt.Errorf("empty PR body marker token in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO pr_body_markers(task_id,repo,pr_url,marker_token,updated_at) VALUES(?,?,?,?,?)`, task.ID, marker.Repo, marker.PRURL, marker.Token, marker.UpdatedAt); err != nil {
				return err
			}
		}
		restoredDeliveries := make(map[int64]bool, len(snapshot.Deliveries))
		for _, delivery := range snapshot.Deliveries {
			if delivery.ID < 1 || delivery.TaskID != 0 && delivery.TaskID != task.ID || delivery.PRURL == "" {
				return fmt.Errorf("invalid delivery in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO deliveries(id,task_id,repo,pr_url,steward,origin,created_at) VALUES(?,?,?,?,?,?,?)`, delivery.ID, task.ID, delivery.Repo, delivery.PRURL, delivery.Steward, delivery.Origin, delivery.CreatedAt); err != nil {
				return err
			}
			restoredDeliveries[delivery.ID] = true
		}
		for _, operation := range snapshot.DeliveryOperations {
			if !restoredDeliveries[operation.DeliveryID] {
				return fmt.Errorf("steward operation in snapshot for t%d has no delivery", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO delivery_operations(id,delivery_id,operation,actor,actor_pane,head_sha,subject,baseline,outcome,detail,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, operation.ID, operation.DeliveryID, operation.Operation, operation.Actor, operation.ActorPane, operation.HeadSHA, operation.Subject, operation.Baseline, operation.Outcome, operation.Detail, operation.CreatedAt, operation.UpdatedAt); err != nil {
				return err
			}
		}
		for _, change := range snapshot.TargetChanges {
			if change.TaskID != 0 && change.TaskID != task.ID {
				return fmt.Errorf("target branch change in snapshot for t%d belongs to Task %d", task.Seq, change.TaskID)
			}
			if change.ProjectID != 0 && change.ProjectID != task.ProjectID {
				return fmt.Errorf("target branch change in snapshot for t%d belongs to Project %d", task.Seq, change.ProjectID)
			}
			if change.SourceTaskID == 0 || change.FromBranch == "" || change.ToBranch == "" {
				return fmt.Errorf("invalid target branch change in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_target_changes(id,project_id,task_id,repo,source_task_id,from_branch,to_branch,pr_url,status,error,created_at,completed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, change.ID, task.ProjectID, task.ID, change.Repo, change.SourceTaskID, change.FromBranch, change.ToBranch, change.PRURL, change.Status, change.Error, change.CreatedAt, change.CompletedAt); err != nil {
				return err
			}
		}
		for _, identity := range snapshot.LaunchIdentities {
			if identity.TaskID != 0 && identity.TaskID != task.ID {
				return fmt.Errorf("Task launch identity in snapshot for t%d belongs to Task %d", task.Seq, identity.TaskID)
			}
			if identity.LaunchNumber < 1 || identity.LaunchNumber > task.Launches {
				return fmt.Errorf("invalid launch number %d in snapshot for t%d", identity.LaunchNumber, task.Seq)
			}
			modelKnown := identity.ModelKnown && strings.TrimSpace(identity.ConfiguredModel) != ""
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_launch_identities(task_id,launch_number,profile_name,configured_model,model_known,plan_revision) VALUES(?,?,?,?,?,?)`, task.ID, identity.LaunchNumber, identity.Profile, identity.ConfiguredModel, modelKnown, identity.PlanRevision); err != nil {
				return err
			}
		}
		for _, target := range snapshot.ReviewTargets {
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_targets(task_id,repository,commit_sha) VALUES(?,?,?)`, task.ID, target.Repository, target.Commit); err != nil {
				return fmt.Errorf("rebuild t%d review target: %w", task.Seq, err)
			}
		}
		if verdict := snapshot.ReviewVerdict; verdict != nil {
			encodedTargets, err := json.Marshal(verdict.Targets)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_verdicts(task_id,signal_id,verdict,report_sha256,targets_json,launch_number,profile_name,configured_model,model_known,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
				task.ID, verdict.SignalID, verdict.Verdict, verdict.ReportSHA256, string(encodedTargets), verdict.Reviewer.LaunchNumber, verdict.Reviewer.Profile, verdict.Reviewer.ConfiguredModel, verdict.Reviewer.ModelKnown, verdict.CreatedAt); err != nil {
				return fmt.Errorf("rebuild t%d review verdict: %w", task.Seq, err)
			}
		}
		for _, receipt := range snapshot.ReviewReceipts {
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_receipts(task_id,repository,run_id,head_sha,review_status,reviewer_profile,reviewer_model,report_sha256,receipt_sha256,observed_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
				task.ID, receipt.Repository, receipt.RunID, receipt.HeadSHA, receipt.ReviewStatus, receipt.ReviewerProfile, receipt.ReviewerModel, receipt.ReportSHA256, receipt.ReceiptSHA256, receipt.ObservedAt); err != nil {
				return fmt.Errorf("rebuild t%d review receipt: %w", task.Seq, err)
			}
		}
		for _, round := range snapshot.ReviewRounds {
			if round.ChangeTaskID != 0 && round.ChangeTaskID != task.ID {
				return fmt.Errorf("review round in snapshot for t%d belongs to Task %d", task.Seq, round.ChangeTaskID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_rounds(ship_task_id,round,review_task_id,repository,scope_kind,scope_base_sha,head_sha,target_commit_sha,baseline_tree,delta_sha256,conflicted_paths_json,status,verdict,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				task.ID, round.Round, round.ReviewTaskID, round.Repository, round.ScopeKind, round.ScopeBaseSHA, round.HeadSHA, round.TargetCommitSHA, round.BaselineTree, round.DeltaSHA256, round.ConflictedPaths, round.Status, nullableText(round.Verdict), round.CreatedAt); err != nil {
				return fmt.Errorf("rebuild t%d review round: %w", task.Seq, err)
			}
		}
		for _, pattern := range snapshot.ReviewPatterns {
			if pattern.ChangeTaskID != 0 && pattern.ChangeTaskID != task.ID {
				return fmt.Errorf("review pattern in snapshot for t%d belongs to Task %d", task.Seq, pattern.ChangeTaskID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_patterns(id,ship_task_id,seq,key,title,rule,root_cause,fix_guidance,merged_into,created_round) VALUES(?,?,?,?,?,?,?,?,?,?)`,
				pattern.ID, task.ID, pattern.Seq, pattern.Key, pattern.Title, pattern.Rule, pattern.RootCause, pattern.FixGuidance, nullableID(pattern.MergedInto), pattern.CreatedRound); err != nil {
				return fmt.Errorf("rebuild t%d review pattern: %w", task.Seq, err)
			}
		}
		for _, finding := range snapshot.ReviewFindings {
			if finding.ChangeTaskID != 0 && finding.ChangeTaskID != task.ID {
				return fmt.Errorf("review finding in snapshot for t%d belongs to Task %d", task.Seq, finding.ChangeTaskID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_findings(id,ship_task_id,seq,pattern_id,fingerprint,round,repository,path,symbol,excerpt,line_at_report,head_sha,severity,origin,in_scope,state,follow_up_url,inherited_from) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				finding.ID, task.ID, finding.Seq, finding.PatternID, finding.Fingerprint, finding.Round, finding.Repository, finding.Path, finding.Symbol, finding.Excerpt, finding.LineAtReport, finding.HeadSHA, finding.Severity, finding.Origin, finding.InScope, finding.State, finding.FollowUpURL, nullableID(finding.InheritedFrom)); err != nil {
				return fmt.Errorf("rebuild t%d review finding: %w", task.Seq, err)
			}
		}
		for _, event := range snapshot.ReviewFindingEvents {
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_finding_events(id,finding_id,round,event,actor,note,user_quote,at) VALUES(?,?,?,?,?,?,?,?)`,
				event.ID, event.FindingID, event.Round, event.Event, event.Actor, event.Note, event.UserQuote, event.At); err != nil {
				return fmt.Errorf("rebuild t%d review finding event: %w", task.Seq, err)
			}
		}
		for _, pattern := range snapshot.ProviderFindingPatterns {
			if pattern.TaskID != 0 && pattern.TaskID != task.ID {
				return fmt.Errorf("provider finding pattern in snapshot for t%d belongs to Task %d", task.Seq, pattern.TaskID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO provider_finding_patterns(task_id,seq,key,title,rule,fix_guidance) VALUES(?,?,?,?,?,?)`, task.ID, pattern.Seq, pattern.Key, pattern.Title, pattern.Rule, pattern.FixGuidance); err != nil {
				return fmt.Errorf("rebuild t%d provider finding pattern: %w", task.Seq, err)
			}
		}
		for _, finding := range snapshot.ProviderFindings {
			if finding.TaskID != 0 && finding.TaskID != task.ID {
				return fmt.Errorf("provider finding in snapshot for t%d belongs to Task %d", task.Seq, finding.TaskID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO provider_findings(id,verdict_id,task_id,provider,repo,head_sha,finding_key,pattern_seq,path,line,excerpt,severity,origin,state) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, finding.ID, finding.VerdictID, task.ID, finding.Provider, finding.Repository, finding.HeadSHA, finding.Key, finding.PatternSeq, finding.Path, finding.Line, finding.Excerpt, finding.Severity, finding.Origin, finding.State); err != nil {
				return fmt.Errorf("rebuild t%d provider finding: %w", task.Seq, err)
			}
		}
		for _, event := range snapshot.ProviderFindingEvents {
			if _, err := tx.ExecContext(ctx, `INSERT INTO provider_finding_events(id,finding_id,event,note,at) VALUES(?,?,?,?,?)`, event.ID, event.FindingID, event.Event, event.Note, event.At); err != nil {
				return fmt.Errorf("rebuild t%d provider finding event: %w", task.Seq, err)
			}
		}
		for _, carry := range snapshot.ReviewCarries {
			if carry.ChangeTaskID != 0 && carry.ChangeTaskID != task.ID {
				return fmt.Errorf("review carry in snapshot for t%d belongs to Task %d", task.Seq, carry.ChangeTaskID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_carries(ship_task_id,repository,from_head,to_head,target_commit_sha,tree,created_at) VALUES(?,?,?,?,?,?,?)`,
				task.ID, carry.Repository, carry.FromHead, carry.ToHead, carry.TargetCommitSHA, carry.Tree, carry.CreatedAt); err != nil {
				return fmt.Errorf("rebuild t%d review carry: %w", task.Seq, err)
			}
		}
		if grant := snapshot.ReviewCapGrant; grant != nil {
			if grant.TaskID != task.ID {
				return fmt.Errorf("review cap grant belongs to another Task")
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_cap_grants(task_id,decision_id,round,result_json,created_at) VALUES(?,?,?,?,?)`, task.ID, grant.DecisionID, grant.Round, grant.ResultJSON, grant.CreatedAt); err != nil {
				return err
			}
		}
		for _, disposition := range snapshot.ReviewDispositions {
			if disposition.Actor == "" {
				disposition.Actor = "user"
			}
			if disposition.ChangeTaskID != 0 && disposition.ChangeTaskID != task.ID {
				return fmt.Errorf("review disposition in snapshot for t%d belongs to Task %d", task.Seq, disposition.ChangeTaskID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO review_dispositions(id,ship_task_id,head_sha,decision_id,user_quote,at,actor,reason) VALUES(?,?,?,?,?,?,?,?)`,
				disposition.ID, task.ID, disposition.HeadSHA, nullableID(disposition.DecisionID), disposition.UserQuote, disposition.At, disposition.Actor, disposition.Reason); err != nil {
				return fmt.Errorf("rebuild t%d review disposition: %w", task.Seq, err)
			}
		}
		for _, fixRound := range snapshot.ValidationFixRounds {
			if fixRound.ChangeTaskID != 0 && fixRound.ChangeTaskID != task.ID {
				return fmt.Errorf("validation fix round in snapshot for t%d belongs to Task %d", task.Seq, fixRound.ChangeTaskID)
			}
			memberHeads, err := marshalValidationMemberHeads(fixRound.MemberHeads)
			if err != nil {
				return fmt.Errorf("rebuild t%d validation fix round: %w", task.Seq, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO validation_fix_rounds(id,ship_task_id,kind,seq,expected_base_head,dedupe_key,message_id,created_at,member_heads_json) VALUES(?,?,?,?,?,?,?,?,?)`,
				fixRound.ID, task.ID, fixRound.Kind, fixRound.Seq, fixRound.ExpectedBaseHead, fixRound.DedupeKey, fixRound.MessageID, fixRound.CreatedAt, memberHeads); err != nil {
				return fmt.Errorf("rebuild t%d validation fix round: %w", task.Seq, err)
			}
		}
		for _, finding := range snapshot.FixRoundProviderFindings {
			if _, err := tx.ExecContext(ctx, `INSERT INTO fix_round_provider_findings(fix_round_id,finding_id,pattern_seq) VALUES(?,?,?)`, finding.FixRoundID, finding.FindingID, finding.PatternSeq); err != nil {
				return fmt.Errorf("rebuild t%d provider finding fix-round binding: %w", task.Seq, err)
			}
		}
		for _, candidate := range snapshot.ValidationCandidates {
			if candidate.TaskID != 0 && candidate.TaskID != task.ID {
				return fmt.Errorf("validation candidate in snapshot for t%d belongs to Task %d", task.Seq, candidate.TaskID)
			}
			if candidate.ID < 1 || candidate.Generation < 1 || candidate.SubmittedSHA == "" || candidate.CandidateSHA == "" || candidate.TargetSHA == "" || candidate.RefName == "" || candidate.WorktreePath == "" {
				return fmt.Errorf("invalid validation candidate in snapshot for t%d", task.Seq)
			}
			refresh := 0
			if candidate.Refresh {
				refresh = 1
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO validation_candidates(id,task_id,repo,generation,submitted_sha,candidate_sha,target_sha,expected_remote_sha,observed_author_sha,ref_name,worktree_path,state,promoted_sha,summary,verification,proof,risk,refresh,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				candidate.ID, task.ID, candidate.Repo, candidate.Generation, candidate.SubmittedSHA, candidate.CandidateSHA, candidate.TargetSHA, candidate.ExpectedRemoteSHA, candidate.ObservedAuthorSHA, candidate.RefName, candidate.WorktreePath, candidate.State, candidate.PromotedSHA, candidate.Summary, candidate.Verification, candidate.Proof, candidate.Risk, refresh, candidate.CreatedAt, candidate.UpdatedAt); err != nil {
				return fmt.Errorf("rebuild t%d validation candidate: %w", task.Seq, err)
			}
		}
		for _, stage := range snapshot.ValidationStages {
			if stage.TaskID != 0 && stage.TaskID != task.ID || stage.ID < 1 || stage.CandidateID < 1 || !validValidationSHA(stage.CandidateSHA) || !validValidationSHA(stage.TargetSHA) || len(stage.ConfigSHA256) != 64 {
				return fmt.Errorf("invalid validation stage result in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO validation_stage_results(id,task_id,candidate_id,repo,stage,candidate_sha,target_sha,config_sha256,status,summary,evidence,coverage,invalidated_by_sha,invalidated_from_status,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				stage.ID, task.ID, stage.CandidateID, stage.Repo, stage.Stage, stage.CandidateSHA, stage.TargetSHA, stage.ConfigSHA256, stage.Status, stage.Summary, stage.Evidence, stage.Coverage, stage.InvalidatedSHA, stage.InvalidatedFromStatus, stage.CreatedAt); err != nil {
				return fmt.Errorf("rebuild t%d validation stage: %w", task.Seq, err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO transitions(task_id,from_state,to_state,source,note,at) VALUES(?,?,?,?,?,?)`, task.ID, "", task.State, "cli", "Rebuilt from atomic Task snapshot", task.UpdatedAt); err != nil {
			return err
		}
		if snapshot.WorkerTurnToken != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_turn_tokens(task_id,token,updated_at) VALUES(?,?,?)`, task.ID, snapshot.WorkerTurnToken, task.UpdatedAt); err != nil {
				return err
			}
		}
		for _, review := range snapshot.ReportReviews {
			reviewerSnapshot, exists := snapshotTasks[review.ReviewTaskID]
			if review.ReportTaskID != task.ID || task.Type != "research" || review.ID < 1 || review.ReviewTaskID < 1 || review.ReportDigest == "" || review.ReportDigest != task.ReportDigest || review.ReviewerLaunch < 1 || review.RecordedAt == 0 || review.Verdict != "pass" && review.Verdict != "changes_requested" && review.Verdict != "inconclusive" {
				return fmt.Errorf("invalid Report review in snapshot for t%d", task.Seq)
			}
			if !exists || reviewerSnapshot.Task.ProjectID != task.ProjectID || reviewerSnapshot.Task.Type != "review" || reviewerSnapshot.Task.ReviewsTaskID != task.ID || reviewerSnapshot.Task.Launches < review.ReviewerLaunch {
				return fmt.Errorf("report review in snapshot for t%d does not match its completed Review Task", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO report_reviews(id,report_task_id,review_task_id,report_digest,verdict,reviewer_launch,recorded_at) VALUES(?,?,?,?,?,?,?)`, review.ID, task.ID, review.ReviewTaskID, review.ReportDigest, review.Verdict, review.ReviewerLaunch, review.RecordedAt); err != nil {
				return err
			}
		}
		if acceptance := snapshot.ReportAcceptance; acceptance != nil {
			validSource := acceptance.RecordedBy == "user" && acceptance.Provenance == "user-command" || acceptance.RecordedBy == "lead" && acceptance.Provenance == "lead-quote" && strings.TrimSpace(acceptance.UserQuote) != ""
			if acceptance.ReportTaskID != task.ID || task.Type != "research" || task.ReportKind != "spec" && task.ReportKind != "tickets" || task.State != StateTornDown || acceptance.ReportDigest == "" || acceptance.ReportDigest != task.ReportDigest || task.ReportManifestJSON == "" || acceptance.AcceptedBy != "user" || !validSource || acceptance.AcceptedAt == 0 {
				return fmt.Errorf("invalid Report acceptance in snapshot for t%d", task.Seq)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO report_acceptances(report_task_id,report_digest,accepted_by,recorded_by,provenance,user_quote,accepted_at) VALUES(?,?,?,?,?,?,?)`, task.ID, acceptance.ReportDigest, acceptance.AcceptedBy, acceptance.RecordedBy, acceptance.Provenance, acceptance.UserQuote, acceptance.AcceptedAt); err != nil {
				return err
			}
		}
		for _, repo := range snapshot.TaskRepos {
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_repos(task_id,repo,worktree_path,base_ref,target_branch,landing_mode,state,gated_sha,pr_url,landed_ref,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, task.ID, repo.Repo, repo.WorktreePath, repo.BaseRef, repo.TargetBranch, repo.MergeMode, repo.State, repo.GatedSHA, repo.PRURL, repo.MergedRef, task.UpdatedAt); err != nil {
				return err
			}
		}
		for _, failure := range snapshot.PRWatchFailures {
			if failure.ProjectID != 0 && failure.ProjectID != task.ProjectID || failure.TaskID != 0 && failure.TaskID != task.ID || failure.PRURL == "" || failure.ConsecutiveFailures < 0 {
				return fmt.Errorf("invalid PR watch failure in snapshot for t%d", task.Seq)
			}
			currentPRURL := task.PRURL
			if failure.Repo != "" {
				currentPRURL = ""
				for _, repo := range snapshot.TaskRepos {
					if repo.Repo == failure.Repo {
						currentPRURL = repo.PRURL
						break
					}
				}
			}
			if currentPRURL != failure.PRURL {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO pr_task_watch_failures(project_id,task_id,repo,pr_url,consecutive_failures,last_error,updated_at) VALUES(?,?,?,?,?,?,?)`, task.ProjectID, task.ID, failure.Repo, failure.PRURL, failure.ConsecutiveFailures, failure.LastError, failure.UpdatedAt); err != nil {
				return fmt.Errorf("rebuild t%d PR watch failure: %w", task.Seq, err)
			}
		}
	}
	for projectID, state := range projectStates {
		for _, sandbox := range state.Sandboxes {
			if _, err := tx.ExecContext(ctx, `INSERT INTO mounts(id,project_id,n,path,state,task_id,acquired_at,released_at) VALUES(?,?,?,?,?,?,?,?)`,
				sandbox.ID, sandbox.ProjectID, sandbox.Number, sandbox.Path, sandbox.State, nullableID(sandbox.TaskID), sandbox.AcquiredAt, sandbox.ReleasedAt); err != nil {
				return err
			}
		}
		for _, lease := range state.ResourceLeases {
			if lease.ID < 1 || lease.OwnerProjectID != projectID || lease.CustodyToken == "" {
				return fmt.Errorf("invalid resource lease in Project %d snapshot", projectID)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO resource_leases(id,resource_type,scope_root,scope_path,owner_project_id,owner_task_id,owner,source_key,custody_token,intent_id,mount_id,owner_pid,owner_boot_id,owner_start_time,custody,acquired_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				lease.ID, lease.ResourceType, lease.ScopeRoot, lease.ScopePath, lease.OwnerProjectID, nullableID(lease.OwnerTaskID), lease.Owner, lease.SourceKey, lease.CustodyToken, lease.IntentID, nullableID(lease.SandboxID), lease.OwnerPID, lease.OwnerBootID, lease.OwnerStartTime, lease.Custody, lease.AcquiredAt); err != nil {
				return err
			}
		}
		for _, decision := range state.Decisions {
			if decision.AnswerActor == "" {
				decision.AnswerActor = "user"
			}
			options, err := json.Marshal(decision.Options)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO decisions(id,project_id,task_id,origin,question,options_json,answer,user_quote,created_at,answered_at,kind,task_launches,obsolete_at,obsolete_reason,answer_actor,answer_reason) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				decision.ID, decision.ProjectID, decision.TaskID, decision.Origin, decision.Question, string(options), decision.Answer, decision.UserQuote,
				decision.CreatedAt, decision.AnsweredAt, decision.Kind, decision.TaskLaunches, decision.ObsoleteAt, decision.ObsoleteReason, decision.AnswerActor, decision.AnswerReason); err != nil {
				return err
			}
			if len(decision.Evidence) > 0 {
				if _, err := tx.ExecContext(ctx, `INSERT INTO decision_evidence(decision_id,evidence,digest) VALUES(?,?,?)`, decision.ID, decision.Evidence, decision.EvidenceDigest); err != nil {
					return err
				}
			}
		}
		for _, notice := range state.Notices {
			if _, err := tx.ExecContext(ctx, `INSERT INTO notices(id,project_id,task_id,kind,summary,data_json,created_at,delivered_at,acked_at,command_notified_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
				notice.ID, notice.ProjectID, nullableID(notice.TaskID), notice.Kind, notice.Summary, notice.DataJSON, notice.CreatedAt,
				nullableTime(notice.DeliveredAt), nullableTime(notice.AckedAt), notice.CommandNotifiedAt); err != nil {
				return err
			}
		}
		if state.CapturedAt > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO decision_notice_cursors(project_id,last_notice_id) VALUES(?,?)`, projectID, state.DecisionNoticeCursor); err != nil {
				return err
			}
		}
	}
	for projectID, snapshot := range deliverySnapshots {
		project := projects[projectID]
		if err := db.RestoreNoticeDeliverySnapshot(ctx, tx, snapshot, project, projectStates[projectID].CapturedAt); err != nil {
			return fmt.Errorf("restore Notice delivery snapshot for Project %d: %w", projectID, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS greenhouse_review_requests_no_delete BEFORE DELETE ON greenhouse_review_requests BEGIN SELECT RAISE(ABORT, 'Greenhouse review request is insert-only'); END`); err != nil {
		return err
	}
	return tx.Commit()
}

func nullableTime(value int64) sql.NullInt64 {
	if value == 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: value, Valid: true}
}

func nullableText(value string) any {
	if value == "" {
		return nil
	}
	return value
}
