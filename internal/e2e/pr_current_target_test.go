//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func writePRLifecycleProjectConfig(t *testing.T, fixture *prLifecycleFixture, content string) {
	t.Helper()
	projectConfig := filepath.Join(fixture.home, "projects", "shop", "config.toml")
	if err := os.MkdirAll(filepath.Dir(projectConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectConfig, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPRMergeDistinguishesCleanAndProtectedBehindPRs(t *testing.T) {
	t.Parallel()
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	writePRLifecycleProjectConfig(t, fixture, "[autonomy]\nmerge = \"auto\"\n")
	ids := []string{"t1", "t2", "t3"}
	for _, id := range ids {
		brief := filepath.Join(fixture.root, "behind-"+id+".md")
		if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Behind change "+id+"\ndone_when: committed change exists\n---\nMake a change.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		fixture.startAndComplete(t, brief, id)
		if output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "merge", id); !strings.Contains(output, "merging") {
			t.Fatalf("%s PR did not open: %s", id, output)
		}
	}
	tasks := map[string]store.Task{}
	for _, id := range ids {
		tasks[id] = fixture.mustTask(t, id)
	}
	openPull := func(id, mergeable string) fakePull {
		return fakePull{alias: "pr" + strings.TrimPrefix(id, "t"), state: "OPEN", checks: "SUCCESS", review: "APPROVED", mergeable: mergeable, head: tasks[id].GatedSHA}
	}
	fixture.writeGraphQLPulls(t, openPull("t1", "MERGEABLE"), openPull("t2", "MERGEABLE"), openPull("t3", "MERGEABLE"))
	fixture.showUntilGreen(t, "t1", tasks["t1"].GatedSHA)
	if output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "merge", "t1", "--execute"); !strings.Contains(output, "merging") {
		t.Fatalf("t1 PR did not merge: %s", output)
	}
	firstMerge := fixture.mergeOnLocalOrigin(t, tasks["t1"], "t1")
	if err := os.Remove(fixture.ghMerge); err != nil {
		t.Fatal(err)
	}
	if _, err := gitCommand(fixture.env, fixture.remote, "merge-base", "--is-ancestor", firstMerge, tasks["t2"].GatedSHA); err == nil {
		t.Fatal("t2 already contains the new target tip; the scenario needs a behind PR")
	}

	merged := fakePull{alias: "pr1", state: "MERGED", checks: "SUCCESS", review: "APPROVED", mergeable: "MERGEABLE", mergeCommit: firstMerge, head: tasks["t1"].GatedSHA}
	var readyBefore int
	if err := fixture.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='merge_ready'`, tasks["t3"].ID).Scan(&readyBefore); err != nil {
		t.Fatal(err)
	}
	behindProtected := openPull("t3", "MERGEABLE")
	behindProtected.mergeStateStatus = "BEHIND"
	fixture.writeGraphQLPulls(t, merged, openPull("t2", "MERGEABLE"), behindProtected)
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "status", "t2")

	fixture.requireNotice(t, "t3", "pr_conflict")

	// The clean-but-behind PR stays merging with no instruction and merges.
	if current := fixture.mustTask(t, "t2"); legacyState(current) != stateMerging {
		t.Fatalf("clean-but-behind t2 left merging: %s", current.State)
	}
	if output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "merge", "t2", "--execute"); !strings.Contains(output, "merging") {
		t.Fatalf("clean-but-behind t2 did not merge: %s", output)
	}
	if _, err := os.Stat(fixture.ghMerge); err != nil {
		t.Fatalf("clean-but-behind t2 did not reach the forge merge command: %v", err)
	}

	var ready int
	if err := fixture.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='merge_ready'`, tasks["t3"].ID).Scan(&ready); err != nil || ready != readyBefore {
		t.Fatalf("BEHIND protected PR emitted merge_ready: before=%d after=%d err=%v", readyBefore, ready, err)
	}

	// The protected-behind PR merges nothing and asks its Worker once to refresh.
	if err := os.Remove(fixture.ghMerge); err != nil {
		t.Fatal(err)
	}
	// A delivered refresh makes done stale; a working Worker keeps it queued.
	client := &herdr.Client{Binary: "herdr", Env: fixture.env}
	if _, err := client.Run(context.Background(), "pane", "report-agent", tasks["t3"].PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "working"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "merge", "t3", "--execute"); !strings.Contains(output, "outcome: deferred") || !strings.Contains(output, "behind") {
			t.Fatalf("behind t3 did not report the cause and defer: %s", output)
		}
	}
	if _, err := os.Stat(fixture.ghMerge); !os.IsNotExist(err) {
		t.Fatalf("behind t3 reached the forge merge command: %v", err)
	}
	var refreshes int
	if err := fixture.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=? AND body LIKE '%is behind%'`, tasks["t3"].ID).Scan(&refreshes); err != nil || refreshes != 1 {
		t.Fatalf("behind t3 refresh messages = %d, %v; want 1", refreshes, err)
	}

	// The Worker takes the request and declares done without updating.
	if err := os.WriteFile(filepath.Join(fixture.root, "pause-fix-commit"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(context.Background(), "pane", "report-agent", tasks["t3"].PaneID, "--source", "posse.fake", "--agent", "claude", "--state", "idle"); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(20*time.Second, func() bool { return !fixture.mustTask(t, "t3").Done() }) {
		t.Fatal("t3 did not receive the request")
	}
	workerEnv := setEnv(fixture.env, "HERDR_PANE_ID", tasks["t3"].PaneID)
	// Signal is refused while the delivery is still being recorded.
	worktree := fixture.mustTask(t, "t3").WorktreePath
	if !waitForCondition(20*time.Second, func() bool {
		command := exec.Command(fixture.binary, "signal", "done", "Nothing to change", "--pr", "https://github.com/acme/shop/pull/19")
		command.Dir, command.Env = worktree, workerEnv
		return command.Run() == nil
	}) {
		t.Fatal("t3 Worker could not declare done again")
	}
	for range 2 {
		output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "merge", "t3", "--execute")
		if !strings.Contains(output, "outcome: deferred") {
			t.Fatalf("t3 did not defer after the second done: %s", output)
		}
	}
	var n int
	if err := fixture.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM messages WHERE task_id=? AND body LIKE '%is behind%'`, tasks["t3"].ID).Scan(&n); err != nil || n != 2 {
		t.Fatalf("refresh messages after a done without an update = %d; want 2", n)
	}
}
