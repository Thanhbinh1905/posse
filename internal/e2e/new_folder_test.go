//go:build e2e && linux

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

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestResearchReportExcludesFilesChangedOnMainAfterSandboxBase(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixture(t)
	if err := os.WriteFile(filepath.Join(f.repo, "source.txt"), []byte("commit A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, f.repo, "add", "source.txt")
	gitTest(t, f.env, f.repo, "commit", "-m", "Commit A")
	brief := filepath.Join(f.root, "research.md")
	if err := os.WriteFile(brief, []byte("---\ntype: research\ntitle: Research report\ndone_when: report.md is complete\n---\nWrite a concise Report.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "research"); !strings.Contains(output, "t1") {
		t.Fatalf("research start: %s", output)
	}
	f.waitState(t, "t1", store.StateWorking)
	task := f.task(t, "t1")
	if err := os.WriteFile(filepath.Join(f.repo, "source.txt"), []byte("commit B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, f.repo, "add", "source.txt")
	gitTest(t, f.env, f.repo, "commit", "-m", "Commit B")
	if err := os.WriteFile(filepath.Join(task.WorktreePath, "report.md"), []byte("Research complete.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, task.WorktreePath, workerSignalEnv(f, task), "signal", "done", "Report ready", "--report", "report.md")
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1"); !strings.Contains(output, "torn-down") {
		t.Fatalf("research teardown: %s", output)
	}
	manifestPath := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "report-manifest.json")
	manifest, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read Report manifest: %v", err)
	}
	if strings.Contains(string(manifest), "source.txt") {
		t.Fatalf("Report manifest includes main's post-acquisition change: %s", manifest)
	}
	if !strings.Contains(string(manifest), "report.md") {
		t.Fatalf("Report manifest omitted report.md: %s", manifest)
	}
}

func TestResearchNoticeAcknowledgementTearsDownUnbornRepository(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{emptyFolder: true})
	gitTest(t, f.env, f.repo, "init", "-b", "main")
	if scan := runPosse(t, f.binary, f.repo, f.leadEnv, "project", "scan"); !strings.Contains(scan, "converted: true") {
		t.Fatalf("conversion failed: %s", scan)
	}
	if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "config.toml"), []byte("[defaults]\nauto_teardown = \"finished\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	researchBrief := filepath.Join(f.root, "research.md")
	if err := os.WriteFile(researchBrief, []byte("---\ntype: research\ntitle: Survey the empty Project\ndone_when: report.md is complete\n---\nWrite a concise Report.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, taskID := range []string{"t1", "t2", "t3"} {
		name := "research-" + taskID
		if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", researchBrief, "--name", name); !strings.Contains(output, taskID) {
			t.Fatalf("start %s: %s", taskID, output)
		}
		f.waitState(t, taskID, store.StateWorking)
		task := f.task(t, taskID)
		if err := os.WriteFile(filepath.Join(task.WorktreePath, "report.md"), []byte(taskID+" reviewed the empty Project.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runPosse(t, f.binary, task.WorktreePath, workerSignalEnv(f, task), "signal", "done", "Report ready", "--report", "report.md")
		f.waitState(t, taskID, store.StateReported)
		notices, err := db.Notices(context.Background(), f.projectID, false)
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
			t.Fatalf("%s has no task_done Notice: %#v", taskID, notices)
		}
		if taskID == "t1" {
			scratchParent := filepath.Join(f.home, "scratch", "shop")
			if err := os.Chmod(scratchParent, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(scratchParent, 0o700) })
			runPosse(t, f.binary, f.repo, f.leadEnv, "inbox")
			if !waitForCondition(30*time.Second, func() bool {
				var attempted bool
				err := db.QueryRowContext(context.Background(), `SELECT EXISTS(SELECT 1 FROM actions WHERE task_id=? AND kind='close')`, task.ID).Scan(&attempted)
				return attempted || err != nil
			}) {
				t.Fatalf("seen task_done of %s did not attempt Teardown", taskID)
			}
			f.waitState(t, taskID, store.StateReported)
			sandbox, err := db.SandboxByTask(context.Background(), task.ID)
			if err != nil || sandbox.State != "held" {
				t.Fatalf("failed teardown did not preserve the held Sandbox: %#v %v", sandbox, err)
			}
			if err := os.Chmod(scratchParent, 0o700); err != nil {
				t.Fatal(err)
			}
			var output []byte
			// The daemon may be retrying the automatic close; retry only its
			// documented transient conflict.
			if !waitForCondition(30*time.Second, func() bool {
				command := exec.Command(f.binary, "teardown", taskID)
				command.Dir, command.Env = f.repo, f.leadEnv
				output, _ = command.CombinedOutput()
				return !strings.Contains(string(output), `"intent_active"`)
			}) || !strings.Contains(string(output), "torn-down") {
				t.Fatalf("retry teardown %s: %s", taskID, output)
			}
		} else {
			if output := runPosse(t, f.binary, f.repo, f.leadEnv, "inbox"); !strings.Contains(output, "Report ready") {
				t.Fatalf("inbox did not print the task_done Notice of %s: %s", taskID, output)
			}
		}
		f.waitState(t, taskID, store.StateTornDown)
		if _, err := gitCommand(f.env, f.repo, "rev-parse", "--verify", "refs/heads/main^{commit}"); err == nil {
			t.Fatalf("%s teardown created a commit on unborn main", taskID)
		}
	}
}

// Git initialization is explicit; conversion preserves the first-commit flow (#699).
func TestNewFolderLandsFirstCommitWithoutGitSetup(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{emptyFolder: true})
	if _, err := os.Lstat(filepath.Join(f.repo, ".git")); !os.IsNotExist(err) {
		t.Fatalf("posse up created Git metadata: %v", err)
	}
	if show := runPosse(t, f.binary, f.repo, f.leadEnv, "project", "show"); !strings.Contains(show, "kind: directory") || !strings.Contains(show, "execution: none") {
		t.Fatalf("not an exploration-only Project: %s", show)
	}
	unnamed := filepath.Join(f.repo, "notes.md")
	if err := os.WriteFile(unnamed, []byte("User notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if init := runPosse(t, f.binary, f.repo, f.leadEnv, "project", "init", "--user-approved", "Initialize this Directory Project as Git"); !strings.Contains(init, "converted: true") {
		t.Fatalf("consented Git init failed: %s", init)
	}
	exclude := filepath.Join(f.repo, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte("notes.md\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if contents, err := os.ReadFile(unnamed); err != nil || string(contents) != "User notes\n" {
		t.Fatalf("Git init changed the unnamed User file: %q %v", contents, err)
	}
	if status := gitTest(t, f.env, f.repo, "status", "--ignored", "--porcelain"); !strings.Contains(status, "!! notes.md") || strings.Contains(status, "A  notes.md") {
		t.Fatalf("Git init did not leave the unnamed User file ignored and unstaged: %q", status)
	}
	if out, err := gitCommand(f.env, f.repo, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		t.Fatalf("posse up created a commit: %s", out)
	}
	if show := runPosse(t, f.binary, f.repo, f.leadEnv, "project", "show"); !strings.Contains(show, "delivery: local") {
		t.Fatalf("a Project without origin does not use local Merge Mode: %s", show)
	}

	researchBrief := filepath.Join(f.root, "research.md")
	if err := os.WriteFile(researchBrief, []byte("---\ntype: research\ntitle: Survey the empty Project\ndone_when: report.md is complete\n---\nWrite a concise Report.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", researchBrief, "--name", "survey"); !strings.Contains(output, "t1") {
		t.Fatalf("research start: %s", output)
	}
	f.waitState(t, "t1", store.StateWorking)
	research := f.task(t, "t1")
	if err := os.WriteFile(filepath.Join(research.WorktreePath, "report.md"), []byte("The Project is empty.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, research.WorktreePath, workerSignalEnv(f, research), "signal", "done", "Report ready", "--report", "report.md")
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t1"); !strings.Contains(output, "torn-down") {
		t.Fatalf("research teardown before the first commit: %s", output)
	}

	change := f.start(t, "t2", "First file", "first-file")
	if err := os.WriteFile(filepath.Join(change.WorktreePath, "hello.txt"), []byte("hello\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, change.WorktreePath, "add", "hello.txt")
	gitTest(t, f.env, change.WorktreePath, "commit", "-m", "Add hello")
	runPosse(t, f.binary, change.WorktreePath, workerSignalEnv(f, change), "signal", "done", "Added hello.txt")
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "merge", "t2", "--execute", "--user-approved", "User approved the first local merge"); !strings.Contains(output, "merged") {
		t.Fatalf("local merge: %s", output)
	}
	if got := strings.TrimSpace(gitTest(t, f.env, f.repo, "log", "--format=%s", "main")); got != "Add hello" {
		t.Fatalf("main history = %q, want the Task commit as its first commit", got)
	}
	if contents, err := os.ReadFile(filepath.Join(f.repo, "hello.txt")); err != nil || string(contents) != "hello\n" {
		t.Fatalf("root checkout does not show the merged file: %q %v", contents, err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "teardown", "t2"); !strings.Contains(output, "torn-down") {
		t.Fatalf("merged change teardown: %s", output)
	}

	// A PR-mode start without a remote is a repository precondition: it
	// refuses before admission, so no Task fails and no Sandbox breaks.
	prBrief := filepath.Join(f.root, "pr.md")
	if err := os.WriteFile(prBrief, []byte("---\ntype: change\ntitle: Needs a PR\ndone_when: a PR exists\ndelivery: pr\n---\nOpen a PR.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosseExpectingFailure(t, f, f.repo, f.leadEnv, "remote_missing", "start", "--brief", prBrief, "--name", "needs-pr")
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tasks, err := db.Tasks(context.Background(), f.projectID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range tasks {
		if task.State == store.StateFailed || task.Seq > 2 {
			t.Fatalf("the refused start left Task t%d in %s", task.Seq, task.State)
		}
	}
	sandboxes, err := db.Sandboxes(context.Background(), f.projectID)
	if err != nil {
		t.Fatal(err)
	}
	for _, sandbox := range sandboxes {
		if sandbox.State == "broken" {
			t.Fatalf("sandbox-%d is broken", sandbox.Number)
		}
	}
}
