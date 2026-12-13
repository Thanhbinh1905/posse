package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// releaseTaskSandbox removes a Task's checkout and releases its Sandbox. A
// mirror Task loses its worktrees and its whole Task directory.
func (s *Service) releaseTaskSandbox(ctx context.Context, db *store.DB, project store.Project, task store.Task, clean string, approvedDiscard bool) error {
	sandbox, err := db.SandboxByTask(ctx, task.ID)
	if store.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if sandbox.TaskID != task.ID || sandbox.State != "held" && sandbox.State != "releasing" {
		return nil
	}
	if project.IsWorkspace() && taskRepositoryRoot(project, task) != project.Root {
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
		if err := removeTree(filepath.Dir(sandbox.Path)); err != nil {
			return err
		}
	} else if project.IsWorkspace() {
		if sandbox.State == "held" {
			if err := releaseWorkspaceSandbox(ctx, db, project, sandbox, clean, s.removeSandbox); err != nil {
				if breakErr := breakSandbox(ctx, db, project, task, sandbox, "Sandbox could not be reset during release", err); breakErr != nil {
					return errors.Join(err, breakErr)
				}
				if approvedDiscard {
					return nil
				}
				return err
			}
		}
	} else if err := removeTaskWorktree(ctx, project, task, sandbox.Path); err != nil {
		return err
	}
	return withSandboxStateLock(ctx, db, func() error {
		if sandbox.State == "held" {
			if err := db.BeginSandboxRelease(ctx, sandbox.ID, task.ID); err != nil {
				return err
			}
		}
		return db.FinishSandboxRelease(ctx, sandbox.ID, task.ID)
	})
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

// maintainTornDownTasks deletes the discard bundles of Tasks torn down longer
// than retention ago. Once per Project it also deletes the harness state of
// Tasks torn down before Teardown deleted it.
func maintainTornDownTasks(ctx context.Context, db *store.DB, home string, project store.Project, retention time.Duration, now time.Time) error {
	marker := filepath.Join(home, "projects", project.Name, "harness-home-swept")
	_, err := os.Stat(marker)
	swept := err == nil
	tasks, err := db.Tasks(ctx, project.ID, true)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.State != store.StateTornDown {
			continue
		}
		if !swept {
			if err := removeTaskHarnessState(home, project, task); err != nil {
				return err
			}
		}
		if retention > 0 && task.UpdatedAt <= now.Add(-retention).UnixMilli() {
			if err := removeTree(filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "discard")); err != nil {
				return err
			}
		}
	}
	if swept {
		return nil
	}
	return os.WriteFile(marker, nil, 0o600)
}

const (
	goBuildCacheCap = 10 << 30
	harnessCacheCap = 2 << 30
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

// trimSharedCaches deletes the oldest files of each cache under <home>/cache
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
		limit := int64(harnessCacheCap)
		if entry.Name() == filepath.Base(workerGoBuildCachePath(home)) {
			limit = goBuildCacheCap
		}
		if err := trimCache(filepath.Join(root, entry.Name()), limit, now); err != nil {
			return err
		}
	}
	return os.WriteFile(marker, nil, 0o600)
}

func trimCache(root string, limit int64, now time.Time) error {
	type cacheFile struct {
		path     string
		size     int64
		modified time.Time
	}
	var files []cacheFile
	var total int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		files = append(files, cacheFile{path, info.Size(), info.ModTime()})
		total += info.Size()
		return nil
	})
	if err != nil || total <= limit {
		return err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].modified.Before(files[j].modified) })
	for _, file := range files {
		if total <= limit || now.Sub(file.modified) < cacheMinAge {
			break
		}
		if err := os.Remove(file.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		total -= file.size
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
		err := errors.Join(maintainTornDownTasks(maintenanceCtx, db, home, project, retention, now), trimSharedCaches(home, now))
		if err != nil && !errors.Is(err, context.Canceled) {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("home maintenance: %w", err))
		}
	}()
}
