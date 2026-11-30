//go:build e2e

package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestProjectWatchReclaimsSurplusIdleSandbox(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()

	initialMarker := filepath.Join(f.home, "projects", f.project.Name, "project-reclaimer.stamp")
	if !waitForCondition(10*time.Second, func() bool {
		_, err := os.Stat(initialMarker)
		return err == nil
	}) {
		t.Fatal("initial Watch Reclaimer pass did not finish")
	}
	ctx := context.Background()
	config := "[lead]\nkind = \"claude\"\n\n[pool]\nkeep_idle = 0\n\n[retention]\ntask_artifacts = \"1h\"\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.home, "pool", f.project.Name, "sandbox-999")
	gitTest(t, f.env, f.repo, "worktree", "add", "--detach", path, "main")
	if _, err := f.db.ExecContext(context.Background(), `INSERT INTO mounts(project_id,n,path,state) VALUES(?,?,?,'idle')`, f.project.ID, 999, path); err != nil {
		t.Fatal(err)
	}

	terminalID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{Seq: 1, Type: "change", Title: "Expired Task", Branch: "posse/t1", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET state='torn-down', updated_at=1 WHERE id=?`, terminalID); err != nil {
		t.Fatal(err)
	}
	mainSHA := strings.TrimSpace(gitTest(t, f.env, f.repo, "rev-parse", "main"))
	candidatePath := filepath.Join(f.home, "projects", f.project.Name, "tasks", "t1", "candidates", f.project.Name, "g1")
	if err := os.MkdirAll(filepath.Dir(candidatePath), 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, f.repo, "worktree", "add", "--detach", candidatePath, mainSHA)
	if err := os.WriteFile(filepath.Join(candidatePath, "candidate.txt"), []byte("candidate\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.env, candidatePath, "add", "candidate.txt")
	gitTest(t, f.env, candidatePath, "-c", "user.name=Worker", "-c", "user.email=worker@example.com", "commit", "-m", "candidate")
	candidateSHA := strings.TrimSpace(gitTest(t, f.env, candidatePath, "rev-parse", "HEAD"))
	candidateRef := "refs/posse/candidate/t1"
	gitTest(t, f.env, f.repo, "update-ref", candidateRef, candidateSHA)
	if _, err := f.db.CreateValidationCandidate(ctx, store.ValidationCandidate{
		TaskID: terminalID, Repo: f.project.Name, SubmittedSHA: candidateSHA, CandidateSHA: candidateSHA,
		TargetSHA: mainSHA, ExpectedRemoteSHA: mainSHA, RefName: candidateRef, WorktreePath: candidatePath,
		Summary: "Candidate backlog",
	}); err != nil {
		t.Fatal(err)
	}
	expiredTaskDir := filepath.Join(f.home, "projects", f.project.Name, "tasks", "t1")
	if err := os.MkdirAll(expiredTaskDir, 0o700); err != nil {
		t.Fatal(err)
	}
	expiredArtifact := filepath.Join(expiredTaskDir, "expired.txt")
	if err := os.WriteFile(expiredArtifact, []byte("expired"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveID, err := f.db.CreateTask(ctx, f.project.ID, store.Task{Seq: 2, Type: "change", Title: "Live Task", Branch: "posse/t2", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET state='working' WHERE id=?`, liveID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id) VALUES(?,998,?,'held',?)`, f.project.ID, filepath.Join(f.home, "pool", f.project.Name, "sandbox-998"), liveID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET mount_id=(SELECT id FROM mounts WHERE project_id=? AND n=998) WHERE id=?`, f.project.ID, liveID); err != nil {
		t.Fatal(err)
	}
	liveScratch := filepath.Join(f.home, "scratch", f.project.Name, "t2")
	if err := os.MkdirAll(liveScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	liveScratchFile := filepath.Join(liveScratch, "keep.txt")
	if err := os.WriteFile(liveScratchFile, []byte("live"), 0o600); err != nil {
		t.Fatal(err)
	}

	if !waitForCondition(10*time.Second, func() bool {
		if err := os.Remove(filepath.Join(f.home, "projects", f.project.Name, "project-reclaimer.stamp")); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		runWatchPass(t, f.binary, f.repo, f.leadEnv)
		_, err := os.Stat(path)
		return os.IsNotExist(err)
	}) {
		_, err := os.Stat(path)
		watchLog, _ := os.ReadFile(filepath.Join(f.home, "projects", f.project.Name, "watch.log"))
		t.Fatalf("Project Watch left surplus idle Sandbox at %s: %v\n%s", path, err, watchLog)
	}
	var registrations int
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM mounts WHERE project_id=? AND n=999`, f.project.ID).Scan(&registrations); err != nil {
		t.Fatal(err)
	}
	if registrations != 0 {
		t.Fatal("Project Watch left the reclaimed Sandbox registered")
	}
	if !waitForCondition(10*time.Second, func() bool {
		_, err := os.Stat(expiredArtifact)
		_, candidateErr := os.Stat(candidatePath)
		return os.IsNotExist(err) && os.IsNotExist(candidateErr)
	}) {
		_, err := os.Stat(expiredArtifact)
		watchLog, _ := os.ReadFile(filepath.Join(f.home, "projects", f.project.Name, "watch.log"))
		t.Fatalf("Project Watch left expired Task artifact: %v\n%s", err, watchLog)
	}
	if ref := strings.TrimSpace(gitTest(t, f.env, f.repo, "for-each-ref", "--format=%(refname)", candidateRef)); ref != "" {
		t.Fatalf("Project Watch left candidate ref %s", ref)
	}
	if contents, err := os.ReadFile(liveScratchFile); err != nil || string(contents) != "live" {
		t.Fatalf("Project Watch changed live Task scratch: %q %v", contents, err)
	}
}

func TestProjectWatchFailingReclaimerPassRaisesNoNoticeStorm(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()

	stamp := filepath.Join(f.home, "projects", f.project.Name, "project-reclaimer.stamp")
	if !waitForCondition(10*time.Second, func() bool {
		_, err := os.Stat(stamp)
		return err == nil
	}) {
		t.Fatal("initial Watch Reclaimer pass did not finish")
	}
	if err := os.RemoveAll(filepath.Join(f.home, "backup")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "backup"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stamp); err != nil {
		t.Fatal(err)
	}
	runWatchPass(t, f.binary, f.repo, f.leadEnv)
	var first os.FileInfo
	if !waitForCondition(10*time.Second, func() bool {
		info, err := os.Stat(stamp)
		first = info
		return err == nil
	}) {
		t.Fatal("failing Reclaimer pass left no stamp")
	}
	for range 10 {
		runWatchPass(t, f.binary, f.repo, f.leadEnv)
	}
	second, err := os.Stat(stamp)
	if err != nil || !second.ModTime().Equal(first.ModTime()) {
		t.Fatalf("failing Reclaimer pass reran before its stamp expired: %v", err)
	}
	var notices int
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM notices WHERE project_id=? AND kind IN ('pr_watch_failing','maintenance_failing')`, f.project.ID).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 0 {
		t.Fatalf("failing Reclaimer pass raised %d maintenance Notices", notices)
	}
}
