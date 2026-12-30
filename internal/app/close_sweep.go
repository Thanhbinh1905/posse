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
		keepRoot := false
		for _, member := range members {
			path := member.repo.WorktreePath
			if !pathWithin(task.WorktreePath, path) {
				return fmt.Errorf("member checkout is outside the Task Sandbox: %s", path)
			}
			// A kill during `git worktree add` leaves the checkout locked against prune.
			_, _ = gitOutput(ctx, member.target.Root, "worktree", "unlock", path)
			retained, err := s.removeTaskPath(ctx, db, project, task, path, true)
			if err != nil {
				return err
			}
			if retained {
				keepRoot = true
				continue
			}
			// An interrupted start may not have cloned this mirror yet.
			if _, err := os.Stat(member.target.Root); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if _, err := gitOutput(ctx, member.target.Root, "worktree", "prune"); err != nil {
				return err
			}
		}
		if !keepRoot {
			_, err = s.removeTaskPath(ctx, db, project, task, filepath.Dir(task.WorktreePath), false)
		}
		return err
	} else if project.HasMembers() {
		if err := releaseWorkspaceSandbox(ctx, db, project, task, clean, s.removeSandbox); err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return retainCheckout(ctx, db, project, task, task.WorktreePath, err)
			}
			if breakErr := reportBrokenSandbox(ctx, db, project, task, err); breakErr != nil {
				return errors.Join(err, breakErr)
			}
			if approvedDiscard {
				return nil
			}
			return err
		}
	} else if err := s.removeTaskWorktree(ctx, db, project, task, task.WorktreePath); err != nil {
		return err
	}
	return nil
}

func (s *Service) removeTaskWorktree(ctx context.Context, db *store.DB, project store.Project, task store.Task, path string) error {
	if path == "" || samePath(path, project.Root) {
		return nil
	}
	if info, err := os.Lstat(filepath.Join(path, ".git")); err == nil && info.IsDir() {
		return nil // Only a linked worktree is the Task's own.
	}
	root := taskRepositoryRoot(project, task)
	_, _ = gitOutput(ctx, root, "worktree", "unlock", path)
	retained, err := s.removeTaskPath(ctx, db, project, task, path, true)
	if err != nil || retained {
		return err
	}
	if _, err := gitOutput(ctx, root, "worktree", "prune"); err != nil {
		return err
	}
	if root != project.Root {
		_, err := s.removeTaskPath(ctx, db, project, task, filepath.Dir(path), false)
		return err
	}
	return nil
}

func removeTaskHarnessState(home string, project store.Project, task store.Task) error {
	return removeTree(filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "harness-home"))
}

const localDocker = "--host=unix:///var/run/docker.sock"

func (s *Service) removeTaskPath(ctx context.Context, db *store.DB, project store.Project, task store.Task, path string, checkout bool) (bool, error) {
	err := removeTree(path)
	if !errors.Is(err, fs.ErrPermission) {
		return false, err
	}
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok && pathErr.Op == "unlinkat" && pathErr.Path == path {
		return false, err
	}
	mount := taskCleanupMount(path)
	if mount == "" {
		return true, retainTaskPath(ctx, db, project, task, path, err, "Docker cleanup refused this path. Inspect it before removing it manually.", checkout)
	}
	if checkout && !sandboxWorktreeClean(ctx, path) {
		return true, retainCheckout(ctx, db, project, task, path, err)
	}
	args := []string{localDocker, "run", "--rm", "--network=none", "--mount", mount, "alpine:3.21", "find", "/task", "-mindepth", "1", "-delete"}
	cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	output, dockerErr := commandOutputArgs(cleanupCtx, "", "docker", args...)
	if dockerErr != nil {
		err = fmt.Errorf("docker cleanup failed after %v: %w: %s", err, dockerErr, strings.TrimSpace(output))
	} else if err = os.Remove(path); err == nil || errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, retainTaskPath(ctx, db, project, task, path, err, "Run `"+taskCleanupCommand(mount, path)+"`.", checkout)
}

func taskCleanupMount(path string) string {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil || resolved != path || !filepath.IsAbs(path) || path == "/" || strings.ContainsAny(path, ",\"\r\n") {
		return ""
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		return ""
	}
	return "type=bind,source=" + path + ",target=/task,bind-recursive=disabled"
}

func taskCleanupCommand(mount, path string) string {
	return "docker " + localDocker + " run --rm --network=none --mount " + shellQuote(mount) + " alpine:3.21 find /task -mindepth 1 -delete && rmdir -- " + shellQuote(path)
}

func retainCheckout(ctx context.Context, db *store.DB, project store.Project, task store.Task, path string, cause error) error {
	help := "Save any work you need before removing this Sandbox."
	if mount := taskCleanupMount(path); mount != "" {
		help += " Then run `" + taskCleanupCommand(mount, path) + "`."
	}
	return retainTaskPath(ctx, db, project, task, path, cause, help, true)
}

func retainTaskPath(ctx context.Context, db *store.DB, project store.Project, task store.Task, path string, cause error, help string, checkout bool) error {
	summary := fmt.Sprintf("%s retained files at %s: %v. %s", taskIDString(task.Seq), path, cause, help)
	return db.CreateNoticeOnce(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_stuck", Summary: summary, DataJSON: fmt.Sprintf(`{"checkout_retained":%t}`, checkout), CreatedAt: currentTime()}, "teardown_path_retained:"+path)
}

func hasRetainedCheckout(ctx context.Context, db *store.DB, taskID int64) (bool, error) {
	var retained bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE task_id=? AND kind='task_stuck' AND json_valid(data_json) AND json_extract(data_json,'$.checkout_retained')=1)`, taskID).Scan(&retained)
	return retained, err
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
		if task.WorktreePath == "" || !pathWithin(legacyPool, task.WorktreePath) {
			continue
		}
		if task.State == store.StateClosed {
			retained, err := hasRetainedCheckout(ctx, db, task.ID)
			if err != nil {
				return err
			}
			if _, err := os.Lstat(task.WorktreePath); !retained || errors.Is(err, fs.ErrNotExist) {
				continue
			}
		}
		poolInUse = true
		break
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
