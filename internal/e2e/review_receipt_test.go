//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

// commitFile commits a real change: squash merges drop empty commits.
func commitFile(t *testing.T, f *prLifecycleFixture, task store.Task, name, message string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(task.WorktreePath, name), []byte(message+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, task.WorktreePath, "add", name)
	gitTest(t, f.env, task.WorktreePath, "commit", "-m", message)
}
