//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// A /bin/sh pane reads input in canonical mode, where the tty discards a line
// longer than 4095 bytes. A Worker launch longer than that must still run.
func TestWorkerLaunchLongerThanTTYLineRuns(t *testing.T) {
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()

	argument := strings.Repeat("Posse's long launch argument. ", 200)
	configPath := filepath.Join(fixture.home, "config.toml")
	configText, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	configText = []byte(strings.Replace(string(configText), "[profiles.deep]\nkind = \"claude\"\n", "[profiles.deep]\nkind = \"codex\"\nargs = [\"--long\", "+strconv.Quote(argument)+"]\n", 1))
	if err := os.WriteFile(configPath, configText, 0o600); err != nil {
		t.Fatal(err)
	}
	argsLog := filepath.Join(fixture.root, "codex-args.log")
	agent := "#!/bin/sh\n" +
		"for argument in \"$@\"; do printf '%s\\n' \"$argument\"; done >> " + shellQuote(argsLog) + "\n" +
		"herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent codex --state idle >/dev/null 2>&1\n" +
		"while IFS= read -r line; do herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent codex --state working >/dev/null 2>&1; done\n"
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "codex"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(fixture.root, "long-launch.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Long launch\ndone_when: the Worker runs\n---\nStart with a launch line over the tty limit.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", brief, "--name", "long-launch")
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "relaunch", "t1")

	logged, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(logged), "--long\n"+argument+"\n"); got != 2 {
		t.Fatalf("Worker start and relaunch passed the long argument %d times, want 2:\n%s", got, logged)
	}
	launchPrompt := "Read " + filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "launch.md") + " and follow it.\n"
	if !strings.Contains(string(logged), launchPrompt) {
		t.Fatalf("Worker start omitted its opening prompt %q:\n%s", launchPrompt, logged)
	}
}

// A fish pane cannot source the POSIX launch script, and the agent would start
// without its arguments. The start must fail with a clear error instead.
func TestWorkerLaunchLongerThanTTYLineFailsInFishPane(t *testing.T) {
	fixture := newPRLifecycleFixtureWithPaneShell(t, "fish")
	defer fixture.db.Close()

	configPath := filepath.Join(fixture.home, "config.toml")
	configText, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	argument := strings.Repeat("Posse's long launch argument. ", 200)
	configText = []byte(strings.Replace(string(configText), "[profiles.deep]\nkind = \"claude\"\n", "[profiles.deep]\nkind = \"codex\"\nargs = [\"--long\", "+strconv.Quote(argument)+"]\n", 1))
	if err := os.WriteFile(configPath, configText, 0o600); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(fixture.root, "fish-launch.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Fish launch\ndone_when: the start fails clearly\n---\nStart with a launch line over the tty limit.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	start := exec.Command(fixture.binary, "start", "--brief", brief, "--name", "fish-launch")
	start.Dir, start.Env = fixture.repo, fixture.leadEnv
	output, err := start.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "launch_shell_unsupported") {
		t.Fatalf("start in a fish pane = %v, want launch_shell_unsupported:\n%s", err, output)
	}
	if task := fixture.mustTask(t, "t1"); task.State != store.StateFailed {
		t.Fatalf("Task state = %s, want failed", task.State)
	}
}

// Interactive zsh expands `!` inside double quotes, so the inline launch
// wrapper must not quote `$!`, or the agent never starts (#1693).
func TestWorkerLaunchRunsInInteractiveZshPane(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	fixture := newPRLifecycleFixtureWithPaneShell(t, zsh)
	defer fixture.db.Close()

	started := filepath.Join(fixture.root, "claude-started.log")
	agent := "#!/bin/sh\n" +
		"printf 'started %s\\n' \"$PWD\" >> " + shellQuote(started) + "\n" +
		"herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent claude --state idle >/dev/null 2>&1\n" +
		"while IFS= read -r line; do herdr pane report-agent \"$HERDR_PANE_ID\" --source posse.fake --agent claude --state working >/dev/null 2>&1; done\n"
	if err := os.WriteFile(filepath.Join(fixture.root, "bin", "claude"), []byte(agent), 0o700); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(fixture.root, "zsh-launch.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Zsh launch\ndone_when: the Worker runs\n---\nStart in a zsh pane.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := exec.Command(fixture.binary, "start", "--brief", brief, "--name", "zsh-launch")
	start.Dir, start.Env = fixture.repo, fixture.leadEnv
	output, startErr := start.CombinedOutput()
	if !waitForCondition(20*time.Second, func() bool {
		logged, _ := os.ReadFile(started)
		return strings.Contains(string(logged), "started ")
	}) {
		task := fixture.mustTask(t, "t1")
		read := exec.Command("herdr", "pane", "read", task.PaneID)
		read.Env = fixture.env
		screen, _ := read.CombinedOutput()
		t.Fatalf("the Worker agent never started in the zsh pane: start=%s state=%s screen=%s", output, task.State, screen)
	}
	if startErr != nil {
		t.Fatalf("posse start failed in the zsh pane: %v\n%s", startErr, output)
	}
}
