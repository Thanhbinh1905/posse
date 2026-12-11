package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/execution"
)

type worktreeRemovalError struct {
	path string
	err  error
}

func (e *worktreeRemovalError) Error() string {
	return fmt.Sprintf("remove worktree %s: %v", e.path, e.err)
}
func (e *worktreeRemovalError) Unwrap() error { return e.err }

func validateDirectoryPath(root, target string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	target, err = filepath.Abs(target)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(root, target)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("path %s is outside validated root %s", target, root)
	}
	current := root
	paths := []string{current}
	if relative != "." {
		for _, component := range strings.Split(relative, string(filepath.Separator)) {
			current = filepath.Join(current, component)
			paths = append(paths, current)
		}
	}
	for _, path := range paths {
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refuse to use non-directory or symlink path component %s", path)
		}
	}
	return nil
}

func gitWorktreeRegistered(ctx context.Context, repositoryRoot, path string) (bool, error) {
	expected, err := execution.CanonicalPath(path)
	if err != nil {
		return false, err
	}
	output, err := gitOutput(ctx, repositoryRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	for _, line := range strings.Split(output, "\n") {
		if !strings.HasPrefix(line, "worktree ") {
			continue
		}
		registered, err := execution.CanonicalPath(strings.TrimPrefix(line, "worktree "))
		if err != nil {
			return false, err
		}
		if registered == expected {
			return true, nil
		}
	}
	return false, nil
}

func removeTaskScratchWorktrees(ctx context.Context, repositoryRoot, scratchRoot string) error {
	root, err := execution.CanonicalPath(scratchRoot)
	if err != nil {
		return err
	}
	output, err := gitOutput(ctx, repositoryRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	var registered string
	var retained error
	remove := func() error {
		if registered == "" {
			return nil
		}
		path, err := execution.CanonicalPath(registered)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			return nil
		}
		if err := validateDirectoryPath(scratchRoot, filepath.Join(scratchRoot, relative)); err != nil {
			if !isPermissionError(err) {
				return err
			}
			if retained == nil {
				retained = &worktreeRemovalError{path: path, err: err}
			}
			return nil
		}
		if _, err := gitOutput(ctx, repositoryRoot, "worktree", "remove", "--force", path); err != nil {
			failure := &worktreeRemovalError{path: path, err: err}
			if !isPermissionError(err) {
				return failure
			}
			if retained == nil {
				retained = failure
			}
		}
		return nil
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, "worktree ") {
			if err := remove(); err != nil {
				return err
			}
			registered = strings.TrimPrefix(line, "worktree ")
		} else if line == "" {
			if err := remove(); err != nil {
				return err
			}
			registered = ""
		}
	}
	if err := remove(); err != nil {
		return err
	}
	return retained
}
