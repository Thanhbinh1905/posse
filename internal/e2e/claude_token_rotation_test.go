//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
)

func TestClaudeWorkerSurvivesExternalTokenRotation(t *testing.T) {
	if _, err := confine.ABI(); err != nil {
		t.Skipf("Landlock unavailable: %v", err)
	}
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	f.env = setEnv(f.env, "POSSE_TEST_CONFINE", "1")
	f.leadEnv = setEnv(f.leadEnv, "POSSE_TEST_CONFINE", "1")
	claudeDir := envValue(f.env, "CLAUDE_CONFIG_DIR")
	credentials := filepath.Join(claudeDir, ".credentials.json")
	if err := os.WriteFile(credentials, []byte("original-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The harness reads credentials again after a different session rotates
	// them. The launch, private config and inherited Landlock are real.
	agent := `#!/bin/sh
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null 2>&1
IFS= read -r line
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1
cat "$CLAUDE_CONFIG_DIR/.credentials.json" > "$TMPDIR/initial-token"
while [ ! -f "$POSSE_TEST_ROOT/rotated-token" ]; do sleep 0.05; done
if [ "$(cat "$CLAUDE_CONFIG_DIR/.credentials.json")" != "$(cat "$POSSE_TEST_ROOT/rotated-token")" ]; then
  echo 'Worker still reads revoked credentials after token rotation' > "$TMPDIR/rotation-result"
  exit 1
fi
if sh -c 'echo tampered > "$CLAUDE_CONFIG_DIR/.credentials.json"' 2>/dev/null; then
  echo 'User credentials unexpectedly writable' > "$TMPDIR/rotation-result"
  exit 1
fi
if sh -c ` + shellQuote("echo tampered > "+shellQuote(filepath.Join(claudeDir, "settings.json"))) + ` 2>/dev/null; then
  echo 'User config unexpectedly writable' > "$TMPDIR/rotation-result"
  exit 1
fi
echo 'continued after rotation; User config writes denied' > "$TMPDIR/rotation-result"
while IFS= read -r line; do herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1; done
`
	if err := os.WriteFile(filepath.Join(f.root, "bin", "claude"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(f.root, "oauth-rotation.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Survive OAuth rotation\ndone_when: Worker continues after rotation\n---\nKeep working after another session refreshes the token.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "oauth-rotation")
	scratch := filepath.Join(f.home, "scratch", f.project.Name, "t1")
	if !waitForCondition(5*time.Second, func() bool {
		data, err := os.ReadFile(filepath.Join(scratch, "initial-token"))
		return err == nil && strings.TrimSpace(string(data)) == "original-token"
	}) {
		t.Fatal("Worker did not read the initial credentials")
	}
	next := filepath.Join(claudeDir, ".credentials.json.next")
	if err := os.WriteFile(next, []byte("rotated-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, credentials); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "rotated-token"), []byte("rotated-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var result []byte
	if !waitForCondition(5*time.Second, func() bool {
		result, _ = os.ReadFile(filepath.Join(scratch, "rotation-result"))
		return len(result) > 0
	}) {
		t.Fatal("Worker did not continue after token rotation")
	}
	if got := strings.TrimSpace(string(result)); got != "continued after rotation; User config writes denied" {
		t.Fatal(got)
	}
	t.Log(strings.TrimSpace(string(result)))
}
