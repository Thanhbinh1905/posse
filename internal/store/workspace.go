package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Project kinds. A repo Project is one Git repository; a workspace Project is a
// plain folder whose direct child repositories are its members; a directory
// Project is a folder without Git that admits no Tasks.
const (
	ProjectKindRepo      = "repo"
	ProjectKindWorkspace = "workspace"
	ProjectKindDirectory = "directory"
)

// Member repository states. A member that disappears from the workspace folder
// is kept as missing because Tasks may still reference it.
const (
	RepoActive  = "active"
	RepoMissing = "missing"
)

// Task member states. A member without commits ahead of its base is unchanged
// and never Merges; the others record a merge head (local) or enter merging (pr) -> merged.
const (
	TaskRepoOpen      = "open"
	TaskRepoUnchanged = "unchanged"
	TaskRepoGated     = "gated"
	TaskRepoMerge     = "merging"
	TaskRepoMerged    = "merged"
)

type ProjectRepo struct {
	ID            int64  `toml:"id"`
	ProjectID     int64  `toml:"project_id"`
	Name          string `toml:"name"`
	Path          string `toml:"path"` // relative to the Project root
	DefaultBranch string `toml:"default_branch"`
	Status        string `toml:"status"`
	OriginHost    string `toml:"origin_host"`
}

type RepoWatchState struct {
	CheckoutCheckedAt int64
	CheckoutStatus    string
	CheckoutReason    string
}

type TaskRepo struct {
	ID           int64  `toml:"id"`
	TaskID       int64  `toml:"task_id"`
	Repo         string `toml:"repo"`
	WorktreePath string `toml:"worktree_path"`
	BaseRef      string `toml:"base_ref"`
	TargetBranch string `toml:"target_branch"`
	MergeMode    string `toml:"landing_mode"`
	State        string `toml:"state"`
	GatedSHA     string `toml:"gated_sha"`
	PRURL        string `toml:"pr_url"`
	MergedRef    string `toml:"landed_ref"`
}

func (p Project) HasMembers() bool {
	return p.Kind == ProjectKindRepo || p.Kind == ProjectKindWorkspace
}
func (p Project) IsDirectory() bool { return p.Kind == ProjectKindDirectory }

// CreateDirectoryProject registers an explicit local folder without Git metadata.
func (db *DB) CreateDirectoryProject(ctx context.Context, name, root string) (Project, error) {
	now := time.Now().UnixMilli()
	result, err := db.ExecContext(ctx, `INSERT INTO projects(name, root, kind, status, created_at, last_activity_at) VALUES (?, ?, ?, 'active', ?, ?)`, name, root, ProjectKindDirectory, now, now)
	if err != nil {
		return Project{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return Project{}, err
	}
	project := Project{ID: id, Name: name, Root: root, Kind: ProjectKindDirectory, Status: "active", CreatedAt: now, LastActivityAt: now}
	return project, nil
}

// CreateWorkspaceProject registers a workspace Project and its members in one transaction.
func (db *DB) CreateWorkspaceProject(ctx context.Context, name, root string, repos []ProjectRepo) (Project, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return Project{}, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `INSERT INTO projects(name, root, kind, status, created_at, last_activity_at) VALUES (?, ?, ?, 'active', ?, ?)`, name, root, ProjectKindWorkspace, now, now)
	if err != nil {
		return Project{}, err
	}
	id, err := result.LastInsertId()
	if err != nil {
		return Project{}, err
	}
	for _, repo := range repos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO members(project_id, name, path, default_branch, status, created_at, updated_at, origin_host) VALUES (?, ?, ?, ?, 'active', ?, ?, ?)`, id, repo.Name, repo.Path, repo.DefaultBranch, now, now, repo.OriginHost); err != nil {
			return Project{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return Project{}, err
	}
	project := Project{ID: id, Name: name, Root: root, Kind: ProjectKindWorkspace, Status: "active", CreatedAt: now, LastActivityAt: now}
	return project, nil
}

// PromoteDirectoryProject gives a Directory Project the kind and members its
// folder has now. It changes nothing when the Project is no longer a Directory.
func (db *DB) PromoteDirectoryProject(ctx context.Context, projectID int64, kind string, repos []ProjectRepo) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE projects SET kind=? WHERE id=? AND kind=?`, kind, projectID, ProjectKindDirectory)
	if err != nil {
		return err
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return err
	}
	now := time.Now().UnixMilli()
	for _, repo := range repos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO members(project_id, name, path, default_branch, status, created_at, updated_at, origin_host) VALUES (?, ?, ?, ?, 'active', ?, ?, ?)`, projectID, repo.Name, repo.Path, repo.DefaultBranch, now, now, repo.OriginHost); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ProjectRepos lists a Project's members by name, including missing ones.
func (db *DB) ProjectRepos(ctx context.Context, projectID int64) ([]ProjectRepo, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, project_id, name, path, default_branch, status, origin_host FROM members WHERE project_id=? ORDER BY name`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	repos := []ProjectRepo{}
	for rows.Next() {
		var repo ProjectRepo
		if err := rows.Scan(&repo.ID, &repo.ProjectID, &repo.Name, &repo.Path, &repo.DefaultBranch, &repo.Status, &repo.OriginHost); err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}

// SyncProjectRepos makes the stored members match a fresh scan: new members are
// added, known ones refreshed and reactivated, and absent ones marked missing.
func (db *DB) SyncProjectRepos(ctx context.Context, projectID int64, scanned []ProjectRepo) error {
	return db.syncProjectRepos(ctx, projectID, scanned, false)
}

func (db *DB) AddProjectRepos(ctx context.Context, projectID int64, scanned []ProjectRepo) error {
	return db.syncProjectRepos(ctx, projectID, scanned, true)
}

func (db *DB) syncProjectRepos(ctx context.Context, projectID int64, scanned []ProjectRepo, addOnly bool) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	seen := map[string]bool{}
	for _, repo := range scanned {
		seen[repo.Name] = true
		if _, err := tx.ExecContext(ctx, `INSERT INTO members(project_id, name, path, default_branch, status, created_at, updated_at, origin_host) VALUES (?, ?, ?, ?, 'active', ?, ?, ?)
ON CONFLICT(project_id, name) DO UPDATE SET path=excluded.path, default_branch=CASE WHEN ? THEN members.default_branch ELSE excluded.default_branch END, origin_host=excluded.origin_host, status='active', updated_at=excluded.updated_at WHERE NOT ? OR members.status='missing'`, projectID, repo.Name, repo.Path, repo.DefaultBranch, now, now, repo.OriginHost, addOnly, addOnly); err != nil {
			return err
		}
	}
	if addOnly {
		return tx.Commit()
	}
	rows, err := tx.QueryContext(ctx, `SELECT name FROM members WHERE project_id=? AND status='active'`, projectID)
	if err != nil {
		return err
	}
	var gone []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if !seen[name] {
			gone = append(gone, name)
		}
	}
	rows.Close()
	for _, name := range gone {
		if _, err := tx.ExecContext(ctx, `UPDATE members SET status='missing', updated_at=? WHERE project_id=? AND name=?`, now, projectID, name); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CreateTaskRepos records the members a workspace Task touches.
func (db *DB) CreateTaskRepos(ctx context.Context, taskID int64, repos []TaskRepo) error {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	for _, repo := range repos {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_members(task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, updated_at) VALUES (?, ?, ?, ?, ?, ?, 'open', ?)
ON CONFLICT(task_id, repo) DO UPDATE SET worktree_path=excluded.worktree_path, base_ref=excluded.base_ref, target_branch=excluded.target_branch, landing_mode=excluded.landing_mode, updated_at=excluded.updated_at`, taskID, repo.Repo, repo.WorktreePath, repo.BaseRef, repo.TargetBranch, repo.MergeMode, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) TaskRepos(ctx context.Context, taskID int64) ([]TaskRepo, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, task_id, repo, worktree_path, base_ref, target_branch, landing_mode, state, gated_sha, pr_url, landed_ref FROM task_members WHERE task_id=? ORDER BY repo`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	repos := []TaskRepo{}
	for rows.Next() {
		var repo TaskRepo
		if err := rows.Scan(&repo.ID, &repo.TaskID, &repo.Repo, &repo.WorktreePath, &repo.BaseRef, &repo.TargetBranch, &repo.MergeMode, &repo.State, &repo.GatedSHA, &repo.PRURL, &repo.MergedRef); err != nil {
			return nil, err
		}
		repos = append(repos, repo)
	}
	return repos, rows.Err()
}

// UpdateTaskRepo stores one member's merging progress.
func (db *DB) UpdateTaskRepo(ctx context.Context, repo TaskRepo) error {
	result, err := db.ExecContext(ctx, `UPDATE task_members SET state=?, gated_sha=?, pr_url=?, landed_ref=?, updated_at=? WHERE task_id=? AND repo=?`, repo.State, repo.GatedSHA, repo.PRURL, repo.MergedRef, time.Now().UnixMilli(), repo.TaskID, repo.Repo)
	if err != nil {
		return err
	}
	if changed, _ := result.RowsAffected(); changed != 1 {
		return sql.ErrNoRows
	}
	return nil
}

// LatestMemberPRObservation is the last observation of one member's pull request.
func (db *DB) LatestMemberPRObservation(ctx context.Context, taskID int64, repo string) (PRObservation, error) {
	var observation PRObservation
	err := db.QueryRowContext(ctx, `SELECT id, project_id, task_id, pr_url, head_sha, state, checks, review, mergeable, merge_commit, merged_into, observed_at FROM deliveries WHERE task_id=? AND repo=? ORDER BY id DESC LIMIT 1`, taskID, repo).
		Scan(&observation.ID, &observation.ProjectID, &observation.TaskID, &observation.PRURL, &observation.HeadSHA, &observation.State, &observation.Checks, &observation.Review, &observation.Mergeable, &observation.MergeCommit, &observation.MergedInto, &observation.ObservedAt)
	return observation, err
}

// MemberPREffect is what one observation of a member's pull request changes.
type MemberPREffect struct {
	Notices       []Notice
	RepoState     string // TaskRepoMerged, TaskRepoOpen or "" for no change
	MergedRef     string
	WorkerMessage string
}

// RecordMemberPRObservation stores the observation of a member's pull request,
// its once-keyed Notices and the member's new state in one transaction, then
// settles the Task: merged once every changed member has Merged, done when a
// member's pull request closed without merging.
func (db *DB) RecordMemberPRObservation(ctx context.Context, repo string, observation PRObservation, effect MemberPREffect) (bool, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var currentPRURL, currentRepoState string
	if err := tx.QueryRowContext(ctx, `SELECT pr_url,state FROM task_members WHERE task_id=? AND repo=?`, observation.TaskID, repo).Scan(&currentPRURL, &currentRepoState); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var taskType string
	var done bool
	if err := tx.QueryRowContext(ctx, `SELECT type, `+currentDoneSQL+` FROM tasks t WHERE id=? AND project_id=?`, observation.TaskID, observation.ProjectID).Scan(&taskType, &done); err != nil {
		return false, err
	}
	if currentPRURL != observation.PRURL || currentRepoState == TaskRepoMerged {
		return false, nil
	}
	changed, err := recordPRObservationTx(ctx, tx, repo, observation, effect.Notices, taskType, done, effect.WorkerMessage)
	if err != nil {
		return false, err
	}
	if effect.RepoState != "" {
		now := time.Now().UnixMilli()
		switch effect.RepoState {
		case TaskRepoMerged:
			_, err = tx.ExecContext(ctx, `UPDATE task_members SET state=?, landed_ref=?, updated_at=? WHERE task_id=? AND repo=? AND state IN ('merging','open','gated','unchanged')`, TaskRepoMerged, effect.MergedRef, now, observation.TaskID, repo)
		case TaskRepoOpen:
			_, err = tx.ExecContext(ctx, `UPDATE task_members SET state=?, gated_sha='', updated_at=? WHERE task_id=? AND repo=? AND state=?`, TaskRepoOpen, now, observation.TaskID, repo, TaskRepoMerge)
		}
		if err != nil {
			return false, err
		}
		if _, err = settleWorkspaceTaskTx(ctx, tx, observation.TaskID, effect.RepoState == TaskRepoOpen); err != nil {
			return false, err
		}
		changed = true
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if !changed {
		return false, nil
	}
	return true, nil
}

// SettleWorkspaceTask moves a merging workspace Task to merged once every changed
// member has Merged. It reports whether the Task moved.
func (db *DB) SettleWorkspaceTask(ctx context.Context, taskID int64) (bool, error) {
	tx, err := db.beginTxWithRetry(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	moved, err := settleWorkspaceTaskTx(ctx, tx, taskID, false)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if moved {
		return true, nil
	}
	return false, nil
}

func settleWorkspaceTaskTx(ctx context.Context, tx *writeTx, taskID int64, reopen bool) (bool, error) {
	var state State
	if err := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id=?`, taskID).Scan(&state); err != nil {
		return false, err
	}
	if state == StateClosed {
		return false, nil
	}
	if reopen {
		return true, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT state, landed_ref FROM task_members WHERE task_id=? ORDER BY repo`, taskID)
	if err != nil {
		return false, err
	}
	merged := 0
	for rows.Next() {
		var repoState, ref string
		if err := rows.Scan(&repoState, &ref); err != nil {
			rows.Close()
			return false, err
		}
		switch repoState {
		case TaskRepoUnchanged:
		case TaskRepoMerged:
			if ref != "" {
				merged++
			}
		default:
			rows.Close()
			return false, nil
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	return merged > 0, nil
}
