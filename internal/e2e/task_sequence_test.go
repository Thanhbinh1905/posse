//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestStartUsesProjectNextTaskSequenceWithoutTaskRows(t *testing.T) {
	h := newIntentCLIHarness(t)
	f := h.newProject(t, "next-task-sequence")
	if err := f.openDB(t, func(db *store.DB) error {
		tasks, err := db.Tasks(context.Background(), f.project.ID, true)
		if err != nil {
			return err
		}
		if len(tasks) != 0 {
			t.Fatalf("fixture has %d Task rows, want none", len(tasks))
		}
		_, err = db.ExecContext(context.Background(), `UPDATE projects SET next_seq=253 WHERE id=?`, f.project.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(f.root, "brief.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Admit t253\ndone_when: the Worker launches\n---\nCreate a small change.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output := f.run(t, "", "start", "--brief", brief, "--name", "admit-t253")
	if code != 0 {
		t.Fatalf("posse start: exit=%d output=%s", code, output)
	}
	if !strings.Contains(output, `task: t253`) {
		t.Fatalf("posse start output = %s, want task: t253", output)
	}
	if err := f.openDB(t, func(db *store.DB) error {
		task, err := db.Task(context.Background(), f.project.ID, "t253")
		if err != nil {
			return err
		}
		if task.Branch != "posse/t253" {
			t.Errorf("Task branch = %q, want posse/t253", task.Branch)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
