//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func prepareLegacyWorkspaceResearch(t *testing.T, db *store.DB, project store.Project, workspace string, env []string, home string, task store.Task, includeUnrequestedWorker bool) error {
	t.Helper()
	plan, err := task.AdmittedPlan()
	if err != nil {
		return fmt.Errorf("read admitted plan: %w", err)
	}
	if plan == nil {
		return fmt.Errorf("Task has no admitted plan")
	}
	plan.Execution.RootContext = ""
	planJSON, err := plan.Encode()
	if err != nil {
		return fmt.Errorf("encode legacy plan: %w", err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, planJSON, task.ID); err != nil {
		return fmt.Errorf("store legacy Task plan: %w", err)
	}

	for _, entry := range mustReadDir(t, workspace) {
		if entry.IsDir() || !entry.Type().IsRegular() {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(workspace, entry.Name()))
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(task.WorktreePath, entry.Name()), contents, info.Mode().Perm()); err != nil {
			return err
		}
	}
	if includeUnrequestedWorker {
		worker := filepath.Join(task.WorktreePath, "worker")
		if _, err := os.Stat(filepath.Join(worker, ".git")); os.IsNotExist(err) {
			gitTest(t, env, filepath.Join(workspace, "worker"), "worktree", "add", "--detach", worker, "HEAD")
		} else if err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(home, "research-ready"), []byte("ready\n"), 0o600)
}

func mustReadDir(t *testing.T, path string) []fs.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}
