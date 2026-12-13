//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestHistoricalMultiIssuePublishKeepsClosingLinks(t *testing.T) {
	t.Parallel()
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	briefPath := filepath.Join(fixture.root, "change.md")
	initial := "---\ntype: change\ntitle: PR lifecycle change\ndone_when: committed change exists\n---\nCreate a committed change.\n"
	if err := os.WriteFile(briefPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.runStartWithStoreBusyRetry(t, briefPath, "pr-lifecycle-change")
	// This fixture represents an old Task, not a newly admitted contract.
	stopBackgroundWatch(t, fixture)
	task := fixture.mustTask(t, "t1")
	tx, err := fixture.db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, statement := range []string{
		`UPDATE tasks SET plan_json='' WHERE id=?`,
		`DELETE FROM task_plan_revisions WHERE task_id=?`,
		`UPDATE task_launch_identities SET plan_revision=0 WHERE task_id=?`,
	} {
		if _, err := tx.ExecContext(context.Background(), statement, task.ID); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.PersistTask(context.Background(), task.ID); err != nil {
		t.Fatal(err)
	}

	stored := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	historical := strings.Replace(initial, "done_when: committed change exists\n", "done_when: committed change exists\nissues: [12, 16]\nrefs: [18]\n", 1)
	if err := os.WriteFile(stored, []byte(historical), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "signal-gates", "t1"), []byte("release\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.waitTaskState(t, "t1", store.StateDone)
	if after, err := os.ReadFile(stored); err != nil || !bytes.Equal(after, []byte(historical)) {
		t.Fatalf("historical Brief was rewritten: %s %v", after, err)
	}
	calls, err := os.ReadFile(fixture.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"Closes #12", "Closes #16", "Refs #18"} {
		if !strings.Contains(string(calls), expected) {
			t.Errorf("historical publish lost %q: %s", expected, calls)
		}
	}
}
