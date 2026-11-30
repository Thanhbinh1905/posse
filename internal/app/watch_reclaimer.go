package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

const projectReclaimerInterval = time.Hour

var errProjectRepositoryUnavailable = errors.New("project repository is unavailable")

func (s *Service) startProjectReclaimer(ctx context.Context, db *store.DB, project store.Project, home string) {
	key := fmt.Sprintf("project-reclaimer:%d", project.ID)
	reclaimCtx, started := s.beginMaintenanceContext(key, ctx)
	if !started {
		return
	}
	go func() {
		defer s.endMaintenance(key)
		cacheDir := filepath.Join(home, "cache")
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("create Project Reclaimer lock directory: %w", err))
			return
		}
		lock, err := acquireFileLock(reclaimCtx, filepath.Join(cacheDir, "project-reclaimer.lock"))
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("project reclaimer lock: %w", err))
			}
			return
		}
		defer lock.Close()
		marker, err := projectReclaimerMarkerPath(home, project)
		if err != nil {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("validate Project Reclaimer marker: %w", err))
			return
		}
		if info, err := os.Lstat(marker); err == nil && time.Since(info.ModTime()) < projectReclaimerInterval {
			return
		} else if err != nil && !os.IsNotExist(err) {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("inspect Project Reclaimer marker: %w", err))
			return
		}
		if err := s.reclaimProject(reclaimCtx, db, project, home); err != nil {
			if errors.Is(err, errProjectRepositoryUnavailable) {
				return
			}
			if !errors.Is(err, context.Canceled) {
				_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("project reclaimer: %w", err))
			}
			return
		}
		if err := os.MkdirAll(filepath.Dir(marker), 0o700); err != nil {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("create Project Reclaimer marker directory: %w", err))
			return
		}
		if marker, err = projectReclaimerMarkerPath(home, project); err != nil {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("validate Project Reclaimer marker: %w", err))
			return
		}
		now := time.Now()
		if err := writeFileReplacing(marker, []byte(now.UTC().Format(time.RFC3339Nano)+"\n")); err != nil {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("write Project Reclaimer marker: %w", err))
		}
	}()
}

func projectReclaimerMarkerPath(home string, project store.Project) (string, error) {
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return "", err
	}
	directory := filepath.Join(canonicalHome, "projects", project.Name)
	if err := validateDirectoryPath(canonicalHome, directory); err != nil {
		return "", err
	}
	return filepath.Join(directory, "project-reclaimer.stamp"), nil
}

func writeFileReplacing(path string, contents []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".project-reclaimer-*")
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	if _, err := temporary.Write(contents); err != nil {
		temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

func (s *Service) reclaimProject(ctx context.Context, db *store.DB, project store.Project, home string) error {
	available, err := projectRepositoryAvailable(ctx, db, project)
	if err != nil {
		return err
	}
	if !available {
		return errProjectRepositoryUnavailable
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	sandboxes, err := db.Sandboxes(ctx, project.ID)
	if err != nil {
		return err
	}
	tasks, err := db.Tasks(ctx, project.ID, true)
	if err != nil {
		return err
	}
	clean := sandboxWorktreeClean
	if project.IsWorkspace() {
		clean = workspaceSandboxClean
	}
	items := []pruneItem{}
	prunable := map[string]bool{}
	managed := make([]store.Sandbox, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		if safeManagedSandboxPath(home, project.Name, sandbox.Path) {
			managed = append(managed, sandbox)
		}
	}
	for _, sandbox := range pruneCandidates(ctx, managed, cfg.Pool.KeepIdle, clean) {
		prunable[filepath.Clean(sandbox.Path)] = true
		size, err := pathBytes(sandbox.Path)
		if err != nil {
			return err
		}
		reason := "idle Sandbox beyond keep_idle"
		if sandbox.State == "broken" {
			reason = "quarantined Sandbox is safe to remove"
		}
		items = append(items, pruneItem{kind: "sandbox", label: fmt.Sprintf("sandbox-%d", sandbox.Number), path: sandbox.Path, state: sandbox.State, reason: reason, bytes: size, sandbox: sandbox})
	}
	scratch, err := taskScratchPruneItems(ctx, db, home, project)
	if err != nil {
		return err
	}
	items = append(items, scratch...)
	artifacts, err := expiredTaskArtifactItems(home, project, tasks, duration(cfg.Retention.TaskArtifacts), time.Now())
	if err != nil {
		return err
	}
	items = append(items, artifacts...)
	branches, err := mergedOrDiscardedBranchItems(ctx, db, home, project, tasks)
	if err != nil {
		return err
	}
	items = append(items, branches...)
	remoteBranches, err := mergedRemoteBranchItems(ctx, db, project, cfg, tasks)
	if err != nil {
		return err
	}
	items = append(items, remoteBranches...)
	registrations, err := staleOwnedWorktreeItems(ctx, db, project, home, sandboxes)
	if err != nil {
		return err
	}
	for _, item := range registrations {
		if !prunable[filepath.Clean(item.path)] && !prunable[filepath.Clean(item.sandboxPath)] {
			items = append(items, item)
		}
	}
	for _, task := range tasks {
		if !terminalScratchState(task.State) {
			continue
		}
		if err := withSandboxStateLock(ctx, db, func() error {
			current, err := db.TaskByID(ctx, project.ID, task.ID)
			if err != nil {
				return err
			}
			if !terminalScratchState(current.State) {
				return nil
			}
			_, _, _, eligible, err := taskScratchPruneOwnership(ctx, db, project, current.Seq)
			if err != nil || !eligible {
				return err
			}
			if err := stopTaskReclaimProcesses(ctx, db, home, project, current); err != nil {
				return err
			}
			if err := s.reclaimTaskScratchWorktrees(ctx, db, home, project, current); err != nil {
				return err
			}
			_, err = s.reclaimTaskCandidates(ctx, db, home, project, current)
			return err
		}); err != nil {
			var commandError *axi.Error
			if errors.As(err, &commandError) && commandError.Code == "prune_skipped" {
				continue
			}
			return err
		}
	}
	if err := s.prunePreUpdateBackups(home); err != nil {
		return err
	}
	for _, item := range items {
		if err := s.applyPruneItem(ctx, db, home, project, item); err != nil {
			var commandError *axi.Error
			if errors.As(err, &commandError) && commandError.Code == "prune_skipped" {
				continue
			}
			if item.kind == "scratch" {
				_, _, _, eligible, checkErr := taskScratchPruneOwnership(ctx, db, project, item.seq)
				if checkErr != nil {
					return checkErr
				}
				if !eligible {
					continue
				}
			}
			return err
		}
		taskID := item.taskID
		if taskID == 0 {
			taskID = item.sandbox.TaskID
		}
		if taskID > 0 {
			if err := db.RecordReclaimerItemApplied(ctx, project.ID, taskID, "watch:"+item.kind+":"+item.label); err != nil {
				return err
			}
		}
	}
	if _, err := s.pruneOrphanPanes(&axi.Context{Context: ctx, Out: io.Discard, ErrOut: io.Discard}, db, project, true); err != nil && !isHerdrUnavailable(err) {
		return err
	}
	if err := s.pruneRemoteTrackingRefs(ctx, db, project); err != nil {
		return err
	}
	return s.retainGreenhouseArtifacts(ctx, db, project)
}

func projectRepositoryAvailable(ctx context.Context, db *store.DB, project store.Project) (bool, error) {
	roots := []string{project.Root}
	if project.IsWorkspace() {
		repos, err := db.ProjectRepos(ctx, project.ID)
		if err != nil {
			return false, err
		}
		roots = roots[:0]
		for _, repo := range repos {
			if repo.Status != store.RepoMissing {
				roots = append(roots, filepath.Join(project.Root, repo.Path))
			}
		}
	}
	if len(roots) == 0 {
		return false, nil
	}
	for _, root := range roots {
		matches, err := registeredRepositoryIdentityMatches(ctx, root)
		if err != nil {
			return false, err
		}
		if !matches {
			return false, nil
		}
	}
	return true, nil
}

func registeredRepositoryIdentityMatches(ctx context.Context, root string) (bool, error) {
	registeredRoot, err := filepath.Abs(root)
	if err != nil {
		return false, err
	}
	top, err := gitOutput(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, nil
	}
	if filepath.Clean(strings.TrimSpace(top)) != filepath.Clean(registeredRoot) {
		return false, nil
	}
	expectedGitDir, expectedCommonDir, ok := registeredGitDirectories(root)
	if !ok {
		return false, nil
	}
	gitDir, err := gitOutput(ctx, root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, nil
	}
	commonDir, err := gitOutput(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, nil
	}
	actualGitDir, ok := canonicalExistingGitPath(strings.TrimSpace(gitDir))
	if !ok || actualGitDir != expectedGitDir {
		return false, nil
	}
	actualCommonDir, ok := canonicalExistingGitPath(strings.TrimSpace(commonDir))
	return ok && actualCommonDir == expectedCommonDir, nil
}

func registeredGitDirectories(root string) (string, string, bool) {
	gitEntry := filepath.Join(root, ".git")
	info, err := os.Lstat(gitEntry)
	if err != nil || info.Mode()&os.ModeSymlink != 0 {
		return "", "", false
	}
	if info.IsDir() {
		common, ok := canonicalExistingGitPath(gitEntry)
		return common, common, ok
	}
	if !info.Mode().IsRegular() {
		return "", "", false
	}
	contents, err := os.ReadFile(gitEntry)
	if err != nil {
		return "", "", false
	}
	line := strings.TrimSpace(string(contents))
	gitDirValue, found := strings.CutPrefix(line, "gitdir:")
	if !found || strings.TrimSpace(gitDirValue) == "" {
		return "", "", false
	}
	gitDirPath := strings.TrimSpace(gitDirValue)
	if !filepath.IsAbs(gitDirPath) {
		gitDirPath = filepath.Join(root, gitDirPath)
	}
	gitDir, ok := canonicalExistingGitPath(gitDirPath)
	if !ok {
		return "", "", false
	}
	commonDirPath := gitDir
	commondirFile := filepath.Join(gitDir, "commondir")
	if contents, err := os.ReadFile(commondirFile); err == nil {
		commonDirPath = strings.TrimSpace(string(contents))
		if !filepath.IsAbs(commonDirPath) {
			commonDirPath = filepath.Join(gitDir, commonDirPath)
		}
	} else if !os.IsNotExist(err) {
		return "", "", false
	}
	commonDir, ok := canonicalExistingGitPath(commonDirPath)
	return gitDir, commonDir, ok
}

func canonicalExistingGitPath(path string) (string, bool) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", false
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", false
	}
	return filepath.Clean(resolved), true
}

func stopTaskReclaimProcesses(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) error {
	scratchRoot, err := validatedTaskScratchRoot(home, project, task)
	if err != nil {
		return axi.Failure("prune_incomplete", err.Error(), true, "Repair the Task scratch path, then retry")
	}
	candidateRoot, err := taskCandidateRoot(home, project, task)
	if err != nil {
		return err
	}
	roots := []ownedProcessRoot{{path: scratchRoot, includeOpenFiles: true, includeMappedFiles: true}}
	if _, err := os.Lstat(candidateRoot); err == nil {
		roots = append(roots, ownedProcessRoot{path: candidateRoot, includeOpenFiles: true, includeMappedFiles: true})
	}
	if err := ensureNoLiveTaskUsesRoots(ctx, db, project, roots); err != nil {
		return err
	}
	if _, err := stopOwnedProcesses(roots); err != nil {
		return axi.Failure("prune_incomplete", err.Error(), true, "Resolve Task scratch processes, then retry")
	}
	return nil
}

func ensureNoLiveTaskUsesRoots(ctx context.Context, db *store.DB, project store.Project, roots []ownedProcessRoot) error {
	liveTasks, err := db.LiveTasks(ctx, project.ID)
	if err != nil {
		return err
	}
	sandboxes, err := db.Sandboxes(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, sandbox := range sandboxes {
		if sandbox.State != "held" && sandbox.State != "releasing" {
			continue
		}
		for _, root := range roots {
			if pathInside(sandbox.Path, root.path) {
				return axi.Failure("prune_skipped", fmt.Sprintf("Task root %s contains %s Sandbox for Task t%d", root.path, sandbox.State, sandbox.TaskID), false)
			}
		}
	}
	if len(liveTasks) == 0 {
		return nil
	}
	pids, err := processIDsInRoots(roots)
	if err != nil {
		return axi.Failure("prune_incomplete", err.Error(), true, "Resolve Task scratch processes, then retry")
	}
	for _, pid := range pids {
		for _, live := range liveTasks {
			if processInTaskContainment(pid, live) {
				return axi.Failure("prune_skipped", fmt.Sprintf("Task root is in use by process %d of live Task t%d", pid, live.Seq), false)
			}
		}
	}
	return nil
}

func availableWorkspaceTargets(ctx context.Context, db *store.DB, project store.Project) ([]taskMember, error) {
	targets, err := workspaceSandboxTargets(ctx, db, project)
	if err != nil {
		return nil, err
	}
	repos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	missing := map[string]bool{}
	for _, repo := range repos {
		if repo.Status == store.RepoMissing {
			missing[repo.Name] = true
		}
	}
	available := targets[:0]
	for _, target := range targets {
		if !missing[target.Name] {
			available = append(available, target)
		}
	}
	return available, nil
}

func (s *Service) reclaimTaskScratchWorktrees(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) error {
	scratchPath, err := taskScratchPath(home, project, task)
	if err != nil {
		return err
	}
	roots := []string{project.Root}
	if project.IsWorkspace() {
		members, err := availableWorkspaceTargets(ctx, db, project)
		if err != nil {
			return err
		}
		roots = roots[:0]
		for _, member := range members {
			roots = append(roots, member.Root)
		}
	}
	for _, root := range roots {
		if err := removeTaskScratchWorktrees(ctx, root, scratchPath); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) prunePreUpdateBackups(home string) error {
	canonicalHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return err
	}
	root := filepath.Join(canonicalHome, "backup")
	if err := validateDirectoryPath(canonicalHome, root); err != nil {
		return err
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	type backup struct {
		path string
		mod  time.Time
	}
	var backups []backup
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(entry.Name(), "posse-pre-") || !strings.HasSuffix(entry.Name(), ".db") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		backups = append(backups, backup{path: filepath.Join(root, entry.Name()), mod: info.ModTime()})
	}
	sort.Slice(backups, func(i, j int) bool {
		if backups[i].mod.Equal(backups[j].mod) {
			return backups[i].path > backups[j].path
		}
		return backups[i].mod.After(backups[j].mod)
	})
	if len(backups) <= 3 {
		return nil
	}
	for _, backup := range backups[3:] {
		if err := os.Remove(backup.path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func (s *Service) pruneRemoteTrackingRefs(ctx context.Context, db *store.DB, project store.Project) error {
	roots := []string{project.Root}
	if project.IsWorkspace() {
		repos, err := db.ProjectRepos(ctx, project.ID)
		if err != nil {
			return err
		}
		roots = roots[:0]
		for _, repo := range repos {
			if repo.Status != store.RepoMissing {
				roots = append(roots, filepath.Join(project.Root, repo.Path))
			}
		}
	}
	for _, root := range roots {
		remotes, err := gitOutput(ctx, root, "remote")
		if err != nil {
			return err
		}
		if strings.TrimSpace(remotes) == "" {
			continue
		}
		if _, err := gitOutput(ctx, root, "fetch", "--prune"); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) retainGreenhouseArtifacts(context.Context, *store.DB, store.Project) error {
	return nil
}
