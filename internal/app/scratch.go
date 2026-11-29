package app

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

func taskRecordDirectory(home string, project store.Project, task store.Task) (string, error) {
	if project.Name == "" || project.Name == "." || project.Name == ".." || filepath.Base(project.Name) != project.Name || strings.ContainsAny(project.Name, `/\\`) {
		return "", fmt.Errorf("unsafe Project name %q for Task directory", project.Name)
	}
	if task.Seq < 1 {
		return "", fmt.Errorf("invalid Task sequence %d for Task directory", task.Seq)
	}
	root, err := filepath.Abs(home)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return filepath.Join(root, "projects", project.Name, "tasks", taskIDString(task.Seq)), nil
}

func taskScratchPath(home string, project store.Project, task store.Task) (string, error) {
	if project.Name == "" || project.Name == "." || project.Name == ".." || filepath.Base(project.Name) != project.Name || strings.ContainsAny(project.Name, `/\\`) {
		return "", fmt.Errorf("unsafe Project name %q for Task scratch", project.Name)
	}
	if task.Seq < 1 {
		return "", fmt.Errorf("invalid Task sequence %d for scratch", task.Seq)
	}
	root, err := filepath.Abs(home)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return filepath.Join(root, "scratch", project.Name, taskIDString(task.Seq)), nil
}

func ensureTaskScratchForTask(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) (string, error) {
	var path string
	err := withSandboxStateLock(ctx, db, func() error {
		var err error
		path, err = ensureTaskScratch(home, project, task)
		return err
	})
	return path, err
}

func ensureTaskScratch(home string, project store.Project, task store.Task) (string, error) {
	path, err := taskScratchPath(home, project, task)
	if err != nil {
		return "", err
	}
	root := filepath.Join(filepath.Dir(filepath.Dir(path)))
	for _, directory := range []string{root, filepath.Dir(path), path} {
		info, err := os.Lstat(directory)
		if err == nil {
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("task scratch path component is not a directory: %s", directory)
			}
			continue
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		if err := os.Mkdir(directory, 0o700); err != nil && !os.IsExist(err) {
			return "", err
		}
	}
	return path, nil
}

func validatedTaskScratchRoot(home string, project store.Project, task store.Task) (string, error) {
	path, err := taskScratchPath(home, project, task)
	if err != nil {
		return "", err
	}
	for _, directory := range []string{filepath.Dir(filepath.Dir(path)), filepath.Dir(path), path} {
		info, err := os.Lstat(directory)
		if os.IsNotExist(err) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("refuse to inspect non-directory Task scratch component %s", directory)
		}
	}
	root, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return root, nil
}

func removeTaskScratch(home string, project store.Project, task store.Task) error {
	path, err := taskScratchPath(home, project, task)
	if err != nil {
		return err
	}
	root := filepath.Join(filepath.Dir(filepath.Dir(path)))
	for _, directory := range []string{root, filepath.Dir(path), path} {
		info, err := os.Lstat(directory)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refuse to remove non-directory Task scratch component %s", directory)
		}
	}
	if err := filepath.WalkDir(path, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o700 != 0o700 {
				return os.Chmod(current, info.Mode().Perm()|0o700)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := os.RemoveAll(path); err != nil {
		return err
	}
	_ = os.Remove(filepath.Dir(path))
	_ = os.Remove(root)
	return nil
}

func exportTaskScratch(ctx context.Context, s *Service, paneID, scratch, taskMarker, projectName, taskID string) error {
	if paneID == "" || scratch == "" || taskMarker == "" {
		return fmt.Errorf("task environment requires a pane, scratch directory, and process marker")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	workerCache, err := ensureWorkerGoBuildCache(home)
	if err != nil {
		return err
	}
	quotedScratch := shellQuote(scratch)
	quotedMarker := shellQuote(taskMarker)
	quotedCache := shellQuote(workerCache)
	command := "export TMPDIR=" + quotedScratch + " GOTMPDIR=" + quotedScratch + " TMP=" + quotedScratch + " TEMP=" + quotedScratch + " POSSE_TASK_TEMP=" + quotedScratch + " POSSE_TASK_ID=" + quotedMarker + " POSSE_TASK_SEQ=" + shellQuote(taskID) + " POSSE_PROJECT=" + shellQuote(projectName) + " POSSE_HOME=" + shellQuote(home) + " GOCACHE=" + quotedCache
	return s.sendLaunchInput(ctx, paneID, command)
}

func exportTaskAuthorGeneration(ctx context.Context, s *Service, paneID string, generation int64) error {
	if paneID == "" || generation < 1 {
		return fmt.Errorf("task author generation requires a pane and positive generation")
	}
	command := "export POSSE_TASK_GENERATION=" + strconv.FormatInt(generation, 10)
	return s.sendLaunchInput(ctx, paneID, command)
}
