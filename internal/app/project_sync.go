package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"golang.org/x/sys/unix"
)

type projectSyncResult struct {
	Status        string
	UpstreamHead  string
	CommitsBehind int
	Reason        string
	Err           error
}

func (s *Service) syncTaskTarget(ctx context.Context, db *store.DB, project store.Project, task store.Task) (projectSyncResult, error) {
	members, err := db.TaskRepos(ctx, task.ID)
	if err != nil {
		return projectSyncResult{}, err
	}
	for _, member := range members {
		target, err := projectTarget(ctx, db, project, member.Repo)
		if err != nil {
			return projectSyncResult{}, err
		}
		baseBranch := target.DefaultBranch
		target.DefaultBranch = defaultValue(member.TargetBranch, baseBranch)
		if target.DefaultBranch == baseBranch {
			continue
		}
		result, err := s.syncRepository(ctx, db, project, target, time.Now(), true)
		if err != nil || result.Err != nil || result.Status != "current" {
			return result, err
		}
	}
	return projectSyncResult{Status: "current"}, nil
}

func (s *Service) syncProjectRoot(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool) (projectSyncResult, error) {
	results, err := s.syncProjectRepos(ctx, db, project, cfg, force)
	if err != nil || len(results) == 0 {
		return projectSyncResult{Status: "current"}, err
	}
	for _, result := range results {
		if result.Err != nil || result.Status == "root_behind" {
			return result.projectSyncResult, nil
		}
	}
	return results[0].projectSyncResult, nil
}

type repoSyncResult struct {
	Repo string
	projectSyncResult
}

const (
	syncLockNoticeAfter   = time.Minute
	syncLockCheckInterval = time.Second
)

type syncLockSkip struct {
	started time.Time
	timer   *time.Timer
	raised  bool
}

func repositorySyncKey(project store.Project, target repoTarget) string {
	return fmt.Sprintf("sync:%d:%s", project.ID, target.Name)
}

func (s *Service) reportLongHeldSyncLock(ctx context.Context, db *store.DB, project store.Project, lockPath string, now time.Time) error {
	s.maintenanceMu.Lock()
	if s.syncLockSkips == nil {
		s.syncLockSkips = make(map[string]*syncLockSkip)
	}
	skip, found := s.syncLockSkips[lockPath]
	if !found {
		skip = &syncLockSkip{started: now}
		s.syncLockSkips[lockPath] = skip
		skip.timer = time.AfterFunc(syncLockCheckInterval, func() {
			s.checkLongHeldSyncLock(db, project, lockPath, skip)
		})
	}
	raised := skip.raised
	s.maintenanceMu.Unlock()
	if raised || now.Sub(skip.started) < syncLockNoticeAfter {
		return nil
	}
	return s.raiseLongHeldSyncLockNotice(ctx, db, project, lockPath, skip, now)
}

func (s *Service) checkLongHeldSyncLock(db *store.DB, project store.Project, lockPath string, skip *syncLockSkip) {
	s.maintenanceMu.Lock()
	current := s.syncLockSkips[lockPath]
	raised := skip.raised
	s.maintenanceMu.Unlock()
	if current != skip {
		return
	}
	lock, err := acquireFileLockWithin(context.Background(), lockPath, 0)
	if err == nil {
		s.clearSyncLockSkip(lockPath)
		_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		_ = lock.Close()
		return
	}
	if !store.IsBusy(err) {
		s.clearSyncLockSkip(lockPath)
		return
	}
	now := time.Now()
	if !raised && now.Sub(skip.started) >= syncLockNoticeAfter {
		_ = s.raiseLongHeldSyncLockNotice(context.Background(), db, project, lockPath, skip, now)
	}
	s.scheduleSyncLockCheck(db, project, lockPath, skip)
}

func (s *Service) scheduleSyncLockCheck(db *store.DB, project store.Project, lockPath string, skip *syncLockSkip) {
	s.maintenanceMu.Lock()
	if s.syncLockSkips[lockPath] == skip {
		skip.timer = time.AfterFunc(syncLockCheckInterval, func() {
			s.checkLongHeldSyncLock(db, project, lockPath, skip)
		})
	}
	s.maintenanceMu.Unlock()
}

func (s *Service) raiseLongHeldSyncLockNotice(ctx context.Context, db *store.DB, project store.Project, lockPath string, skip *syncLockSkip, now time.Time) error {
	duration := now.Sub(skip.started).Round(time.Second)
	key := fmt.Sprintf("sync_lock:%s:%d", lockPath, skip.started.UnixMilli())
	_, err := db.RaiseNotice(ctx, store.Notice{
		ProjectID: project.ID, Kind: "sync_lock_held",
		Summary:  fmt.Sprintf("Project sync has been skipped for %s because lock file %s is held", duration, lockPath),
		DataJSON: `{}`, CreatedAt: now.UnixMilli(),
	}, key)
	if err == nil {
		s.maintenanceMu.Lock()
		if s.syncLockSkips[lockPath] == skip {
			skip.raised = true
		}
		s.maintenanceMu.Unlock()
	}
	return err
}

func (s *Service) clearSyncLockSkip(lockPath string) {
	s.maintenanceMu.Lock()
	if skip := s.syncLockSkips[lockPath]; skip != nil && skip.timer != nil {
		skip.timer.Stop()
	}
	delete(s.syncLockSkips, lockPath)
	s.maintenanceMu.Unlock()
}

func (s *Service) clearSyncLockSkips() {
	s.maintenanceMu.Lock()
	for lockPath, skip := range s.syncLockSkips {
		if skip.timer != nil {
			skip.timer.Stop()
		}
		delete(s.syncLockSkips, lockPath)
	}
	s.maintenanceMu.Unlock()
}

// syncProjectRepos fast-forwards the default branch of every repository of the
// Project (the Project itself, or each member of a workspace) when that is safe.
func (s *Service) syncProjectRepos(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool) ([]repoSyncResult, error) {
	now := time.Now()
	interval := parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute)
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return nil, err
	}
	results := make([]repoSyncResult, len(targets))
	due := make([]bool, len(targets))
	for index, target := range targets {
		due[index] = force
		if !force {
			repoState, stateErr := db.ProjectRepoWatchState(ctx, project.ID, target.Name)
			if stateErr != nil {
				return nil, stateErr
			}
			due[index] = store.ProjectWatchInterval(repoState.CheckoutCheckedAt, interval, now)
			if !due[index] {
				results[index] = repoSyncResult{Repo: target.Name, projectSyncResult: projectSyncResult{Status: "skipped", Reason: repoState.CheckoutReason}}
			}
		}
	}
	var workers sync.WaitGroup
	var errorMu sync.Mutex
	var firstErr error
	attempted := false
	for index, target := range targets {
		if !due[index] {
			continue
		}
		workers.Add(1)
		go func(index int, target repoTarget) {
			defer workers.Done()
			result, syncErr := s.syncRepository(ctx, db, project, target, now, force)
			if syncErr == nil && result.Status != "skipped" {
				errorMu.Lock()
				attempted = true
				errorMu.Unlock()
			}
			if syncErr == nil && result.Status != "skipped" {
				reason := result.Reason
				if reason == "" && result.Err != nil {
					reason = truncate(strings.TrimSpace(result.Err.Error()), 240)
				}
				syncErr = db.RecordRepoCheckout(ctx, project.ID, target.Name, now.UnixMilli(), result.Status, reason)
			}
			results[index] = repoSyncResult{Repo: target.Name, projectSyncResult: result}
			if syncErr != nil {
				errorMu.Lock()
				if firstErr == nil {
					firstErr = syncErr
				}
				errorMu.Unlock()
			}
		}(index, target)
	}
	workers.Wait()
	if firstErr != nil {
		return results, firstErr
	}
	if !attempted {
		return results, nil
	}
	return results, db.RecordCheckoutAttempt(ctx, project.ID, now.UnixMilli())
}

// syncRepository fast-forwards one repository. A periodic sync skips at once
// while another process holds the sync lock; a forced sync after a merge waits
// for that holder, which may be a merge rather than a sync.
func (s *Service) syncRepository(ctx context.Context, db *store.DB, project store.Project, target repoTarget, now time.Time, force bool) (projectSyncResult, error) {
	key := repositorySyncKey(project, target)
	if !s.beginMaintenance(key) {
		return projectSyncResult{Status: "skipped", Reason: "repository sync already running"}, nil
	}
	defer s.endMaintenance(key)
	result := projectSyncResult{Status: "current"}
	branchLabel := "default branch"
	if target.DefaultBranch != project.DefaultBranch {
		branchLabel = "target branch " + target.DefaultBranch
	}
	if _, err := gitOutput(ctx, target.Root, "remote", "get-url", "origin"); err != nil {
		result.Status = "no_origin"
		result.Err = err
		result.Reason = "origin remote unavailable: " + truncate(strings.TrimSpace(err.Error()), 240)
		return result, nil
	}
	lockBudget := time.Duration(0)
	if force {
		lockBudget = fileLockWaitBudget
	}
	commonDir, err := repositoryCommonDir(ctx, target.Root)
	if err != nil {
		return result, err
	}
	lockPath := repositorySyncLockPath(commonDir)
	lock, err := acquireFileLockWithin(ctx, lockPath, lockBudget)
	if err != nil {
		if store.IsBusy(err) {
			if !force {
				if noticeErr := s.reportLongHeldSyncLock(ctx, db, project, lockPath, now); noticeErr != nil {
					return result, noticeErr
				}
			}
			return projectSyncResult{Status: "skipped", Reason: "repository sync already running"}, nil
		}
		return result, err
	}
	s.clearSyncLockSkip(lockPath)
	defer lock.Close()
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN) }()
	remoteRef := "refs/remotes/origin/" + target.DefaultBranch
	if _, err := gitFetch(ctx, target.Root, "--no-tags", "origin", "+"+target.DefaultBranch+":"+remoteRef); err != nil {
		if ctx.Err() != nil {
			return result, err
		}
		// A failed fetch says nothing about whether origin is ahead. A held fetch
		// lock joins the failure streak, because a stopped holder never releases it.
		reason := "could not fetch origin: " + truncate(strings.TrimSpace(err.Error()), 240)
		if _, recordErr := db.RecordRepoFetchFailure(ctx, project.ID, target.Name, now.UnixMilli(), reason); recordErr != nil || store.IsBusy(err) {
			return result, errors.Join(recordErr, err)
		}
		result.Status, result.Err, result.Reason = "fetch_failed", err, reason
		return result, nil
	}
	if err := db.RecordRepoFetchSuccess(ctx, project.ID, target.Name, now.UnixMilli()); err != nil {
		return result, err
	}
	upstreamRef := remoteRef
	upstreamHead, err := gitOutput(ctx, target.Root, "rev-parse", upstreamRef)
	if err != nil {
		if _, fetchErr := gitFetch(ctx, target.Root, "--no-tags", "origin", "+"+target.DefaultBranch+":"+upstreamRef); fetchErr != nil {
			if store.IsBusy(fetchErr) || ctx.Err() != nil {
				return result, fetchErr
			}
			result.Status = "fetch_failed"
			result.Err = fetchErr
			result.Reason = "could not fetch origin branch " + target.DefaultBranch + ": " + truncate(strings.TrimSpace(fetchErr.Error()), 240)
			if _, recordErr := db.RecordRepoFetchFailure(ctx, project.ID, target.Name, now.UnixMilli(), result.Reason); recordErr != nil {
				return result, recordErr
			}
			return result, nil
		}
		if err := db.RecordRepoFetchSuccess(ctx, project.ID, target.Name, now.UnixMilli()); err != nil {
			return result, err
		}
		upstreamHead, err = gitOutput(ctx, target.Root, "rev-parse", upstreamRef)
		if err != nil {
			result.Status = "fetch_failed"
			result.Err = err
			return result, nil
		}
	}
	result.UpstreamHead = upstreamHead

	counts, countErr := gitOutput(ctx, target.Root, "rev-list", "--left-right", "--count", upstreamRef+"...refs/heads/"+target.DefaultBranch)
	if countErr != nil {
		result.Status = "root_behind"
		result.Reason = "could not compare the local " + branchLabel + " with origin"
		result.Err = countErr
		_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, 0, result.Reason)
		return result, recordErr
	}
	parts := strings.Fields(counts)
	if len(parts) != 2 {
		return result, fmt.Errorf("git rev-list returned an invalid comparison: %q", counts)
	}
	result.CommitsBehind, err = strconv.Atoi(parts[0])
	if err != nil {
		return result, err
	}
	localAhead, err := strconv.Atoi(parts[1])
	if err != nil {
		return result, err
	}
	if localAhead > 0 && result.CommitsBehind > 0 {
		result.Status = "root_behind"
		result.Reason = "origin history diverged from the local " + branchLabel
		_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
		return result, recordErr
	}
	if localAhead > 0 && result.CommitsBehind == 0 {
		result.Status = "local_ahead"
		return result, nil
	}
	currentBranch, branchErr := gitOutput(ctx, target.Root, "branch", "--show-current")
	if branchErr != nil {
		result.Status = "root_behind"
		result.Reason = "could not determine the root checkout branch"
		result.Err = branchErr
		_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
		return result, recordErr
	}
	rootStatus, statusErr := gitStatusOutput(ctx, target.Root, "--porcelain", "--untracked-files=all")
	if statusErr != nil {
		result.Status = "root_behind"
		result.Reason = "could not verify that the root checkout is clean"
		result.Err = statusErr
		_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
		return result, recordErr
	}
	worktrees, worktreeErr := gitOutput(ctx, target.Root, "worktree", "list", "--porcelain")
	if worktreeErr != nil {
		result.Status = "root_behind"
		result.Reason = "could not determine whether the " + branchLabel + " is checked out"
		result.Err = worktreeErr
		_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
		return result, recordErr
	}
	defaultCheckedOut := worktreeHasBranch(worktrees, target.DefaultBranch)
	trackedChanges := []string(nil)
	if rootStatus != "" {
		var trackedErr error
		trackedChanges, trackedErr = rootTrackedChanges(ctx, target.Root)
		if trackedErr != nil {
			result.Status = "root_behind"
			result.Reason = "could not identify tracked local changes: " + truncate(trackedErr.Error(), 200)
			result.Err = trackedErr
			_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
			return result, recordErr
		}
	}
	var branchUpdateErr error
	if currentBranch == target.DefaultBranch && localAhead == 0 && (rootStatus == "" || result.CommitsBehind > 0) {
		if result.CommitsBehind > 0 {
			reason, collisionErr := rootGitIntegrationBlockReason(ctx, target.Root, "refs/heads/"+target.DefaultBranch, upstreamRef)
			if collisionErr != nil {
				result.Status = "root_behind"
				result.Reason = "could not verify root work: " + truncate(collisionErr.Error(), 200)
				result.Err = collisionErr
				_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
				return result, recordErr
			}
			if reason != "" {
				result.Status = "root_behind"
				result.Reason = reason
				_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
				return result, recordErr
			}
			if _, err := gitOutput(ctx, target.Root, "merge", "--ff-only", upstreamRef); err != nil {
				result.Status = "root_behind"
				result.Reason = "the root " + branchLabel + " could not fast-forward"
				result.Err = err
				_, recordErr := db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
				return result, recordErr
			}
		}
		result.Status = "updated"
		return result, nil
	}
	if !defaultCheckedOut && localAhead == 0 {
		if _, err := gitFetch(ctx, target.Root, "--no-tags", "origin", target.DefaultBranch+":refs/heads/"+target.DefaultBranch); err == nil {
			result.Status = "updated"
			return result, nil
		} else {
			result.Err = err
			branchUpdateErr = err
		}
	}
	if result.CommitsBehind == 0 {
		result.Status = "current"
		return result, nil
	}
	switch {
	case branchUpdateErr != nil:
		result.Reason = "the " + branchLabel + " could not be advanced: " + truncate(strings.TrimSpace(branchUpdateErr.Error()), 240)
	case rootStatus != "" && len(trackedChanges) > 0:
		result.Reason = "tracked local changes: " + formatGitPaths(trackedChanges)
	case rootStatus != "":
		result.Reason = "the root checkout has uncommitted changes"
	case localAhead > 0:
		result.Reason = fmt.Sprintf("the local %s has %d commit(s) not on origin", branchLabel, localAhead)
	case defaultCheckedOut && currentBranch != target.DefaultBranch:
		result.Reason = "the " + branchLabel + " is checked out in another worktree"
	case currentBranch != target.DefaultBranch:
		result.Reason = "another branch is checked out in the root worktree"
	default:
		result.Reason = "the " + branchLabel + " could not be fast-forwarded"
	}
	result.Status = "root_behind"
	_, err = db.RecordRootBehind(ctx, project.ID, target.Name, now.UnixMilli(), upstreamHead, result.CommitsBehind, result.Reason)
	return result, err
}

func rootTrackedChanges(ctx context.Context, root string) ([]string, error) {
	if _, err := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", "HEAD^{commit}"); err == nil {
		output, err := gitOutputRaw(ctx, root, "diff", "--name-only", "-z", "HEAD")
		return nulPaths(output), err
	} else if _, symbolicErr := gitOutput(ctx, root, "symbolic-ref", "--quiet", "HEAD"); symbolicErr != nil {
		return nil, err
	}
	unstaged, err := gitOutputRaw(ctx, root, "diff", "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	staged, err := gitOutputRaw(ctx, root, "diff", "--cached", "--name-only", "-z")
	if err != nil {
		return nil, err
	}
	paths := append(nulPaths(unstaged), nulPaths(staged)...)
	return uniqueGitPaths(paths), nil
}

func incomingPathCollisions(ctx context.Context, root, localRef, upstreamRef string, localPaths []string) ([]string, error) {
	base := localRef + ".." + upstreamRef
	args := []string{"diff", "--name-only", "-z", base}
	if _, err := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", localRef+"^{commit}"); err != nil {
		head, symbolicErr := gitOutput(ctx, root, "symbolic-ref", "--quiet", "HEAD")
		if symbolicErr != nil || head != localRef {
			return nil, err
		}
		args = []string{"ls-tree", "-r", "--name-only", "-z", upstreamRef}
	}
	changedOutput, err := gitOutputRaw(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	return gitPathCollisions(nulPaths(changedOutput), localPaths), nil
}

func uniqueGitPaths(paths []string) []string {
	seen := make(map[string]bool, len(paths))
	unique := make([]string, 0, len(paths))
	for _, path := range paths {
		if path != "" && !seen[path] {
			seen[path] = true
			unique = append(unique, path)
		}
	}
	return unique
}

func rootGitIntegrationBlockReason(ctx context.Context, root, localRef, incomingRef string) (string, error) {
	if lockPath, err := existingGitCheckoutLock(ctx, root, localRef); err != nil {
		return "", err
	} else if lockPath != "" {
		return fmt.Sprintf("Git lock %q blocks checkout. Posse will not remove Git locks. Verify no Git process is using this repository; if the lock is stale, remove it manually, inspect `git status` and the target ref, preserve partial checkout changes, then retry", lockPath), nil
	}
	unmerged, err := gitOutputRaw(ctx, root, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return "", err
	}
	if paths := nulPaths(unmerged); len(paths) > 0 {
		return "the root index has unmerged paths: " + formatGitPaths(paths), nil
	}
	trackedPaths, err := rootTrackedChanges(ctx, root)
	if err != nil {
		return "", err
	}
	tracked, err := incomingPathCollisions(ctx, root, localRef, incomingRef, trackedPaths)
	if err != nil {
		return "", err
	}
	if reason := rootSyncBlockReason(tracked, nil); reason != "" {
		return reason, nil
	}
	untracked, err := untrackedPathCollisions(ctx, root, localRef, incomingRef)
	if err != nil {
		return "", err
	}
	return rootSyncBlockReason(nil, untracked), nil
}

func existingGitCheckoutLock(ctx context.Context, root, localRef string) (string, error) {
	locks := []string{"HEAD.lock", "index.lock"}
	if strings.HasPrefix(localRef, "refs/heads/") {
		locks = append(locks, localRef+".lock")
	}
	for _, lock := range locks {
		path, err := gitOutput(ctx, root, "rev-parse", "--git-path", lock)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(path) {
			path = filepath.Join(root, path)
		}
		path = filepath.Clean(path)
		if _, err := os.Lstat(path); err == nil {
			return path, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
	}
	return "", nil
}

func untrackedPathCollisions(ctx context.Context, root, localRef, upstreamRef string) ([]string, error) {
	changedArgs := []string{"diff", "--name-only", "-z", localRef + ".." + upstreamRef}
	if _, err := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", localRef+"^{commit}"); err != nil {
		head, symbolicErr := gitOutput(ctx, root, "symbolic-ref", "--quiet", "HEAD")
		if symbolicErr != nil || head != localRef {
			return nil, err
		}
		changedArgs = []string{"ls-tree", "-r", "--name-only", "-z", upstreamRef}
	}
	changedOutput, err := gitOutputRaw(ctx, root, changedArgs...)
	if err != nil {
		return nil, err
	}
	changed := nulPaths(changedOutput)
	if len(changed) == 0 {
		return nil, nil
	}
	localOutput, err := gitOutputRaw(ctx, root, "ls-files", "--others", "-z", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	ignoredOutput, err := gitOutputRaw(ctx, root, "ls-files", "--others", "--ignored", "-z", "--exclude-standard")
	if err != nil {
		return nil, err
	}
	local := append(nulPaths(localOutput), nulPaths(ignoredOutput)...)
	return gitPathCollisions(changed, local), nil
}

func gitPathCollisions(upstreamPaths, localPaths []string) []string {
	var collisions []string
	seen := make(map[string]bool)
	for _, localPath := range localPaths {
		for _, upstreamPath := range upstreamPaths {
			if gitPathsOverlap(upstreamPath, localPath) && !seen[localPath] {
				collisions = append(collisions, localPath)
				seen[localPath] = true
				break
			}
		}
	}
	return collisions
}

func rootSyncBlockReason(trackedChanges, untrackedCollisions []string) string {
	if len(trackedChanges) > 0 {
		return "tracked local changes: " + formatGitPaths(trackedChanges)
	}
	if len(untrackedCollisions) > 0 {
		return "local ignored or untracked paths conflict with incoming changes: " + formatGitPaths(untrackedCollisions)
	}
	return ""
}

func formatGitPaths(paths []string) string {
	const maxPaths = 3
	shown := make([]string, 0, min(len(paths), maxPaths)+1)
	for _, path := range paths[:min(len(paths), maxPaths)] {
		shown = append(shown, strconv.Quote(path))
	}
	if len(paths) > maxPaths {
		shown = append(shown, fmt.Sprintf("and %d more", len(paths)-maxPaths))
	}
	return strings.Join(shown, ", ")
}

func nulPaths(output string) []string {
	output = strings.TrimSuffix(output, "\x00")
	if output == "" {
		return nil
	}
	return strings.Split(output, "\x00")
}

func gitPathsOverlap(left, right string) bool {
	left, right = strings.TrimSuffix(left, "/"), strings.TrimSuffix(right, "/")
	return left == right || strings.HasPrefix(left, right+"/") || strings.HasPrefix(right, left+"/")
}

func worktreeHasBranch(output, branch string) bool {
	for _, line := range strings.Split(output, "\n") {
		if strings.TrimSpace(line) == "branch refs/heads/"+branch {
			return true
		}
	}
	return false
}

func taskTargetBranch(project store.Project, task store.Task) string {
	return defaultValue(task.TargetBranch, project.DefaultBranch)
}

func taskTargetRef(ctx context.Context, project store.Project, task store.Task) (string, error) {
	branch := taskTargetBranch(project, task)
	localRef := "refs/heads/" + branch
	if branch == project.DefaultBranch {
		return localRef, nil
	}
	if _, err := gitOutput(ctx, project.Root, "remote", "get-url", "origin"); err != nil {
		if _, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", localRef+"^{commit}"); err != nil {
			return "", err
		}
		return localRef, nil
	}
	remoteRef := "refs/remotes/origin/" + branch
	if _, err := gitFetch(ctx, project.Root, "origin", branch+":"+remoteRef); err != nil {
		return "", err
	}
	return remoteRef, nil
}

func mergedTaskTargetRef(ctx context.Context, project store.Project, task store.Task) (string, error) {
	if taskRepositoryRoot(project, task) != project.Root {
		ref, err := taskTargetRef(ctx, project, task)
		if err != nil {
			return "", err
		}
		return gitOutput(ctx, project.Root, "rev-parse", ref)
	}
	if task.MergeMode != "local" {
		return taskTargetRef(ctx, project, task)
	}
	branch := taskTargetBranch(project, task)
	refs := []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch}
	taskRef := "refs/heads/" + task.Branch
	taskTipErr := error(nil)
	if task.Branch != "" {
		_, taskTipErr = gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", taskRef+"^{commit}")
		if taskTipErr != nil && !gitRefMissing(taskTipErr) {
			return "", taskTipErr
		}
	}
	firstExisting := ""
	for _, ref := range refs {
		if _, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
			if gitRefMissing(err) {
				continue
			}
			return "", err
		}
		if firstExisting == "" {
			firstExisting = ref
		}
		if taskTipErr != nil || task.Branch == "" {
			continue
		}
		if _, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", taskRef, ref); err == nil {
			return ref, nil
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return "", err
			}
		}
	}
	if firstExisting != "" {
		return firstExisting, nil
	}
	return "", cli.Fail("git_failed", "Task target branch is missing: "+branch)
}

func ensureLocalTaskTarget(ctx context.Context, project store.Project, task store.Task) error {
	branch := taskTargetBranch(project, task)
	if branch == project.DefaultBranch {
		return nil
	}
	if _, err := gitOutput(ctx, project.Root, "remote", "get-url", "origin"); err != nil {
		if _, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", "refs/heads/"+branch+"^{commit}"); err != nil {
			return err
		}
		return nil
	}
	_, err := gitFetch(ctx, project.Root, "origin", branch+":refs/heads/"+branch)
	return err
}
