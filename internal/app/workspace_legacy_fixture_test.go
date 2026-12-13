package app

import (
	"context"
	"os"
	"path/filepath"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (f *workspaceMergeFixture) acquireLegacySandbox(ctx context.Context, task store.Task, members []taskMember) error {
	path := filepath.Join(f.home, "pool", f.project.Name, "sandbox-1")
	sandbox, err := f.db.CreateTaskSandbox(ctx, f.project.ID, task.ID, path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	rows := make([]store.TaskRepo, 0, len(members))
	for _, member := range members {
		worktree := filepath.Join(path, member.Path)
		if _, err := gitOutput(ctx, member.Root, "worktree", "add", "-b", task.Branch, worktree, member.BaseRef); err != nil {
			return err
		}
		rows = append(rows, store.TaskRepo{Repo: member.Name, WorktreePath: worktree, BaseRef: member.BaseRef, TargetBranch: member.TargetBranch, MergeMode: member.MergeMode})
	}
	if err := f.db.CreateTaskRepos(ctx, task.ID, rows); err != nil {
		return err
	}
	return f.db.UpdateTaskSandboxPath(ctx, task.ID, sandbox.ID, path)
}
