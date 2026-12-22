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
	f.waitState(t, "t1", stateWorking)
	task := f.task(t, "t1")
	if err := os.WriteFile(filepath.Join(f.repo, "source.txt"), []byte("commit B\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, f.repo, "add", "source.txt")
	gitTest(t, f.env, f.repo, "commit", "-m", "Commit B")
	if err := os.WriteFile(filepath.Join(task.WorktreePath, "report.md"), []byte("Research complete.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"listed.txt", "draft.txt"} {
		if err := os.WriteFile(filepath.Join(task.WorktreePath, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	runPosse(t, f.binary, task.WorktreePath, workerSignalEnv(f, task), "signal", "done", "Report ready", "--report", "report.md", "--file", "listed.txt")
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "close", "t1"); !strings.Contains(output, "torn-down") {
		t.Fatalf("research teardown: %s", output)
	}
	manifest, ok := archivedTaskFiles(t, f.home, task.ID)["report-manifest.json"]
	if !ok {
		t.Fatal("Report manifest was not archived")
	}
	t.Logf("Report after close: %s", manifest)
	if strings.Contains(string(manifest), "draft.txt") || !strings.Contains(string(manifest), "listed.txt") {
		t.Fatalf("Report did not keep just the listed evidence: %s", manifest)
	}
	if strings.Contains(string(manifest), "source.txt") {
		t.Fatalf("Report manifest includes main's post-acquisition change: %s", manifest)
	}
	if !strings.Contains(string(manifest), "report.md") {
		t.Fatalf("Report manifest omitted report.md: %s", manifest)
	}
}

func TestResearchCloseTearsDownUnbornRepository(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{emptyFolder: true, prepareFolder: func(repo string, env []string) { gitTest(t, env, repo, "init", "-b", "main") }})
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
		f.waitState(t, taskID, stateWorking)
		task := f.task(t, taskID)
		if err := os.WriteFile(filepath.Join(task.WorktreePath, "report.md"), []byte(taskID+" reviewed the empty Project.\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runPosse(t, f.binary, task.WorktreePath, workerSignalEnv(f, task), "signal", "done", "Report ready", "--report", "report.md")
		f.waitState(t, taskID, stateReported)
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
			command := exec.Command(f.binary, "close", taskID)
			command.Dir, command.Env = f.repo, f.leadEnv
			if output, err := command.CombinedOutput(); err == nil {
				t.Fatalf("close with unwritable scratch succeeded: %s", output)
			}
			f.waitState(t, taskID, stateReported)
			if _, err := os.Stat(task.WorktreePath); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(scratchParent, 0o700); err != nil {
				t.Fatal(err)
			}
		} else {
			var extraNoticeID int64
			if taskID == "t2" {
				testDB, err := store.Open(f.home)
				if err != nil {
					t.Fatal(err)
				}
				extraNoticeID, err = testDB.CreateNotice(context.Background(), store.Notice{ProjectID: f.projectID, Kind: "test_notice", Summary: "Pending batch notice", DataJSON: "{}", CreatedAt: time.Now().UnixMilli()})
				if closeErr := testDB.Close(); err == nil {
					err = closeErr
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if output := runPosse(t, f.binary, f.repo, f.leadEnv, "inbox"); !strings.Contains(output, "Report ready") {
				t.Fatalf("inbox did not print the task_done Notice of %s: %s", taskID, output)
			}
			if taskID == "t2" {
				testDB, err := store.Open(f.home)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := testDB.ExecContext(context.Background(), `UPDATE inbox SET acked_at=NULL WHERE id=?`, extraNoticeID); err != nil {
					_ = testDB.Close()
					t.Fatal(err)
				}
				var before string
				if err := db.QueryRowContext(context.Background(), `SELECT group_concat(id||':'||claimed_at||':'||acked_at, ',') FROM (SELECT id,claimed_at,acked_at FROM inbox WHERE project_id=? ORDER BY id)`, f.projectID).Scan(&before); err != nil {
					t.Fatal(err)
				}
				if output := runPosse(t, f.binary, f.repo, f.leadEnv, "inbox"); !strings.Contains(output, "already_read_at:") || !strings.Contains(output, "Report ready") || strings.Contains(output, "Pending batch notice") {
					t.Fatalf("inbox did not list the last batch as already read: %s", output)
				}
				var after string
				if err := db.QueryRowContext(context.Background(), `SELECT group_concat(id||':'||claimed_at||':'||acked_at, ',') FROM (SELECT id,claimed_at,acked_at FROM inbox WHERE project_id=? ORDER BY id)`, f.projectID).Scan(&after); err != nil || after != before {
					t.Fatalf("inbox changed Notice, claim, or read state: before=%q after=%q err=%v", before, after, err)
				}
				if _, err := testDB.ExecContext(context.Background(), `UPDATE inbox SET acked_at=? WHERE id=?`, time.Now().UnixMilli(), extraNoticeID); err != nil {
					_ = testDB.Close()
					t.Fatal(err)
				}
				if err := testDB.Close(); err != nil {
					t.Fatal(err)
				}
				if output := runPosse(t, f.binary, f.repo, f.leadEnv, "inbox"); !strings.Contains(output, "Pending batch notice") {
					t.Fatalf("inbox omitted the fully read batch: %s", output)
				}
				testDB, err = store.Open(f.home)
				if err != nil {
					t.Fatal(err)
				}
				nextNoticeID, err := testDB.CreateNotice(context.Background(), store.Notice{ProjectID: f.projectID, Kind: "test_notice", Summary: "Next batch notice", DataJSON: "{}", CreatedAt: time.Now().UnixMilli()})
				if closeErr := testDB.Close(); err == nil {
					err = closeErr
				}
				if err != nil {
					t.Fatal(err)
				}
				if output := runPosse(t, f.binary, f.repo, f.leadEnv, "inbox"); !strings.Contains(output, "Next batch notice") {
					t.Fatalf("inbox did not claim the next batch: %s", output)
				}
				testDB, err = store.Open(f.home)
				if err != nil {
					t.Fatal(err)
				}
				var nextClaimedAt int64
				if err := testDB.QueryRowContext(context.Background(), `SELECT claimed_at FROM inbox WHERE id=?`, nextNoticeID).Scan(&nextClaimedAt); err != nil {
					_ = testDB.Close()
					t.Fatal(err)
				}
				var pendingClaimedAt int64
				if err := testDB.QueryRowContext(context.Background(), `SELECT claimed_at FROM inbox WHERE id=?`, extraNoticeID).Scan(&pendingClaimedAt); err != nil || nextClaimedAt <= pendingClaimedAt {
					_ = testDB.Close()
					t.Fatalf("claim batches did not get distinct increasing timestamps: previous=%d next=%d err=%v", pendingClaimedAt, nextClaimedAt, err)
				}
				if err := testDB.Close(); err != nil {
					t.Fatal(err)
				}
				if output := runPosse(t, f.binary, f.repo, f.leadEnv, "inbox"); !strings.Contains(output, "Next batch notice") || strings.Contains(output, "Pending batch notice") {
					t.Fatalf("inbox did not isolate the newest read batch: %s", output)
				}
				waitCtx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
				defer cancel()
				command := exec.CommandContext(waitCtx, f.binary, "inbox", "--wait")
				command.Dir, command.Env = f.repo, f.leadEnv
				waitOutput, waitErr := command.CombinedOutput()
				if waitCtx.Err() != context.DeadlineExceeded || waitErr == nil || strings.Contains(string(waitOutput), "Report ready") {
					t.Fatalf("inbox --wait returned or printed the old batch: output=%s err=%v", waitOutput, waitErr)
				}
			}
		}
		runPosse(t, f.binary, f.repo, f.leadEnv, "close", taskID)
		f.waitState(t, taskID, stateTornDown)
		if _, err := gitCommand(f.env, f.repo, "rev-parse", "--verify", "refs/heads/main^{commit}"); err == nil {
			t.Fatalf("%s teardown created a commit on unborn main", taskID)
		}
	}
}

func TestNewFolderLandsFirstCommitWithoutGitSetup(t *testing.T) {
	t.Parallel()
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{emptyFolder: true, prepareFolder: func(repo string, env []string) { gitTest(t, env, repo, "init", "-b", "main") }})
	unnamed := filepath.Join(f.repo, "notes.md")
	if err := os.WriteFile(unnamed, []byte("User notes\n"), 0o600); err != nil {
		t.Fatal(err)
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

	researchBrief := filepath.Join(f.root, "research.md")
	if err := os.WriteFile(researchBrief, []byte("---\ntype: research\ntitle: Survey the empty Project\ndone_when: report.md is complete\n---\nWrite a concise Report.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", researchBrief, "--name", "survey"); !strings.Contains(output, "t1") {
		t.Fatalf("research start: %s", output)
	}
	f.waitState(t, "t1", stateWorking)
	research := f.task(t, "t1")
	if err := os.WriteFile(filepath.Join(research.WorktreePath, "report.md"), []byte("The Project is empty.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, research.WorktreePath, workerSignalEnv(f, research), "signal", "done", "Report ready", "--report", "report.md")
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "close", "t1"); !strings.Contains(output, "torn-down") {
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
	if output := runPosse(t, f.binary, f.repo, f.leadEnv, "close", "t2"); !strings.Contains(output, "torn-down") {
		t.Fatalf("merged change teardown: %s", output)
	}

	// A PR-mode start without a remote is a repository precondition: it
	// refuses before admission, so no Task fails and no Sandbox breaks.
	prBrief := filepath.Join(f.root, "pr.md")
	if err := os.WriteFile(prBrief, []byte("---\ntype: change\ntitle: Needs a PR\ndone_when: a PR exists\ndelivery: pr\n---\nOpen a PR.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosseExpectingFailure(t, f, f.repo, f.leadEnv, "git_failed", "start", "--brief", prBrief, "--name", "needs-pr")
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
		if legacyState(task) == stateFailed || task.Seq > 2 {
			t.Fatalf("the refused start left Task t%d in %s", task.Seq, task.State)
		}
	}
}
