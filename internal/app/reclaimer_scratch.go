package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

func gitWorktreeRegistered(ctx context.Context, repositoryRoot, path string) (bool, error) {
	expected, err := filepath.Abs(path)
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
		registered, err := filepath.Abs(strings.TrimPrefix(line, "worktree "))
		if err != nil {
			return false, err
		}
		if filepath.Clean(registered) == filepath.Clean(expected) {
			return true, nil
		}
	}
	return false, nil
}

func removeTaskScratchWorktrees(ctx context.Context, repositoryRoot, scratchRoot string) error {
	root, err := filepath.Abs(scratchRoot)
	if err != nil {
		return err
	}
	output, err := gitOutput(ctx, repositoryRoot, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	var registered string
	remove := func() error {
		if registered == "" {
			return nil
		}
		path, err := filepath.Abs(registered)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
			return nil
		}
		if _, err := gitOutput(ctx, repositoryRoot, "worktree", "remove", "--force", path); err != nil {
			return fmt.Errorf("remove scratch worktree registration %s: %w", path, err)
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
	return remove()
}
