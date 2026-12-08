package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestTaskNeedsReclaimerCleanupSkipsOnlyAbsentScratchAndCandidateState(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	ctx := context.Background()
	taskID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 9, Type: "change", Title: "Terminal Task", Branch: "posse/t9", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(ctx, fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	needed, err := taskNeedsReclaimerCleanup(ctx, fixture.db, fixture.home, fixture.project, task)
	if err != nil || needed {
		t.Fatalf("cleaned Task needs reclaimer cleanup = %t, %v; want false, nil", needed, err)
	}
	scratch, err := validatedTaskScratchRoot(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	needed, err = taskNeedsReclaimerCleanup(ctx, fixture.db, fixture.home, fixture.project, task)
	if err != nil || !needed {
		t.Fatalf("Task with scratch data needs reclaimer cleanup = %t, %v; want true, nil", needed, err)
	}
}

func TestReclaimerDetectsOrphanProcessReferencingAbsentCandidateRoot(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	ctx := context.Background()
	taskID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 9, Type: "change", Title: "Terminal Task", Branch: "posse/t9", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(ctx, fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	roots, err := taskReclaimerProcessRoots(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	candidateRoot, err := taskCandidateRoot(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(candidateRoot); !os.IsNotExist(err) {
		t.Fatalf("candidate root exists or could not be checked: %v", err)
	}
	fakeProc := t.TempDir()
	processDir := filepath.Join(fakeProc, "12345")
	if err := os.MkdirAll(filepath.Join(processDir, "fd"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/", filepath.Join(processDir, "cwd")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(candidateRoot+" (deleted)", filepath.Join(processDir, "fd", "3")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(processDir, "maps"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	previousProcRoot := procRoot
	procRoot = fakeProc
	t.Cleanup(func() { procRoot = previousProcRoot })
	pids, err := processIDsInRoots(roots)
	if err != nil || len(pids) != 1 {
		t.Fatalf("synthetic process references = %v, %v", pids, err)
	}
	needed, err := taskNeedsReclaimerCleanup(ctx, fixture.db, fixture.home, fixture.project, task)
	if err != nil || !needed {
		t.Fatalf("Task with orphan process referencing absent candidate root needs cleanup = %t, %v; want true, nil", needed, err)
	}
	if len(pids) != 1 || pids[0] != 12345 {
		t.Fatalf("orphan process references for absent candidate root = %v, want [12345]", pids)
	}
}

func TestTaskNeedsReclaimerCleanupDetectsArchivedCandidateRefs(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	ctx := context.Background()
	taskID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 9, Type: "change", Title: "Terminal Task", Branch: "posse/t9", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(ctx, fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "main"))
	gitTest(t, fixture.repo, "update-ref", "refs/posse/candidate/archive/t9/1", head)
	needed, err := taskNeedsReclaimerCleanup(ctx, fixture.db, fixture.home, fixture.project, task)
	if err != nil || !needed {
		t.Fatalf("Task with an archived candidate ref needs cleanup = %t, %v; want true, nil", needed, err)
	}
	if taskHasCandidateRef(map[string]bool{"refs/posse/candidate/archive/t90/1": true}, task.Seq) {
		t.Fatal("candidate ref for another Task matched this Task's namespace")
	}
	if err := fixture.service.reclaimProject(ctx, fixture.db, fixture.project, fixture.home); err != nil {
		t.Fatalf("Reclaim archived candidate ref: %v", err)
	}
	if _, err := gitOutput(ctx, fixture.repo, "show-ref", "--verify", "--quiet", "refs/posse/candidate/archive/t9/1"); err == nil {
		t.Fatal("archived candidate ref remains after Reclaimer cleanup")
	}
}

func TestTaskNeedsReclaimerCleanupDetectsMissingRegisteredWorktree(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	ctx := context.Background()
	taskID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 9, Type: "change", Title: "Terminal Task", Branch: "posse/t9", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := fixture.db.TaskByID(ctx, fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := taskScratchPath(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(scratch, "repo")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, fixture.repo, "worktree", "add", "--detach", worktree, "main")
	if err := os.RemoveAll(scratch); err != nil {
		t.Fatal(err)
	}
	list := gitTest(t, fixture.repo, "worktree", "list", "--porcelain")
	if !strings.Contains(list, "worktree "+worktree+"\n") {
		t.Fatalf("Git no longer reports missing worktree registration:\n%s", list)
	}
	needed, err := taskNeedsReclaimerCleanup(ctx, fixture.db, fixture.home, fixture.project, task)
	if err != nil || !needed {
		t.Fatalf("Task with a missing registered worktree needs cleanup = %t, %v; want true, nil", needed, err)
	}
	if err := fixture.service.reclaimProject(ctx, fixture.db, fixture.project, fixture.home); err != nil {
		t.Fatalf("Reclaim missing registered worktree: %v", err)
	}
	list = gitTest(t, fixture.repo, "worktree", "list", "--porcelain")
	if strings.Contains(list, "worktree "+worktree+"\n") {
		t.Fatalf("stale worktree registration remains after Reclaimer cleanup:\n%s", list)
	}
}

func TestReclaimerRechecksTaskOwnershipUnderSandboxStateLock(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	taskID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Terminal Task", Branch: "posse/t1", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := taskScratchPath(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(scratch, "nested-worktree")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, fixture.repo, "worktree", "add", "--detach", worktree, "main"); err != nil {
		t.Fatal(err)
	}

	lock, err := acquireFileLock(ctx, db.Path+".mount-lock")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- fixture.service.reclaimProject(ctx, db, fixture.project, fixture.home) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("Reclaimer removed the Task scratch worktree before acquiring the shared lock: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateWorking), taskID); err != nil {
		t.Fatal(err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(worktree); err != nil {
		t.Fatalf("Reclaimer removed a Task scratch worktree after the Task became live: %v", err)
	}
}

func TestInitialProjectReclaimerPreservesLiveTaskProcessUsingOrphanScratch(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	liveTaskID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Live Task", Branch: "posse/live", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, liveTaskID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	const taskMarker = "live-task-marker"
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET containment_marker=? WHERE id=?`, taskMarker, liveTaskID); err != nil {
		t.Fatal(err)
	}
	orphanScratch := filepath.Join(fixture.home, "scratch", fixture.project.Name, "t2")
	if err := os.MkdirAll(orphanScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(orphanScratch, "cache")
	if err := os.WriteFile(cache, []byte("live Task cache"), 0o600); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(filepath.Dir(fixture.repo), "child-ready")
	child := exec.Command("sh", "-c", `exec 3<cache; printf ready > "$1"; exec sleep 600`, "live-task-child", ready)
	child.Dir = orphanScratch
	child.Env = append(os.Environ(), "POSSE_TASK_ID="+taskMarker)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatalf("live Task child did not open its scratch cache: %v", err)
	}

	fixture.service.startProjectReclaimer(ctx, db, fixture.project, fixture.home)
	if !fixture.service.waitForWatchMaintenance(5 * time.Second) {
		t.Fatal("initial Project Reclaimer pass did not finish")
	}
	marker := filepath.Join(fixture.home, "projects", fixture.project.Name, "project-reclaimer.stamp")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("initial Project Reclaimer pass did not stamp completion: %v", err)
	}
	if err := child.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("initial Reclaimer pass stopped a live Task child: %v", err)
	}
	if contents, err := os.ReadFile(cache); err != nil || string(contents) != "live Task cache" {
		t.Fatalf("initial Reclaimer pass removed live Task data: %q %v", contents, err)
	}
}

func TestStopWatchMaintenanceWaitsForAllTrackedWorkWithinBudget(t *testing.T) {
	service := &Service{}
	ctx, started := service.beginMaintenanceContext("worker-cache-trim:1", context.Background())
	if !started {
		t.Fatal("worker cache trim did not start")
	}
	finished := make(chan struct{})
	go func() {
		<-ctx.Done()
		close(finished)
	}()
	if service.stopWatchMaintenance(10 * time.Millisecond) {
		t.Fatal("shutdown reported complete while maintenance was still running")
	}
	select {
	case <-finished:
	default:
		t.Fatal("shutdown did not cancel maintenance")
	}
	service.endMaintenance("worker-cache-trim:1")
	if !service.stopWatchMaintenance(time.Second) {
		t.Fatal("shutdown did not finish after maintenance stopped")
	}
}

func TestProjectReclaimerIgnoresOtherProjectsLocksAndSkipsFreshStamp(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	otherRoot := filepath.Join(filepath.Dir(fixture.repo), "other-repo")
	initRepo(t, otherRoot)
	other, err := db.CreateProject(ctx, "other", otherRoot, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(fixture.home, "projects", fixture.project.Name), 0o700); err != nil {
		t.Fatal(err)
	}
	held, err := acquireFileLock(ctx, filepath.Join(fixture.home, "projects", fixture.project.Name, "project-reclaimer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if err := os.MkdirAll(filepath.Join(fixture.home, "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	machineWide, err := acquireFileLock(ctx, filepath.Join(fixture.home, "cache", "project-reclaimer.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer machineWide.Close()
	fixture.service.startProjectReclaimer(ctx, db, other, fixture.home)
	if !fixture.service.waitForWatchMaintenance(2 * time.Second) {
		t.Fatal("Project Reclaimer pass blocked on another Project's lock")
	}
	if _, err := os.Stat(filepath.Join(fixture.home, "projects", other.Name, "project-reclaimer.stamp")); err != nil {
		t.Fatalf("Project %s did not receive a Reclaimer pass: %v", other.Name, err)
	}
	fixture.service.startProjectReclaimer(ctx, db, fixture.project, fixture.home)
	if !fixture.service.waitForWatchMaintenance(10 * time.Second) {
		t.Fatal("Project Reclaimer pass did not finish")
	}
	assertNoWatchFailingNotice(t, db, fixture.project)
}

func assertNoWatchFailingNotice(t *testing.T, db *store.DB, project store.Project) {
	t.Helper()
	var count int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE project_id=? AND kind='pr_watch_failing'`, project.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("Reclaimer raised %d pr_watch_failing Notices", count)
	}
}

func TestProjectReclaimerStampsFailedPassAndRaisesOneDiagnostic(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	projectConfig := filepath.Join(fixture.home, "projects", fixture.project.Name, "config.toml")
	if err := os.MkdirAll(filepath.Dir(projectConfig), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectConfig, []byte("this is not [valid toml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.reclaimProject(ctx, db, fixture.project, fixture.home); err == nil {
		t.Skip("invalid Project config no longer fails the pass")
	}
	stamp := filepath.Join(fixture.home, "projects", fixture.project.Name, "project-reclaimer.stamp")
	run := func() {
		fixture.service.startProjectReclaimer(ctx, db, fixture.project, fixture.home)
		if !fixture.service.waitForWatchMaintenance(10 * time.Second) {
			t.Fatal("Project Reclaimer pass did not finish")
		}
	}
	run()
	first, err := os.Stat(stamp)
	if err != nil {
		t.Fatalf("failed pass left no stamp: %v", err)
	}
	for range 5 {
		run()
	}
	if second, _ := os.Stat(stamp); !second.ModTime().Equal(first.ModTime()) {
		t.Fatal("a failing Project was retried before its stamp expired")
	}
	assertNoWatchFailingNotice(t, db, fixture.project)
	for range 6 {
		old := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(stamp, old, old); err != nil {
			t.Fatal(err)
		}
		fixture.service.reclaimerStateFor(fixture.project.ID).lastFailure = time.Time{}
		run()
		assertNoWatchFailingNotice(t, db, fixture.project)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE project_id=? AND kind='maintenance_failing'`, fixture.project.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("persistent failure raised %d maintenance_failing Notices, want 1", count)
	}
}

func TestProjectRepositoryAvailabilityRejectsRepositoryRedirection(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	foreignRoot := filepath.Join(filepath.Dir(fixture.repo), "foreign-repo")
	initRepo(t, foreignRoot)
	registeredRoot := fixture.repo + "-registered"
	if err := os.Rename(fixture.repo, registeredRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(foreignRoot, fixture.repo); err != nil {
		t.Fatal(err)
	}
	available, err := projectRepositoryAvailable(ctx, db, fixture.project)
	if err != nil {
		t.Fatal(err)
	}
	if available {
		t.Fatal("Reclaimer accepted a foreign repository redirected through the registered Project path")
	}
}

func TestProjectRepositoryAvailabilityRejectsForeignCommonDirectory(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	foreignRoot := filepath.Join(filepath.Dir(fixture.repo), "foreign-repo")
	initRepo(t, foreignRoot)
	gitDir := filepath.Join(fixture.repo, ".git")
	backupGitDir := filepath.Join(fixture.repo, ".git-original")
	if err := os.Rename(gitDir, backupGitDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(foreignRoot, ".git"), gitDir); err != nil {
		t.Fatal(err)
	}
	available, err := projectRepositoryAvailable(ctx, db, fixture.project)
	if err != nil {
		t.Fatal(err)
	}
	if available {
		t.Fatal("Reclaimer accepted a repository whose common directory belongs to another Project")
	}
}

func TestProjectReclaimerDoesNotMarkUnavailableRepositoryAsCleaned(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project := fixture.project
	project.Root = filepath.Join(fixture.home, "not-a-repository")
	marker := filepath.Join(fixture.home, "projects", project.Name, "project-reclaimer.stamp")
	fixture.service.startProjectReclaimer(ctx, db, project, fixture.home)
	if !fixture.service.waitForWatchMaintenance(time.Second) {
		t.Fatal("unavailable-repository Reclaimer did not finish")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unavailable repository was marked cleaned: %v", err)
	}

	project.Root = fixture.repo
	fixture.service.startProjectReclaimer(ctx, db, project, fixture.home)
	if !fixture.service.waitForWatchMaintenance(time.Second) {
		t.Fatal("available-repository Reclaimer did not finish")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("available repository did not complete Reclaimer pass: %v", err)
	}
}

func TestReclaimerStopsLiveScratchProcessBeforeRemovingTerminalTaskWorktree(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	taskID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Terminal Task", Branch: "posse/t1", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, fixture.project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := taskScratchPath(fixture.home, fixture.project, task)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(scratch, "nested-worktree")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, fixture.repo, "worktree", "add", "--detach", worktree, "main"); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(filepath.Dir(fixture.repo), "child-ready")
	observed := filepath.Join(filepath.Dir(fixture.repo), "child-observed")
	child := exec.Command("sh", "-c", `exec 3<README.md; trap 'if [ -e README.md ]; then echo intact > "$2"; else echo removed > "$2"; fi; exit 0' TERM; printf ready > "$1"; while :; do sleep 1; done`, "scratch-child", ready, observed)
	child.Dir = worktree
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = child.Wait(); close(exited) }()
	defer func() { _ = child.Process.Kill(); <-exited }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatalf("child did not open its scratch file: %v", err)
	}

	if err := fixture.service.reclaimProject(ctx, db, fixture.project, fixture.home); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("Reclaimer removed Task scratch without stopping the process holding it open")
	}
	if got, err := os.ReadFile(observed); err != nil || strings.TrimSpace(string(got)) != "intact" {
		t.Fatalf("process saw its scratch files %q (%v) when stopped; want intact", got, err)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("Reclaimer left the terminal Task scratch worktree: %v", err)
	}
}

func TestReclaimerContinuesWhenBackupPruningRefusesSymlink(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	ctx := context.Background()
	taskID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 9, Type: "change", Title: "Terminal Task", Branch: "posse/t9", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(gitTest(t, fixture.repo, "rev-parse", "main"))
	gitTest(t, fixture.repo, "update-ref", "refs/posse/candidate/archive/t9/1", head)

	outside := t.TempDir()
	for _, name := range []string{"posse-pre-1.db", "posse-pre-2.db", "posse-pre-3.db", "posse-pre-4.db"} {
		if err := os.WriteFile(filepath.Join(outside, name), []byte("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	backup := filepath.Join(fixture.home, "backup")
	if err := os.RemoveAll(backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, backup); err != nil {
		t.Fatal(err)
	}

	stamp := filepath.Join(fixture.home, "projects", fixture.project.Name, "project-reclaimer.stamp")
	for attempt := range 2 {
		if attempt > 0 {
			old := time.Now().Add(-48 * time.Hour)
			if err := os.Chtimes(stamp, old, old); err != nil {
				t.Fatal(err)
			}
		}
		fixture.service.startProjectReclaimer(ctx, fixture.db, fixture.project, fixture.home)
		if !fixture.service.waitForWatchMaintenance(10 * time.Second) {
			t.Fatal("Project Reclaimer pass did not finish")
		}
	}
	var failures int
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE project_id=? AND kind='maintenance_failing'`, fixture.project.ID).Scan(&failures); err != nil {
		t.Fatal(err)
	}
	if failures != 0 {
		t.Fatalf("persistent backup refusal raised %d maintenance_failing Notices", failures)
	}
	if _, err := gitOutput(ctx, fixture.repo, "show-ref", "--verify", "--quiet", "refs/posse/candidate/archive/t9/1"); err == nil {
		t.Fatal("eligible candidate-ref cleanup did not continue after backup pruning was refused")
	}
	info, err := os.Lstat(backup)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("backup symlink changed: %v, %v", info, err)
	}
	entries, err := os.ReadDir(outside)
	if err != nil || len(entries) != 4 {
		t.Fatalf("backup destination was changed: %d entries, %v", len(entries), err)
	}
}

func TestPrunePreUpdateBackupsKeepsNewestThree(t *testing.T) {
	fixture := newStartFixture(t)
	backup := filepath.Join(fixture.home, "backup")
	if err := os.MkdirAll(backup, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		path := filepath.Join(backup, fmt.Sprintf("posse-pre-%d.db", i))
		if err := os.WriteFile(path, []byte("backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		stamp := time.Now().Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(path, stamp, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if err := fixture.service.prunePreUpdateBackups(fixture.home); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		_, err := os.Stat(filepath.Join(backup, fmt.Sprintf("posse-pre-%d.db", i)))
		if i <= 2 && !os.IsNotExist(err) {
			t.Errorf("old backup %d remains: %v", i, err)
		}
		if i > 2 && err != nil {
			t.Errorf("new backup %d was removed: %v", i, err)
		}
	}
}

func TestPrunePreUpdateBackupsRefusesSymlinkedBackupDirectory(t *testing.T) {
	fixture := newStartFixture(t)
	outside := t.TempDir()
	var victims []string
	for _, name := range []string{"posse-pre-1.db", "posse-pre-2.db", "posse-pre-3.db", "posse-pre-4.db", "posse-pre-5.db"} {
		victim := filepath.Join(outside, name)
		if err := os.WriteFile(victim, []byte("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Duration(len(victims)+1) * time.Hour)
		if err := os.Chtimes(victim, old, old); err != nil {
			t.Fatal(err)
		}
		victims = append(victims, victim)
	}
	backup := filepath.Join(fixture.home, "backup")
	if err := os.RemoveAll(backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, backup); err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.prunePreUpdateBackups(fixture.home); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("prunePreUpdateBackups error = %v, want a symlink refusal", err)
	}
	for _, victim := range victims {
		if _, err := os.Stat(victim); err != nil {
			t.Fatalf("cleanup deleted a file outside POSSE_HOME: %v", err)
		}
	}
}

func TestReclaimerLeavesTerminalTaskScratchUsedByLiveTaskProcess(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	terminalID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 1, Type: "change", Title: "Terminal Task", Branch: "posse/t1", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), terminalID); err != nil {
		t.Fatal(err)
	}
	liveID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Live Task", Branch: "posse/t2", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, liveID, store.StateSpawning, store.StateWorking, "cli", "Worker started"); err != nil {
		t.Fatal(err)
	}
	const taskMarker = "live-task-marker"
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET containment_marker=? WHERE id=?`, taskMarker, liveID); err != nil {
		t.Fatal(err)
	}
	terminal, err := db.TaskByID(ctx, fixture.project.ID, terminalID)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := taskScratchPath(fixture.home, fixture.project, terminal)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(scratch, "nested-worktree")
	if err := os.MkdirAll(filepath.Dir(worktree), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := gitOutput(ctx, fixture.repo, "worktree", "add", "--detach", worktree, "main"); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(filepath.Dir(fixture.repo), "child-ready")
	child := exec.Command("sh", "-c", `exec 3<README.md; printf ready > "$1"; exec sleep 600`, "live-child", ready)
	child.Dir = worktree
	child.Env = append(os.Environ(), "POSSE_TASK_ID="+taskMarker)
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatalf("live Task child did not open its file: %v", err)
	}

	_ = fixture.service.reclaimProject(ctx, db, fixture.project, fixture.home)
	if err := child.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("Reclaimer stopped a live Task process: %v", err)
	}
	if _, err := os.Stat(filepath.Join(worktree, "README.md")); err != nil {
		t.Fatalf("Reclaimer removed scratch used by a live Task process: %v", err)
	}
}

func TestProjectReclaimerRefusesSymlinkedMarkerDirectory(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	outside := t.TempDir()
	projectDir := filepath.Join(fixture.home, "projects", fixture.project.Name)
	if err := os.RemoveAll(projectDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(projectDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, projectDir); err != nil {
		t.Fatal(err)
	}
	fixture.service.startProjectReclaimer(ctx, db, fixture.project, fixture.home)
	if !fixture.service.waitForWatchMaintenance(5 * time.Second) {
		t.Fatal("Project Reclaimer pass did not finish")
	}
	if _, err := os.Stat(filepath.Join(outside, "project-reclaimer.stamp")); !os.IsNotExist(err) {
		t.Fatalf("Reclaimer wrote its marker through a symlinked project directory: %v", err)
	}
}

func TestReclaimerSkipsMissingWorkspaceMembers(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	workspace := workspaceFixture(t, t.TempDir())
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateWorkspaceProject(ctx, "stack", workspace, []store.ProjectRepo{
		{Name: "backend", Path: "backend", DefaultBranch: "main", Status: "active"},
		{Name: "gone", Path: "gone", DefaultBranch: "main", Status: store.RepoMissing},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE project_repos SET status=? WHERE project_id=? AND name='gone'`, store.RepoMissing, project.ID); err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Terminal Task", Branch: "posse/t1", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, string(store.StateTornDown), taskID); err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.service.reclaimTaskScratchWorktrees(ctx, db, fixture.home, project, task); err != nil {
		t.Fatalf("scratch reclamation failed on a missing member: %v", err)
	}
	if _, err := fixture.service.reclaimTaskCandidates(ctx, db, fixture.home, project, task); err != nil {
		t.Fatalf("candidate reclamation failed on a missing member: %v", err)
	}
}

func TestMaintenanceFailingNoticeNeedsUser(t *testing.T) {
	if !noticeNeedsUser(store.Notice{Kind: "maintenance_failing", DataJSON: `{}`}, "ask") {
		t.Fatal("maintenance_failing Notice is not classified as User-actionable")
	}
}

func countMaintenanceFailingNotices(t *testing.T, db *store.DB, project store.Project) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE project_id=? AND kind='maintenance_failing'`, project.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestProjectReclaimerCountsFailuresWithoutAUsableStamp(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	projectDir := filepath.Join(fixture.home, "projects", fixture.project.Name)
	if err := os.RemoveAll(projectDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), projectDir); err != nil {
		t.Fatal(err)
	}
	state := fixture.service.reclaimerStateFor(fixture.project.ID)
	for range 5 {
		state.lastFailure = time.Time{}
		fixture.service.startProjectReclaimer(ctx, db, fixture.project, fixture.home)
		if !fixture.service.waitForWatchMaintenance(5 * time.Second) {
			t.Fatal("Project Reclaimer pass did not finish")
		}
	}
	if got := countMaintenanceFailingNotices(t, db, fixture.project); got != 1 {
		t.Fatalf("an unusable marker path raised %d maintenance_failing Notices, want 1", got)
	}
}

func TestProjectReclaimerDoesNotRepeatAnAcknowledgedDiagnostic(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	projectDir := filepath.Join(fixture.home, "projects", fixture.project.Name)
	if err := os.RemoveAll(projectDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), projectDir); err != nil {
		t.Fatal(err)
	}
	state := fixture.service.reclaimerStateFor(fixture.project.ID)
	for range 6 {
		state.lastFailure = time.Time{}
		fixture.service.startProjectReclaimer(ctx, db, fixture.project, fixture.home)
		if !fixture.service.waitForWatchMaintenance(5 * time.Second) {
			t.Fatal("Project Reclaimer pass did not finish")
		}
		if _, err := db.ExecContext(ctx, `UPDATE notices SET acked_at=1 WHERE kind='maintenance_failing'`); err != nil {
			t.Fatal(err)
		}
	}
	if got := countMaintenanceFailingNotices(t, db, fixture.project); got != 1 {
		t.Fatalf("an acknowledged diagnostic was raised %d times, want 1", got)
	}
}

func TestProjectReclaimerKeepsFailureCountWhenStampIsCorrupt(t *testing.T) {
	stamp := filepath.Join(t.TempDir(), "project-reclaimer.stamp")
	if err := os.WriteFile(stamp, []byte("2026-01-01T00:00:00Z\nfailures=oops\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	read, err := readProjectReclaimerStamp(stamp)
	if err != nil || !read.corrupt || !read.due() {
		t.Fatalf("corrupt stamp must be due and flagged: %+v %v", read, err)
	}
	state := &reclaimerState{failures: 2}
	claimed, err := claimProjectReclaimerAttempt(context.Background(), stamp, state)
	if err != nil || !claimed || state.failures != 2 {
		t.Fatalf("claim over a corrupt stamp reset failures: %+v %v %v", state, claimed, err)
	}
	if reread, _ := readProjectReclaimerStamp(stamp); reread.corrupt || reread.failures != 2 {
		t.Fatalf("claim did not repair the stamp: %+v", reread)
	}
}

func TestProjectReclaimerRaisesOneDiagnosticAcrossProcesses(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	projectDir := filepath.Join(fixture.home, "projects", fixture.project.Name)
	if err := os.RemoveAll(projectDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), projectDir); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		service := &Service{Home: fixture.service.Home}
		state := service.reclaimerStateFor(fixture.project.ID)
		for range 4 {
			state.lastFailure = time.Time{}
			service.startProjectReclaimer(ctx, db, fixture.project, fixture.home)
			if !service.waitForWatchMaintenance(5 * time.Second) {
				t.Fatal("Project Reclaimer pass did not finish")
			}
		}
	}
	if got := countMaintenanceFailingNotices(t, db, fixture.project); got != 1 {
		t.Fatalf("separate processes raised %d open maintenance_failing Notices, want 1", got)
	}
}
