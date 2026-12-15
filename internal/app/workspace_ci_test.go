package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func TestWorkspacePRWatchRetriesCancelledCheckWithoutCIFixRound(t *testing.T) {
	configText := `[defaults]
delivery = "local"
review = "none"
auto_teardown = "never"
[repositories.worker]
delivery = "pr"
[review_loop]
enabled = true
max_rounds = 3
block_at = "P1"
[ci_loop]
max_fix_rounds = 3
rerun_cancelled = 1
`
	fixture := newWorkspaceMergeFixture(t, configText, []string{"worker"}, []string{"worker"})
	ctx := context.Background()
	workerRoot := filepath.Join(fixture.workspace, "worker")
	remote := filepath.Join(fixture.root, "remotes", "worker.git")
	gitTest(t, workerRoot, "remote", "set-url", "origin", "https://github.com/acme/worker.git")
	gitTest(t, workerRoot, "config", "remote.origin.pushurl", remote)
	gitTest(t, workerRoot, "config", "url.file://"+remote+".insteadOf", "https://github.com/acme/worker.git")

	repo := fixture.repos()["worker"]
	repo.PRURL = "https://github.com/acme/worker/pull/7"
	repo.GatedSHA = strings.TrimSpace(gitTest(t, repo.WorktreePath, "rev-parse", "refs/heads/"+fixture.task.Branch))
	repo.State = store.TaskRepoMerge
	if err := fixture.db.UpdateTaskRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}

	brief := []byte("---\ntype: change\ntitle: Workspace CI loop\ndone_when: checks pass\nrepos: [worker]\n---\nKeep the workspace member changes.\n")
	plan, err := taskplan.Resolve(taskplan.Request{
		Brief: taskplan.Select("brief", "workspace.md", brief),
		Execution: taskplan.Execution{Scope: "workspace", Base: "main", Target: "main", Members: []taskplan.Member{{
			Name: "worker", Path: "worker", Base: "main", Target: "main", Delivery: "pr",
		}}},
		Launch:   taskplan.Launch{ProfileName: "author", Profile: config.Profile{Kind: "claude"}},
		Delivery: "local", Autonomy: config.Autonomy{Review: "ask", Merge: "ask"},
		Paths: taskplan.Paths{Scratch: filepath.Join(fixture.home, "scratch", "stack", "t1"), Output: filepath.Join(fixture.home, "projects", "stack", "tasks", "t1")},
		ValidationLoops: &taskplan.ValidationLoops{
			Review: taskplan.ReviewLoop{Enabled: true, MaxRounds: 3, BlockAt: "P1"},
			CI:     config.CILoop{MaxFixRounds: 3, RerunCancelled: 1},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, fixture.task.ID, encoded); err != nil {
		t.Fatal(err)
	}

	bin := filepath.Join(fixture.root, "bin")
	logPath := filepath.Join(fixture.root, "gh.log")
	ghScript := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$POSSE_TEST_GH_LOG"
case "$1 $2" in
  "pr view") cat "$POSSE_TEST_GH_VIEW" ;;
  "run rerun") printf 'rerun requested\n' ;;
  "run view") printf 'unit failed log\n' ;;
  *) exit 90 ;;
esac
`
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(ghScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("POSSE_TEST_GH_LOG", logPath)
	view, err := json.Marshal(map[string]any{
		"url": repo.PRURL, "state": "OPEN", "headRefOid": repo.GatedSHA, "baseRefName": "main", "mergeable": "MERGEABLE", "reviewDecision": "REVIEW_REQUIRED",
		"statusCheckRollup": []any{map[string]any{
			"__typename": "CheckRun", "name": "unit", "status": "COMPLETED", "conclusion": "CANCELLED",
			"detailsUrl": "https://github.com/acme/worker/actions/runs/123/job/456", "databaseId": 456,
			"checkSuite": map[string]any{"workflowRun": map[string]any{"databaseId": 123}},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	viewPath := filepath.Join(fixture.root, "gh-view.json")
	if err := os.WriteFile(viewPath, view, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GH_VIEW", viewPath)

	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET pane_id='w2:p1',pane_label='posse:stack:t1',agent_status='idle' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	fake := fixture.service.Herdr.(*herdr.Fake)
	fake.SnapshotValue.Panes = append(fake.SnapshotValue.Panes, herdr.Pane{
		PaneID: "w2:p1", WorkspaceID: "w2", Label: "posse:stack:t1", CWD: fixture.task.WorktreePath, Agent: "claude", AgentStatus: "idle",
	})
	poll := func() {
		t.Helper()
		if err := fixture.service.maintainProjectWatch(ctx, fixture.db, fixture.project); err != nil {
			t.Fatal(err)
		}
		if !fixture.service.waitForWatchMaintenance(5 * time.Second) {
			t.Fatal("workspace member PR poll did not finish")
		}
	}
	poll()
	for _, query := range []string{
		`UPDATE project_watch_state SET pr_polled_at=0 WHERE project_id=?`,
		`UPDATE member_pr_poll_state SET pr_polled_at=0 WHERE project_id=? AND repo='worker'`,
	} {
		if _, err := fixture.db.ExecContext(ctx, query, fixture.project.ID); err != nil {
			t.Fatal(err)
		}
	}
	poll()
	var rounds, reruns, queued int
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM validation_fix_rounds WHERE ship_task_id=? AND kind='ci'`, fixture.task.ID).Scan(&rounds); err != nil || rounds != 0 {
		t.Fatalf("workspace CI fix rounds=%d err=%v, want none for a cancelled check", rounds, err)
	}
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='ci_rerun_requested'`, fixture.task.ID).Scan(&reruns); err != nil || reruns != 1 {
		t.Fatalf("workspace CI rerun notices=%d err=%v", reruns, err)
	}
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE task_id=? AND status='queued'`, fixture.task.ID).Scan(&queued); err != nil || queued != 0 {
		t.Fatalf("workspace queued CI instructions=%d err=%v, want none", queued, err)
	}
	observation, err := fixture.db.LatestMemberPRObservation(ctx, fixture.task.ID, "worker")
	if err != nil || decodeChecks(observation.Checks).State != "PENDING" {
		t.Fatalf("workspace cancelled check observation=%+v err=%v, want pending", observation, err)
	}
	log, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(log), "run rerun --failed 123 --repo acme/worker") != 1 {
		t.Fatalf("workspace rerun commands = %q", log)
	}
}
