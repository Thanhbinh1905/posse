//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// TestWorkspaceResearchTeardownPreservesMemberAndRootAttachments exercises Report,
// ack, and Teardown for one- and two-Member Research Tasks in distinct workspace Sandboxes.
func TestWorkspaceResearchTeardownPreservesMemberAndRootAttachments(t *testing.T) {
	t.Parallel()
	root := newFixtureRoot(t, fixturePrefix("workspace-research-"))
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	build.Env = isolatedE2EEnv(t, root)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	pool := filepath.Join(root, "posse", "tasks")
	leadLog := filepath.Join(root, "lead.log")
	fakeAgent := `#!/bin/sh
herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null 2>&1
case "$PWD/" in
  "$POSSE_E2E_POOL/"*)
    IFS= read -r prompt || exit 0
    herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state working >/dev/null 2>&1
    until [ -e "$POSSE_TEST_ROOT/research-ready" ]; do sleep 0.05; done
    rm -f "$POSSE_TEST_ROOT/research-ready"
    mode=$(cat "$POSSE_TEST_ROOT/research-mode" 2>/dev/null || true)
    rm -f "$POSSE_TEST_ROOT/research-mode"
    printf 'Report for %s\n' "$PWD" > report.md
      if [ "$mode" = deep-untracked-git ]; then
        printf 'deep root evidence\n' > root-evidence.txt
        printf 'deep workspace context\n' > workspace-note.txt
      else
        printf 'root evidence\n' > root-evidence.txt
        printf 'updated workspace context\n' > workspace-note.txt
      fi
      printf 'See root-evidence.txt and workspace-note.txt\n' >> report.md
    if [ "$mode" = nested-git ] || [ "$mode" = deep-untracked-git ]; then
      mkdir -p git-evidence
      git -C git-evidence init -q -b main
      printf 'ignored.txt\n' > git-evidence/.git/info/exclude
      printf 'nested Git proof\n' > git-evidence/proof.txt
      printf 'untracked nested evidence\n' > git-evidence/notes.txt
      printf 'ignored nested file\n' > git-evidence/ignored.txt
      git -C git-evidence add proof.txt && git -C git-evidence commit -qm 'nested evidence' || exit 0
      printf 'See git-evidence/proof.txt\n' >> report.md
      if [ "$mode" = deep-untracked-git ]; then
        mkdir -p git-evidence/deeper
        git -C git-evidence/deeper init -q -b main
        printf 'deep tracked evidence\n' > git-evidence/deeper/tracked.txt
        git -C git-evidence/deeper add tracked.txt && git -C git-evidence/deeper commit -qm 'deep evidence' || exit 0
        printf 'deep untracked evidence\n' > git-evidence/deeper/untracked.txt
        printf 'See git-evidence/deeper/tracked.txt\n' >> report.md
      fi
    fi
    for member in */; do
      [ -e "$member/.git" ] || continue
      printf 'committed evidence from %s\n' "$member" > "${member}evidence.txt"
      git -C "$member" add evidence.txt && git -C "$member" commit -qm "evidence from $member" || exit 0
      printf 'untracked evidence from %s\n' "$member" > "${member}untracked.txt"
    done
    tries=0
    set -- --file root-evidence.txt --file workspace-note.txt
    for path in */evidence.txt */untracked.txt git-evidence/proof.txt git-evidence/notes.txt git-evidence/deeper/tracked.txt git-evidence/deeper/untracked.txt; do
      [ ! -f "$path" ] || set -- "$@" --file "$path"
    done
    until posse signal done 'Research report ready' --report report.md "$@" >/dev/null 2>&1; do
      tries=$((tries + 1)); [ "$tries" -lt 100 ] || break; sleep 0.1
    done
    herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle >/dev/null 2>&1
    while IFS= read -r line; do :; done
    ;;
  *)
    printf 'lead in %s\n' "$PWD" >> "$POSSE_E2E_LEAD_LOG"
    while IFS= read -r line; do printf '%s\n' "$line" >> "$POSSE_E2E_LEAD_LOG"; done
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte(fakeAgent), 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedE2EEnv(t, root)
	for key, value := range map[string]string{
		"POSSE_TEST_ROOT": root, "POSSE_E2E_POOL": pool, "POSSE_E2E_LEAD_LOG": leadLog,
		"PATH":            binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GIT_AUTHOR_NAME": "Posse E2E", "GIT_AUTHOR_EMAIL": "posse-e2e@example.test",
		"GIT_COMMITTER_NAME": "Posse E2E", "GIT_COMMITTER_EMAIL": "posse-e2e@example.test",
	} {
		env = setEnv(env, key, value)
	}
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(root, "posse"), filepath.Join(root, "claude", "skills")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	config := "delivery = \"local\"\n[lead]\nharness = \"claude\"\n\n[defaults]\nauto_teardown = \"finished\"\n\n[pool]\nkeep_idle = 10\n\n[profiles.deep]\nharness = \"claude\"\n\n[dispatch]\ndefault = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(root, "posse", "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}

	workspace := filepath.Join(root, "stack")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		"workspace-note.txt":    "initial workspace context\n",
		"unchanged-context.txt": "unchanged shared context\n",
	} {
		if err := os.WriteFile(filepath.Join(workspace, path), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, member := range []string{"backend", "worker"} {
		repo := filepath.Join(workspace, member)
		if err := os.MkdirAll(repo, 0o700); err != nil {
			t.Fatal(err)
		}
		gitTest(t, env, repo, "init", "-q", "-b", "main")
		if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte(member+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		gitTest(t, env, repo, "add", "README.md")
		gitTest(t, env, repo, "commit", "-qm", "initial "+member)
	}

	client := herdr.NewWithEnv("herdr", env)
	startServer(t, client)
	if _, err := client.Run(context.Background(), "integration", "install", "claude"); err != nil {
		t.Fatal(err)
	}
	leadPane, err := createWorkspace(client, workspace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Run(context.Background(), "pane", "run", leadPane.RootPane.PaneID, "posse up --yes"); err != nil {
		t.Fatalf("start workspace Lead: %v", err)
	}
	if ok, reason := waitForEvent(t, func() bool {
		log, _ := os.ReadFile(leadLog)
		return strings.Contains(string(log), "lead in "+workspace)
	}, nil); !ok {
		screen, _ := client.Run(context.Background(), "pane", "read", leadPane.RootPane.PaneID, "--lines", "40")
		t.Fatalf("workspace Lead did not start: %s: %s", reason, screen)
	}
	leadEnv := setEnv(env, "HERDR_ENV", "1")
	leadEnv = setEnv(leadEnv, "HERDR_PANE_ID", leadPane.RootPane.PaneID)
	leadEnv = setEnv(leadEnv, "HERDR_WORKSPACE_ID", leadPane.Workspace.WorkspaceID)

	db, err := store.Open(filepath.Join(root, "posse"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.ProjectByName(context.Background(), "stack")
	if err != nil || !project.IsWorkspace() {
		t.Fatalf("workspace Project = %#v, %v", project, err)
	}
	runPosse(t, binary, workspace, leadEnv, "config", "set", "profiles.deep.model", "model-author")

	sandboxIDs := map[int64]bool{}
	var firstReportDigest string
	for _, test := range []struct {
		taskID, title, name string
		members             []string
		scenario            string
		nestedGit           bool
		deepUntracked       bool
		unrequestedMember   bool
		updateProject       bool
	}{
		{taskID: "t1", title: "Inspect backend member", name: "inspect-backend-member", members: []string{"backend"}},
		{taskID: "t2", title: "Inspect both members", name: "inspect-both-members", members: []string{"backend", "worker"}},
		{taskID: "t3", title: "Preserve unrequested Member commit", name: "preserve-unrequested", members: []string{"backend"}, scenario: "unrequested-member", unrequestedMember: true},
		{taskID: "t4", title: "Preserve root evidence", name: "preserve-root-evidence", members: []string{"backend"}, updateProject: true},
		{taskID: "t5", title: "Preserve nested evidence", name: "preserve-nested", members: []string{"backend"}, scenario: "nested-git", nestedGit: true},
		{taskID: "t6", title: "Preserve deeper untracked Git repository", name: "preserve-deeper", members: []string{"backend"}, scenario: "deep-untracked-git", nestedGit: true, deepUntracked: true},
	} {
		if !t.Run(test.taskID, func(t *testing.T) {
			if test.scenario != "" {
				if err := os.WriteFile(filepath.Join(root, "research-mode"), []byte(test.scenario), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			brief := filepath.Join(root, test.taskID+".md")
			reportKind := ""
			if test.taskID == "t1" {
				reportKind = "report_kind: spec\n"
			}
			if err := os.WriteFile(brief, []byte("---\ntype: research\ntitle: "+test.title+"\ndone_when: report and member evidence are preserved\n"+reportKind+"repos: ["+strings.Join(test.members, ", ")+"]\n---\nInspect the listed member repositories and attach their evidence.\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			runPosse(t, binary, workspace, leadEnv, "start", "--brief", brief, "--name", test.name)
			current, err := db.Task(context.Background(), project.ID, test.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if err := prepareLegacyWorkspaceResearch(t, db, project, workspace, env, root, current, test.unrequestedMember); err != nil {
				t.Fatal(err)
			}
			if task, ok, reason := waitForTaskState(t, db, project.ID, test.taskID, stateReported); !ok {
				t.Fatalf("Research did not report: %s: %#v", reason, task)
			}
			task, err := db.Task(context.Background(), project.ID, test.taskID)
			if err != nil {
				t.Fatal(err)
			}
			if sandboxIDs[task.SandboxID] {
				t.Fatalf("Research reused Sandbox %d instead of acquiring a distinct Task Sandbox", task.SandboxID)
			}
			sandboxIDs[task.SandboxID] = true
			if test.updateProject {
				for path, contents := range map[string]string{"root-evidence.txt": "root evidence\n", "workspace-note.txt": "updated workspace context\n"} {
					if err := os.WriteFile(filepath.Join(workspace, path), []byte(contents), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			notices, err := db.Notices(context.Background(), project.ID, false)
			if err != nil {
				t.Fatal(err)
			}
			var noticeID string
			for _, notice := range notices {
				if notice.TaskID == task.ID && notice.Kind == "task_done" {
					noticeID = fmt.Sprint(notice.ID)
					break
				}
			}
			if noticeID == "" {
				t.Fatalf("Task %s has no task_done Notice: %#v", test.taskID, notices)
			}
			inboxOutput := runPosse(t, binary, workspace, leadEnv, "inbox")
			runPosse(t, binary, workspace, leadEnv, "close", test.taskID)
			if current, ok, reason := waitForTaskState(t, db, project.ID, test.taskID, stateTornDown); !ok {
				sandboxes, _ := db.Sandboxes(context.Background(), project.ID)
				t.Fatalf("close after task_done Notice %s did not complete Teardown: %s: inbox=%s task=%#v sandboxes=%#v", noticeID, reason, inboxOutput, current, sandboxes)
			}
			sandboxes, err := db.Sandboxes(context.Background(), project.ID)
			if err != nil {
				t.Fatal(err)
			}
			sandboxIdle := false
			for _, sandbox := range sandboxes {
				if sandbox.ID == task.SandboxID && sandbox.State == "idle" {
					sandboxIdle = true
				}
			}
			if !sandboxIdle {
				t.Fatalf("Sandbox %d was not released: %#v", task.SandboxID, sandboxes)
			}
			artifacts := []string{"report.md"}
			artifacts = append(artifacts, "root-evidence.txt", "workspace-note.txt")
			if test.nestedGit {
				artifacts = append(artifacts, "git-evidence/proof.txt", "git-evidence/notes.txt")
			}
			if test.deepUntracked {
				artifacts = append(artifacts, "git-evidence/deeper/tracked.txt", "git-evidence/deeper/untracked.txt")
			}
			if test.unrequestedMember {
				artifacts = append(artifacts, "worker/evidence.txt", "worker/untracked.txt")
			}
			for _, member := range test.members {
				artifacts = append(artifacts, filepath.Join(member, "evidence.txt"), filepath.Join(member, "untracked.txt"))
			}
			if _, err := os.Stat(filepath.Join(root, "posse", "scratch", "stack", test.taskID)); !os.IsNotExist(err) {
				t.Fatalf("Research Teardown kept Task scratch: %v", err)
			}
			savedDir := filepath.Join(root, "posse", "projects", "stack", "tasks", test.taskID)
			for _, artifact := range artifacts {
				if contents, err := os.ReadFile(filepath.Join(savedDir, artifact)); err != nil || len(contents) == 0 {
					t.Errorf("saved artifact %s = %q, %v", artifact, contents, err)
				}
			}
			wantReport := "Report for " + task.WorktreePath + "\n"
			wantReport += "See root-evidence.txt and workspace-note.txt\n"
			if test.nestedGit {
				wantReport += "See git-evidence/proof.txt\n"
			}
			if test.deepUntracked {
				wantReport += "See git-evidence/deeper/tracked.txt\n"
			}
			wantFiles := map[string]string{"report.md": wantReport}
			wantFiles["root-evidence.txt"] = "root evidence\n"
			wantFiles["workspace-note.txt"] = "updated workspace context\n"
			if test.deepUntracked {
				wantFiles["root-evidence.txt"] = "deep root evidence\n"
				wantFiles["workspace-note.txt"] = "deep workspace context\n"
			}
			if test.nestedGit {
				wantFiles["git-evidence/proof.txt"] = "nested Git proof\n"
				wantFiles["git-evidence/notes.txt"] = "untracked nested evidence\n"
			}
			if test.deepUntracked {
				wantFiles["git-evidence/deeper/tracked.txt"] = "deep tracked evidence\n"
				wantFiles["git-evidence/deeper/untracked.txt"] = "deep untracked evidence\n"
			}
			if test.unrequestedMember {
				wantFiles["worker/evidence.txt"] = "committed evidence from worker/\n"
				wantFiles["worker/untracked.txt"] = "untracked evidence from worker/\n"
			}
			for artifact, want := range wantFiles {
				if contents, err := os.ReadFile(filepath.Join(savedDir, artifact)); err != nil || string(contents) != want {
					t.Errorf("saved root artifact %s = %q, want %q: %v", artifact, contents, want, err)
				}
			}
			if test.taskID == "t1" {
				sealedTask, err := db.Task(context.Background(), project.ID, "t1")
				if err != nil {
					t.Fatal(err)
				}
				firstReportDigest = sealedTask.ReportDigest
				assertE2EReportBundle(t, savedDir, sealedTask)
			}
			if _, err := os.Stat(filepath.Join(savedDir, "unchanged-context.txt")); !os.IsNotExist(err) {
				t.Errorf("unchanged shared context was saved as an attachment: %v", err)
			}
			if test.nestedGit {
				if _, err := os.Stat(filepath.Join(savedDir, "git-evidence/ignored.txt")); !os.IsNotExist(err) {
					t.Errorf("Git-ignored nested file was saved as an attachment: %v", err)
				}
			}
			if test.updateProject {
				for path, want := range map[string]string{"root-evidence.txt": "root evidence\n", "workspace-note.txt": "updated workspace context\n"} {
					if got, err := os.ReadFile(filepath.Join(workspace, path)); err != nil || string(got) != want {
						t.Errorf("live Project update for %s = %q, want %q: %v", path, got, want, err)
					}
				}
			}
			show := runPosse(t, binary, workspace, leadEnv, "status", test.taskID)
			for _, artifact := range artifacts[1:] {
				if !strings.Contains(show, filepath.ToSlash(artifact)) {
					t.Errorf("posse status omitted saved attachment %q:\n%s", artifact, show)
				}
			}
		}) {
			t.Fatal("stop dependent Research scenarios after a failed subtest")
		}
	}

	if !t.Run("scratch cleanup retry cannot reach another Worker's Sandbox", func(t *testing.T) {
		brief := filepath.Join(root, "t7.md")
		contents := "---\ntype: research\ntitle: scratch-failure\ndone_when: report and member evidence are preserved\nrepos: [backend]\n---\nInspect the backend member and attach evidence.\n"
		if err := os.WriteFile(brief, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		runPosse(t, binary, workspace, leadEnv, "start", "--brief", brief, "--name", "scratch-failure")
		current, err := db.Task(context.Background(), project.ID, "t7")
		if err != nil {
			t.Fatal(err)
		}
		if err := prepareLegacyWorkspaceResearch(t, db, project, workspace, env, root, current, false); err != nil {
			t.Fatal(err)
		}
		if current, ok, reason := waitForTaskState(t, db, project.ID, "t7", stateReported); !ok {
			t.Fatalf("Research t7 did not report: %s: %#v", reason, current)
		}

		first, err := db.Task(context.Background(), project.ID, "t7")
		if err != nil {
			t.Fatal(err)
		}
		firstScratch := filepath.Join(root, "posse", "scratch", "stack", "t7")
		if err := os.RemoveAll(firstScratch); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(firstScratch, []byte("force scratch cleanup failure"), 0o600); err != nil {
			t.Fatal(err)
		}
		command := exec.Command(binary, "close", "t7")
		command.Dir, command.Env = workspace, leadEnv
		failure, commandErr := command.CombinedOutput()
		if commandErr == nil || !strings.Contains(string(failure), "teardown_incomplete") {
			t.Fatalf("teardown did not expose the injected scratch cleanup failure: err=%v output=%s", commandErr, failure)
		}
		sandbox, err := db.SandboxByTask(context.Background(), first.ID)
		if err != nil || sandbox.ID != first.SandboxID || sandbox.TaskID != first.ID || sandbox.State != "held" {
			t.Fatalf("Sandbox became reusable before scratch cleanup completed: sandbox=%#v err=%v", sandbox, err)
		}

		brief = filepath.Join(root, "t8.md")
		contents = "---\ntype: research\ntitle: scratch-successor\ndone_when: report and member evidence are preserved\nrepos: [backend]\n---\nInspect the backend member and attach evidence.\n"
		if err := os.WriteFile(brief, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		runPosse(t, binary, workspace, leadEnv, "start", "--brief", brief, "--name", "scratch-successor")
		current, err = db.Task(context.Background(), project.ID, "t8")
		if err != nil {
			t.Fatal(err)
		}
		if err := prepareLegacyWorkspaceResearch(t, db, project, workspace, env, root, current, false); err != nil {
			t.Fatal(err)
		}
		if current, ok, reason := waitForTaskState(t, db, project.ID, "t8", stateReported); !ok {
			t.Fatalf("successor Research t8 did not report: %s: %#v", reason, current)
		}
		second, err := db.Task(context.Background(), project.ID, "t8")
		if err != nil {
			t.Fatal(err)
		}
		if second.SandboxID == first.SandboxID {
			t.Fatalf("successor Worker reused t7's Sandbox before its cleanup completed: t7=%#v t8=%#v", first, second)
		}
		foreignFile := filepath.Join(second.WorktreePath, "t8-only.txt")
		if err := os.WriteFile(foreignFile, []byte("belongs only to t8\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		process := exec.Command("sleep", "300")
		process.Dir = second.WorktreePath
		if err := process.Start(); err != nil {
			t.Fatal(err)
		}
		processExited := make(chan error, 1)
		go func() { processExited <- process.Wait() }()
		processWaited := false
		t.Cleanup(func() {
			if processWaited {
				return
			}
			_ = process.Process.Kill()
			select {
			case <-processExited:
			case <-time.After(5 * time.Second):
				t.Error("successor Worker process did not exit during cleanup")
			}
		})

		if err := os.Remove(firstScratch); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(firstScratch, 0o700); err != nil {
			t.Fatal(err)
		}
		runPosse(t, binary, workspace, leadEnv, "close", "t7")
		select {
		case err := <-processExited:
			processWaited = true
			t.Fatalf("retrying t7 stopped the process owned by t8: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
		if _, err := os.Stat(foreignFile); err != nil {
			t.Fatalf("retrying t7 changed the successor Worker's file: %v", err)
		}
		firstSaved := filepath.Join(root, "posse", "projects", "stack", "tasks", "t7")
		if _, err := os.Stat(filepath.Join(firstSaved, "t8-only.txt")); !os.IsNotExist(err) {
			t.Fatalf("retrying t7 captured t8's unmerged file: %v", err)
		}
		if err := process.Process.Kill(); err != nil {
			t.Fatalf("stop the E2E-owned t8 process: %v", err)
		}
		select {
		case <-processExited:
			processWaited = true
		case <-time.After(5 * time.Second):
			t.Fatal("E2E-owned t8 process did not exit after explicit cleanup")
		}
		runPosse(t, binary, workspace, leadEnv, "close", "t8")
	}) {
		return
	}

	if firstReportDigest == "" {
		t.Fatal("publication-bound Research Report has no sealed digest")
	}
	storedReport, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil || storedReport.ReportDigest != firstReportDigest || storedReport.ReportKind != "spec" {
		t.Fatalf("stored Report Task = %#v, err=%v", storedReport, err)
	}
	assertE2EReportBundle(t, filepath.Join(root, "posse", "projects", "stack", "tasks", "t1"), storedReport)
}
