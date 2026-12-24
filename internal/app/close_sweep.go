package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// releaseTaskSandbox removes a Task's checkout and releases its Sandbox. A
// mirror Task loses its worktrees and its whole Task directory.
func (s *Service) releaseTaskSandbox(ctx context.Context, db *store.DB, project store.Project, task store.Task, clean string, approvedDiscard bool) error {
	if task.WorktreePath == "" {
		return nil
	}
	if project.HasMembers() && taskRepositoryRoot(project, task) != project.Root {
		members, err := workspaceMembers(ctx, db, project, task)
		if err != nil {
			return err
		}
		for _, member := range members {
			if err := removeTree(member.repo.WorktreePath); err != nil {
				return err
			}
			if _, err := gitOutput(ctx, member.target.Root, "worktree", "prune"); err != nil {
				return err
			}
		}
		if err := removeTree(filepath.Dir(task.WorktreePath)); err != nil {
			return err
		}
	} else if project.HasMembers() {
		if err := releaseWorkspaceSandbox(ctx, db, project, task, clean, s.removeSandbox); err != nil {
			if breakErr := reportBrokenSandbox(ctx, db, project, task, err); breakErr != nil {
				return errors.Join(err, breakErr)
			}
			if approvedDiscard {
				return nil
			}
			return err
		}
	} else if err := removeTaskWorktree(ctx, project, task, task.WorktreePath); err != nil {
		return err
	}
	return nil
}

func removeTaskWorktree(ctx context.Context, project store.Project, task store.Task, path string) error {
	if path == "" || samePath(path, project.Root) {
		return nil
	}
	if info, err := os.Lstat(filepath.Join(path, ".git")); err == nil && info.IsDir() {
		return nil // Only a linked worktree is the Task's own.
	}
	root := taskRepositoryRoot(project, task)
	_, _ = gitOutput(ctx, root, "worktree", "unlock", path)
	if err := removeTree(path); err != nil {
		return err
	}
	if _, err := gitOutput(ctx, root, "worktree", "prune"); err != nil {
		return err
	}
	if root != project.Root {
		return removeTree(filepath.Dir(path))
	}
	return nil
}

func removeTaskHarnessState(home string, project store.Project, task store.Task) error {
	return removeTree(filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "harness-home"))
}

// removeTree removes path even where a Worker left directories without write
// permission.
func removeTree(path string) error {
	err := filepath.WalkDir(path, func(current string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		return os.Chmod(current, 0o700)
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.RemoveAll(path)
}

func removeTreesBestEffort(paths []string) error {
	var failures []error
	for _, path := range paths {
		if err := removeTree(path); err != nil {
			failures = append(failures, fmt.Errorf("remove %s: %w", path, err))
		}
	}
	return errors.Join(failures...)
}

func maintainTornDownTasks(ctx context.Context, db *store.DB, home string, project store.Project, retention time.Duration, now time.Time) error {
	projects, err := db.Projects(ctx)
	if err != nil {
		return err
	}
	known := make(map[string]map[string]struct{}, len(projects))
	allTasks := make([]store.Task, 0)
	var tasks []store.Task
	for _, current := range projects {
		projectTasks, err := db.Tasks(ctx, current.ID, true)
		if err != nil {
			return err
		}
		known[current.Name] = make(map[string]struct{}, len(projectTasks))
		for _, task := range projectTasks {
			known[current.Name][taskIDString(task.Seq)] = struct{}{}
		}
		allTasks = append(allTasks, projectTasks...)
		if current.ID == project.ID {
			tasks = projectTasks
		}
	}
	projectsRoot := filepath.Join(home, "projects")
	var maintenanceErr error
	var orphans []string
	projectDirs, err := os.ReadDir(projectsRoot)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, projectDir := range projectDirs {
		if !projectDir.IsDir() {
			continue
		}
		taskRoot := filepath.Join(projectsRoot, projectDir.Name(), "tasks")
		entries, err := os.ReadDir(taskRoot)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name := entry.Name()
			if !entry.IsDir() || len(name) < 2 || name[0] != 't' {
				continue
			}
			if _, err := strconv.Atoi(name[1:]); err != nil {
				continue
			}
			if _, exists := known[projectDir.Name()][name]; exists {
				continue
			}
			info, err := entry.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				maintenanceErr = errors.Join(maintenanceErr, fmt.Errorf("inspect orphan Task directory %s: %w", filepath.Join(taskRoot, name), err))
				continue
			}
			if now.Sub(info.ModTime()) < orphanTaskGracePeriod {
				continue
			}
			orphans = append(orphans, filepath.Join(taskRoot, name))
		}
	}
	maintenanceErr = errors.Join(maintenanceErr, removeTreesBestEffort(orphans))
	legacyPool := filepath.Join(home, "pool")
	poolInUse := false
	for _, task := range allTasks {
		if task.State == store.StateClosed || task.WorktreePath == "" {
			continue
		}
		relative, err := filepath.Rel(legacyPool, task.WorktreePath)
		if err == nil && relative != ".." && !filepath.IsAbs(relative) && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			poolInUse = true
			break
		}
	}
	if !poolInUse {
		maintenanceErr = errors.Join(maintenanceErr, removeTreesBestEffort([]string{legacyPool}))
	}
	if retention > 0 {
		maintenanceErr = errors.Join(maintenanceErr, db.DeleteExpiredTaskData(ctx, project.ID, now.Add(-retention).UnixMilli()))
	}
	taskRoot := filepath.Join(projectsRoot, project.Name, "tasks")
	for _, task := range tasks {
		if task.State != store.StateClosed {
			continue
		}
		plan, err := task.AdmittedPlan()
		if err != nil {
			return err
		}
		if err := db.PersistTaskPlan(ctx, task.ID, plan); err != nil {
			return err
		}
		root := filepath.Join(taskRoot, taskIDString(task.Seq))
		files, err := archivedTaskFiles(root)
		if err != nil {
			return err
		}
		if len(files) > 0 {
			if err := db.SaveTaskFiles(ctx, task.ID, files); err != nil {
				return err
			}
		}
		if err := removeTree(root); err != nil {
			return err
		}
	}
	return maintenanceErr
}

const (
	orphanTaskGracePeriod = 10 * time.Minute
	goBuildCacheCap       = 10 << 30
	harnessCacheCap       = 2 << 30
	// Go refreshes a used cache entry's mtime at most once an hour.
	cacheMinAge       = 2 * time.Hour
	cacheTrimInterval = time.Hour
)

func workerGoBuildCachePath(home string) string {
	return filepath.Join(home, "cache", "worker-go-build")
}

func sharedCacheDirectory(home, name string) (string, error) {
	path := filepath.Join(home, "cache", name)
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

// trimSharedCaches evicts the oldest entries of each cache under <home>/cache
// until it fits its cap, at most once per cacheTrimInterval.
func trimSharedCaches(home string, now time.Time) error {
	root := filepath.Join(home, "cache")
	marker := filepath.Join(root, ".trimmed")
	if info, err := os.Stat(marker); err == nil && now.Sub(info.ModTime()) < cacheTrimInterval {
		return nil
	}
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		limit, whole := int64(harnessCacheCap), true
		if entry.Name() == filepath.Base(workerGoBuildCachePath(home)) {
			limit, whole = goBuildCacheCap, false
		}
		if err := trimCache(filepath.Join(root, entry.Name()), limit, whole, now); err != nil {
			return err
		}
	}
	return os.WriteFile(marker, nil, 0o600)
}

// trimCache evicts single files, or whole top-level directories: a package
// manager never repairs an install that lost some of its files.
func trimCache(root string, limit int64, whole bool, now time.Time) error {
	type cacheEntry struct {
		size     int64
		modified time.Time
	}
	entries := map[string]cacheEntry{}
	var total int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if path == root || !whole && !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		if whole {
			first, _, _ := strings.Cut(path[len(root)+1:], "/")
			path = filepath.Join(root, first)
		}
		unit := entries[path]
		if entry.Type().IsRegular() {
			unit.size += info.Size()
			total += info.Size()
		}
		// Extracted files keep their archive's dates; their directories do not.
		if info.ModTime().After(unit.modified) {
			unit.modified = info.ModTime()
		}
		entries[path] = unit
		return nil
	})
	if err != nil || total <= limit {
		return err
	}
	oldest := slices.SortedFunc(maps.Keys(entries), func(a, b string) int { return entries[a].modified.Compare(entries[b].modified) })
	for _, path := range oldest {
		if total <= limit || now.Sub(entries[path].modified) < cacheMinAge {
			break
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
		total -= entries[path].size
	}
	return nil
}

func (s *Service) startHomeMaintenance(ctx context.Context, db *store.DB, project store.Project, home string, retention time.Duration) {
	key := fmt.Sprintf("home:%d", project.ID)
	maintenanceCtx, started := s.beginMaintenanceContext(key, ctx)
	if !started {
		return
	}
	go func() {
		defer s.endMaintenance(key)
		now := time.Now()
		err := errors.Join(maintainTornDownTasks(maintenanceCtx, db, home, project, retention, now), trimSharedCaches(home, now), s.saveLeadUsage(maintenanceCtx, db, project))
		if err != nil && !errors.Is(err, context.Canceled) {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("home maintenance: %w", err))
		}
	}()
}
