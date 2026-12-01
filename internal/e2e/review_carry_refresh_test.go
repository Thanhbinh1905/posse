//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

func advanceMainWithFile(t *testing.T, f *prLifecycleFixture, name string) {
	t.Helper()
	gitTest(t, f.env, f.repo, "switch", "main")
	if err := os.WriteFile(filepath.Join(f.repo, name), []byte(name+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, f.repo, "add", name)
	gitTest(t, f.env, f.repo, "commit", "-m", "advance target with "+name)
	gitTest(t, f.env, f.repo, "push", "origin", "main")
}
