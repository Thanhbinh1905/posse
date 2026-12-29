package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGreenhouseMigrationRemovesPosseMirrorHook(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	mirror, err := ensureRepositoryMirror(ctx, fixture.home, fixture.project, projectRepoTarget(fixture.project), fixture.project.DefaultBranch)
	if err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(mirror, "hooks", "pre-push")
	if err := os.WriteFile(hook, []byte(mirrorPushHook), 0o700); err != nil {
		t.Fatalf("write the shared hook an older build left: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("delivery = \"greenhouse\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openStore(t, fixture.home)
	if err := fixture.service.migrateMirrorPushHooks(ctx, fixture.home, db); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Fatalf("Greenhouse mirror retained Posse's pre-push hook: %v", err)
	}
	hooks, err := gitOutput(ctx, mirror, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(hooks)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".sample") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 != 0 {
			t.Errorf("Greenhouse hooks path contains executable %s", entry.Name())
		}
	}
	t.Logf("Greenhouse hooks path: %s; entries: %v", hooks, entries)
	if _, err := ensureRepositoryMirror(ctx, fixture.home, fixture.project, projectRepoTarget(fixture.project), fixture.project.DefaultBranch); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(hook); !os.IsNotExist(err) {
		t.Fatalf("Greenhouse mirror recreated Posse's pre-push hook: %v", err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureRepositoryMirror(ctx, fixture.home, fixture.project, projectRepoTarget(fixture.project), fixture.project.DefaultBranch); err == nil || !strings.Contains(err.Error(), "not written by Posse") {
		t.Fatalf("Greenhouse mirror did not report a foreign hook: %v", err)
	}
	if info, err := os.Stat(hook); err != nil || info.Mode().Perm()&0o111 == 0 {
		t.Fatalf("Greenhouse mirror removed the foreign hook: %v", err)
	}
}

func TestEnsureRepositoryMirrorRefreshesOrigin(t *testing.T) {
	f, ctx := newStartFixture(t), context.Background()
	mirror, err := ensureRepositoryMirror(ctx, f.home, f.project, projectRepoTarget(f.project), f.project.DefaultBranch)
	remote, other := filepath.Join(filepath.Dir(f.repo), "remote.git"), filepath.Join(filepath.Dir(f.repo), "other.git")
	gitTest(t, f.repo, "clone", "--bare", f.repo, remote)
	gitTest(t, f.repo, "clone", "--bare", f.repo, other)
	for i, step := range [][]string{{"remote", "add", "origin", "../remote.git", remote, remote}, {"remote", "set-url", "--push", "origin", "../other.git", other, "origin"}, {"remote", "remove", "origin", f.repo, "origin"}} {
		gitTest(t, f.repo, step[:len(step)-2]...)
		stale := publishRemote(ctx, f.repo, mirror)
		_, err2 := ensureRepositoryMirror(ctx, f.home, f.project, projectRepoTarget(f.project), f.project.DefaultBranch)
		if got, err3 := gitOutput(ctx, mirror, "remote", "get-url", "--push", "origin"); err != nil || err2 != nil || err3 != nil || stale != step[len(step)-1] || got != step[len(step)-2] {
			t.Fatalf("step %d stale=%q push=%q want=%q/%q errs=%v/%v/%v", i, stale, got, step[len(step)-1], step[len(step)-2], err, err2, err3)
		}
	}
}
