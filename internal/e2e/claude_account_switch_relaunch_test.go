//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
)

// The User switches Claude accounts and approves resuming the old account's
// sessions in their own Claude. A Worker relaunched after the switch resumes
// its session without Claude's account dialog, whose default answer exits. The
// closed Task keeps the token totals of both launches.
func TestRelaunchAfterClaudeAccountSwitch(t *testing.T) {
	if _, err := confine.ABI(); err != nil {
		t.Skipf("Landlock unavailable: %v", err)
	}
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	fixture.env = setEnv(fixture.env, "POSSE_TEST_CONFINE", "1")
	fixture.leadEnv = setEnv(fixture.leadEnv, "POSSE_TEST_CONFINE", "1")

	claudeDir := envValue(fixture.env, "CLAUDE_CONFIG_DIR")
	login := func(account, approvals string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(claudeDir, ".credentials.json"), []byte(account+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		state := `{"oauthAccount":{"accountUuid":"` + account + `"},"approvedAccountMoves":{` + approvals + `}}`
		if err := os.WriteFile(filepath.Join(claudeDir, ".claude.json"), []byte(state), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	login("acc-3", "")

	// Like Claude resuming a session acc-3 started: a different login without
	// an approved move shows the dialog, and the first Enter exits.
	// Each launch writes one request on two lines to its own session file.
	exitFlag := filepath.Join(fixture.root, "agent-exit")
	agent := "#!/bin/sh\n" +
		"herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent claude --state idle >/dev/null 2>&1\n" +
		"account=$(cat \"$CLAUDE_CONFIG_DIR/.credentials.json\")\n" +
		"approved=$(python3 -c 'import json, os, sys; print(json.load(open(os.environ[\"CLAUDE_CONFIG_DIR\"] + \"/.claude.json\")).get(\"approvedAccountMoves\", {}).get(\"acc-3>\" + sys.argv[1], False))' \"$account\")\n" +
		"if [ \"$account\" != acc-3 ] && [ \"$approved\" != True ]; then IFS= read -r line; exit 0; fi\n" +
		"mkdir -p \"$CLAUDE_CONFIG_DIR/projects/p\"\n" +
		"for output in 1 30; do echo '{\"type\":\"assistant\",\"message\":{\"id\":\"msg_'$$'\",\"model\":\"claude-test\",\"usage\":{\"input_tokens\":2,\"cache_read_input_tokens\":500,\"cache_creation_input_tokens\":40,\"output_tokens\":'$output'}}}'; done > \"$CLAUDE_CONFIG_DIR/projects/p/$$.jsonl\"\n" +
		"(while [ ! -e " + shellQuote(exitFlag) + " ]; do sleep 0.1; done; kill $$) &\n" +
		"while IFS= read -r line; do herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent claude --state working >/dev/null 2>&1; done\n"
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "claude"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(fixture.root, "account-switch.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Account switch relaunch\ndone_when: relaunch succeeds\n---\nRelaunch after a Claude account switch.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", brief, "--name", "account-switch")
	initial := fixture.mustTask(t, "t1")

	if err := os.WriteFile(exitFlag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	if err := os.Remove(exitFlag); err != nil {
		t.Fatal(err)
	}
	login("acc-1", `"acc-3>acc-1":true`)

	command := exec.Command(fixture.binary, "relaunch", "t1")
	command.Dir, command.Env = fixture.repo, fixture.leadEnv
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("relaunch after the account switch failed: %v\n%s", err, output)
	}
	current := fixture.mustTask(t, "t1")
	if legacyState(current) != stateWorking || current.Launches != initial.Launches+1 {
		t.Fatalf("relaunch: state=%s launches %d -> %d, want working and one more launch\n%s", current.State, initial.Launches, current.Launches, output)
	}

	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "close", "t1", "--discard", "--user-approved", "drop it")
	status := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "status", "t1")
	if want := "claude-test,4,1000,80,60,2,0"; !strings.Contains(status, want) {
		t.Fatalf("closed Task status lacks the totals %q of both launches:\n%s", want, status)
	}
}
