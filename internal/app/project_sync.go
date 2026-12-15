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

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execution"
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
	branch := taskTargetBranch(project, task)
	if branch == project.DefaultBranch {
		return projectSyncResult{Status: "current"}, nil
	}
	target := repoTarget{Root: project.Root, Name: project.Name, DefaultBranch: branch}
	if project.IsWorkspace() {
		return projectSyncResult{Status: "skipped", Reason: "workspace Task target requires a member Project"}, nil
	}
	return s.syncRepository(ctx, db, project, target, time.Now(), true)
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

func repositorySyncKey(project store.Project, target repoTarget) string {
	return fmt.Sprintf("sync:%d:%s", project.ID, target.Name)
}

// syncProjectRepos fast-forwards the default branch of every repository of the
// Project (the Project itself, or each member of a workspace) when that is safe.
func (s *Service) syncProjectRepos(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool) ([]repoSyncResult, error) {
	now := time.Now()
	state, err := db.ProjectWatchState(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	interval := parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute)
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return nil, err
	}
	if !project.IsWorkspace() && !force && !store.ProjectWatchInterval(state.CheckoutCheckedAt, interval, now) {
		return []repoSyncResult{{projectSyncResult: projectSyncResult{Status: "skipped"}}}, nil
	}
	results := make([]repoSyncResult, len(targets))
	due := make([]bool, len(targets))
	for index, target := range targets {
		due[index] = true
		if project.IsWorkspace() && !force {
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
			if syncErr == nil && project.IsWorkspace() && result.Status != "skipped" {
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
func (s *Service) syncRepository(ctx context.Context, db *store.DB, project store.Project, target repoTarget, now time.Time, force bool) (result projectSyncResult, returnErr error) {
	key := repositorySyncKey(project, target)
	if !s.beginMaintenance(key) {
		return projectSyncResult{Status: "skipped", Reason: "repository sync already running"}, nil
	}
	defer s.endMaintenance(key)
	result = projectSyncResult{Status: "current"}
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
	lock, err := repositorySyncLock(ctx, target.Root, lockBudget)
	if err != nil {
		if store.IsBusy(err) {
			return projectSyncResult{Status: "skipped", Reason: "repository sync already running"}, nil
		}
		return result, err
	}
	defer lock.Close()
	defer func() { _ = unix.Flock(int(lock.Fd()), unix.LOCK_UN) }()
	manager := execution.NewManager(db)
	if err := manager.EnsureSandboxLeases(ctx); err != nil {
		return result, resourceLeaseError(err)
	}
	canonicalRoot, err := execution.CanonicalPath(target.Root)
	if err != nil {
		return result, err
	}
	commonDir, err := execution.RepositoryCommonDir(ctx, target.Root)
	if err != nil {
		return result, err
	}
	owner := "Posse sync " + project.Name
	pathSource := fmt.Sprintf("sync:%d:path:%s", project.ID, canonicalRoot)
	localRef := "refs/heads/" + target.DefaultBranch
	remoteRef := "refs/remotes/origin/" + target.DefaultBranch
	localSource := fmt.Sprintf("sync:%d:git:%s:%s", project.ID, commonDir, localRef)
	remoteSource := fmt.Sprintf("sync:%d:git:%s:%s", project.ID, commonDir, remoteRef)
	for _, item := range []struct{ source, resourceType, ref string }{
		{pathSource, store.ResourcePath, ""},
		{localSource, store.ResourceGitRef, localRef},
		{remoteSource, store.ResourceGitRef, remoteRef},
	} {
		if err := reconcileStaleSyncLease(ctx, db, target.Root, owner, item.source, item.resourceType, item.ref); err != nil {
			if reason, ok := resourceConflictReason(err); ok {
				return projectSyncResult{Status: "skipped", Reason: reason}, nil
			}
			return result, err
		}
	}
	leases, err := manager.AcquireAll(ctx, []execution.LeaseRequest{
		{Path: target.Root, Request: store.ResourceLeaseRequest{OwnerProjectID: project.ID, Owner: owner, SourceKey: pathSource}},
		{Repository: target.Root, Ref: localRef, Request: store.ResourceLeaseRequest{OwnerProjectID: project.ID, Owner: owner, SourceKey: localSource}},
		{Repository: target.Root, Ref: remoteRef, Request: store.ResourceLeaseRequest{OwnerProjectID: project.ID, Owner: owner, SourceKey: remoteSource}},
	})
	if err != nil {
		if reason, ok := resourceConflictReason(err); ok {
			return projectSyncResult{Status: "skipped", Reason: reason}, nil
		}
		return result, err
	}
	defer func() {
		if err := manager.ReleaseAll(context.Background(), leases); err != nil {
			returnErr = errors.Join(returnErr, err)
		}
	}()
	if _, err := gitFetch(ctx, target.Root, "--no-tags", "origin", "+"+target.DefaultBranch+":"+remoteRef); err != nil {
		// A failed fetch says nothing about whether origin is ahead. Let local
		// contention retry without adding to the persistent failure streak.
		if store.IsBusy(err) || ctx.Err() != nil {
			return result, err
		}
		result.Status = "fetch_failed"
		result.Err = err
		result.Reason = "could not fetch origin: " + truncate(strings.TrimSpace(err.Error()), 240)
		if _, recordErr := db.RecordRepoFetchFailure(ctx, project.ID, target.Name, now.UnixMilli(), result.Reason); recordErr != nil {
			return result, recordErr
		}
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
		if err := db.ClearRootBehind(ctx, project.ID, target.Name, now.UnixMilli()); err != nil {
			return result, err
		}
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
		if err := db.ClearRootBehind(ctx, project.ID, target.Name, now.UnixMilli()); err != nil {
			return result, err
		}
		return result, nil
	}
	if !defaultCheckedOut && localAhead == 0 {
		if _, err := gitFetch(ctx, target.Root, "--no-tags", "origin", target.DefaultBranch+":refs/heads/"+target.DefaultBranch); err == nil {
			result.Status = "updated"
			if err := db.ClearRootBehind(ctx, project.ID, target.Name, now.UnixMilli()); err != nil {
				return result, err
			}
			return result, nil
		} else {
			result.Err = err
			branchUpdateErr = err
		}
	}
	if result.CommitsBehind == 0 {
		result.Status = "current"
		if err := db.ClearRootBehind(ctx, project.ID, target.Name, now.UnixMilli()); err != nil {
			return result, err
		}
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

func (s *Service) sync(ctx *axi.Context, args []string) error {
	if len(args) != 0 {
		return axi.Usage("sync takes no arguments")
	}
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLead(ctx.Context, db, project); err != nil {
		return err
	}
	if project.IsDirectory() {
		return executionUnavailable(project)
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	if project.IsWorkspace() {
		results, err := s.syncProjectRepos(ctx.Context, db, project, cfg, true)
		if err != nil {
			return err
		}
		rows := make([]any, 0, len(results))
		for _, result := range results {
			rows = append(rows, axi.Object{{Key: "repo", Value: result.Repo}, {Key: "status", Value: result.Status}, {Key: "commits_behind", Value: result.CommitsBehind}, {Key: "reason", Value: syncReason(result.projectSyncResult)}})
		}
		return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "repos", Value: rows}, {Key: "help", Value: []any{"Run `posse sync` again after each member checkout is ready"}}})
	}
	result, err := s.syncProjectRoot(ctx.Context, db, project, cfg, true)
	if err != nil {
		return err
	}
	if result.Err != nil {
		if store.IsOnlyBusy(result.Err) {
			return result.Err
		}
		return axi.Failure("project_sync_failed", "could not sync the Project default branch", true, result.Err.Error())
	}
	return ctx.Print(axi.Object{
		{Key: "project", Value: project.Name}, {Key: "default_branch", Value: project.DefaultBranch},
		{Key: "status", Value: result.Status}, {Key: "upstream_head", Value: result.UpstreamHead},
		{Key: "commits_behind", Value: result.CommitsBehind}, {Key: "reason", Value: result.Reason},
		{Key: "help", Value: []any{"Run `posse sync` again after the root checkout is ready"}},
	})
}

func syncReason(result projectSyncResult) string {
	if result.Reason == "" && result.Err != nil && result.Status != "no_origin" {
		return truncate(result.Err.Error(), 240)
	}
	return result.Reason
}

// reconcileStaleSyncLease is called only after this process acquired the
// repository sync flock. It re-reads Git state before releasing the previous
// sync's durable claim, so an expired process is never silently stolen.
func reconcileStaleSyncLease(ctx context.Context, db *store.DB, repository, owner, source, resourceType, ref string) error {
	lease, err := db.ResourceLeaseBySource(ctx, source)
	if store.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if lease.Owner != owner {
		return &store.ResourceLeaseConflict{Lease: lease}
	}
	if resourceType == store.ResourcePath {
		if _, err := gitOutput(ctx, repository, "rev-parse", "--verify", "HEAD"); err != nil {
			return fmt.Errorf("reconcile interrupted sync checkout custody: %w", err)
		}
		if _, err := gitStatusOutput(ctx, repository, "--porcelain"); err != nil {
			return fmt.Errorf("reconcile interrupted sync worktree custody: %w", err)
		}
	} else {
		if _, err := gitOutput(ctx, repository, "for-each-ref", "--format=%(refname)", ref); err != nil {
			return fmt.Errorf("reconcile interrupted sync ref custody for %s: %w", ref, err)
		}
	}
	return db.ReconcileResourceLease(ctx, lease.ID, lease.CustodyToken, "reacquired the repository sync flock and re-read the Git checkout/ref")
}

func taskTargetBranch(project store.Project, task store.Task) string {
	return defaultValue(task.TargetBranch, project.DefaultBranch)
}

func verifyFastForward(ctx context.Context, project store.Project, task store.Task) error {
	if task.WorktreePath == "" || task.Branch == "" {
		return axi.Failure("merge_refused", "Task has no worktree or branch", false)
	}
	targetRef, err := taskTargetRef(ctx, project, task)
	if err != nil {
		return axi.Failure("target_branch_unavailable", "could not inspect Task target branch "+taskTargetBranch(project, task), true, err.Error())
	}
	unborn := taskTargetBranch(project, task) == project.DefaultBranch && defaultBranchUnborn(ctx, projectRepoTarget(project))
	repository := taskRepositoryRoot(project, task)
	if repository != project.Root && !unborn {
		if _, err := gitFetch(ctx, repository, project.Root, targetRef); err != nil {
			return err
		}
		targetRef, err = gitOutput(ctx, project.Root, "rev-parse", targetRef)
		if err != nil {
			return err
		}
	}
	if _, err := gitOutput(ctx, repository, "merge-base", "--is-ancestor", targetRef, "refs/heads/"+task.Branch); err != nil && !unborn {
		branch := taskTargetBranch(project, task)
		return axi.Failure("needs_rebase", "Task branch is not a fast-forward of target branch "+branch, false, "Rebase the Task branch on origin/"+branch+" and signal done again")
	}
	status, err := gitStatusOutput(ctx, task.WorktreePath, "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return axi.Failure("merge_refused", "Task worktree is not clean", false, "Commit or discard the remaining changes, then signal done again")
	}
	return nil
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
	return "", axi.Failure("target_branch_missing", "Task target branch is missing", false, branch)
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
