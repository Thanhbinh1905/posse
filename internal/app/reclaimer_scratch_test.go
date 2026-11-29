package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestReclaimerPlanUsesTaskSequenceWhenTaskIDIsUnavailable(t *testing.T) {
	project := store.Project{Name: "shop"}
	plan := reclaimerPlan([]pruneItem{{kind: "artifacts", label: "t2", seq: 2}}, project)
	if got := plan[0]["owner"]; got != "t2" {
		t.Fatalf("artifact owner = %v, want t2", got)
	}
}

func TestPruneSafetyPredicatesMatchActualItemKinds(t *testing.T) {
	for _, test := range []struct {
		kind string
		want string
	}{
		{kind: "artifacts", want: "retention"},
		{kind: "worktree-registration", want: "registration"},
	} {
		t.Run(test.kind, func(t *testing.T) {
			if got := pruneSafetyPredicate(test.kind); !strings.Contains(got, test.want) || strings.Contains(got, "apply-time lease") {
				t.Fatalf("pruneSafetyPredicate(%q) = %q, want predicate containing %q", test.kind, got, test.want)
			}
		})
	}
}

func TestReclaimTaskCandidatesRejectsRefOutsideTaskNamespace(t *testing.T) {
	ctx := context.Background()
	home := filepath.Join(t.TempDir(), "home")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := filepath.Join(t.TempDir(), "repo")
	initRepo(t, repo)
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Candidate ref safety"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(ctx, project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	shaOutput, err := gitOutput(ctx, repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.TrimSpace(shaOutput)
	_, err = db.CreateValidationCandidate(ctx, store.ValidationCandidate{
		TaskID: task.ID, Repo: project.Name, SubmittedSHA: sha, CandidateSHA: sha,
		TargetSHA: sha, ExpectedRemoteSHA: sha, RefName: "refs/heads/main",
		WorktreePath: filepath.Join(home, "projects", "shop", "tasks", "t1", "candidates", "shop", "g1"),
		Summary:      "Malformed persisted ref",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, cleanupErr := (&Service{}).reclaimTaskCandidates(ctx, db, home, project, task)
	if _, err := gitOutput(ctx, repo, "rev-parse", "--verify", "refs/heads/main"); err != nil {
		t.Fatalf("unrelated main ref was removed (cleanup error: %v): %v", cleanupErr, err)
	}
	if cleanupErr == nil {
		t.Fatal("candidate cleanup accepted a persisted ref outside the Task namespace")
	}
}

func TestTaskCandidateRootRejectsSymlinkedAncestor(t *testing.T) {
	home := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(home, "projects")); err != nil {
		t.Fatal(err)
	}
	root, err := taskCandidateRoot(home, store.Project{Name: "shop"}, store.Task{Seq: 1})
	if err == nil {
		t.Fatalf("candidate root %s accepted symlinked projects ancestor", root)
	}
}

func TestReclaimCandidateWorktreeRejectsSymlinkedIntermediatePath(t *testing.T) {
	home := t.TempDir()
	candidateRoot := filepath.Join(home, "projects", "shop", "tasks", "t1", "candidates")
	outside := t.TempDir()
	if err := os.MkdirAll(candidateRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(candidateRoot, "shop")); err != nil {
		t.Fatal(err)
	}
	candidatePath := filepath.Join(candidateRoot, "shop", "g1")
	if err := reclaimCandidateWorktree(context.Background(), t.TempDir(), candidateRoot, candidatePath); err == nil {
		t.Fatal("candidate worktree path through a symlink was accepted")
	}
}

func TestRemoveScratchWorktreesReportsPermissionAndContinues(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "home")
	scratch := filepath.Join(home, "scratch", "shop", "t1")
	blocked := filepath.Join(scratch, "blocked")
	removable := filepath.Join(scratch, "removable")
	if err := os.MkdirAll(filepath.Dir(blocked), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{blocked, removable} {
		if _, err := gitOutput(context.Background(), repo, "worktree", "add", "--detach", path, "HEAD"); err != nil {
			t.Fatal(err)
		}
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	shimDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(shimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	shim := "#!/bin/sh\ncase \"$*\" in *\"worktree remove --force " + blocked + "\"*) echo 'Permission denied' >&2; exit 1;; esac\nexec " + realGit + " \"$@\"\n"
	gitShim := filepath.Join(shimDir, "git")
	if err := os.WriteFile(gitShim, []byte(shim), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	err = removeTaskScratchWorktrees(context.Background(), repo, scratch)
	if !isPermissionError(err) {
		t.Fatalf("removeTaskScratchWorktrees error = %v, want permission error", err)
	}
	var removal *worktreeRemovalError
	if !errors.As(err, &removal) || removal.path != blocked {
		t.Fatalf("worktree error = %#v, want path %s", removal, blocked)
	}
	registered, err := gitWorktreeRegistered(context.Background(), repo, removable)
	if err != nil || registered {
		t.Fatalf("unblocked worktree remains registered=%v err=%v", registered, err)
	}
	registered, err = gitWorktreeRegistered(context.Background(), repo, blocked)
	if err != nil || !registered {
		t.Fatalf("blocked worktree registered=%v err=%v; want retained registration", registered, err)
	}
}

func TestRemoveScratchWorktreesBeforeScratchDirectory(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	if _, err := gitOutput(context.Background(), repo, "branch", "scratch-work"); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "change", Title: "Task", Branch: "posse/task", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	task, err := db.TaskByID(context.Background(), project.ID, taskID)
	if err != nil {
		t.Fatal(err)
	}
	scratch, err := ensureTaskScratch(home, project, task)
	if err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(scratch, "nested-worktree")
	if _, err := gitOutput(context.Background(), repo, "worktree", "add", worktree, "scratch-work"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskScratchWorktrees(context.Background(), repo, scratch); err != nil {
		t.Fatal(err)
	}
	if err := removeTaskScratch(home, project, task); err != nil {
		t.Fatal(err)
	}
	listed, err := gitOutput(context.Background(), repo, "worktree", "list", "--porcelain")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(listed, filepath.Clean(worktree)) || strings.Contains(listed, "prunable") {
		t.Fatalf("scratch worktree registration remains: %s", listed)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Fatalf("scratch worktree path still exists: %v", err)
	}
}
