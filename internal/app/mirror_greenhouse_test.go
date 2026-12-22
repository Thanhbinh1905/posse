package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestGreenhouseMigrationRemovesPosseMirrorHook(t *testing.T) {
	fixture := newStartFixture(t)
	ctx := context.Background()
	mirror, err := ensureRepositoryMirror(ctx, fixture.home, fixture.project, projectRepoTarget(fixture.project), fixture.project.DefaultBranch)
	if err != nil {
		t.Fatal(err)
	}
	hook := filepath.Join(mirror, "hooks", "pre-push")
	if info, err := os.Stat(hook); err != nil || info.Mode().Perm()&0111 == 0 {
		t.Fatalf("fixture mirror does not have an executable pre-push hook: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("delivery = \"greenhouse\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := fixture.service.migrateGreenhouseMirrorHooks(ctx, fixture.home, db); err != nil {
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
