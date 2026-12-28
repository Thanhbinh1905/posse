package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/prepare"
	"github.com/thanhbinh1905/posse/internal/store"
)

func mirrorWritable(root, common string) []string {
	if strings.HasSuffix(root, ".git") && filepath.Base(filepath.Dir(filepath.Dir(root))) == "mirrors" {
		return []string{common}
	}
	return nil
}

func taskRepositoryRoot(project store.Project, task store.Task) string {
	path := task.WorktreePath
	member := project.Name
	if filepath.Base(filepath.Dir(path)) == project.Name {
		member = projectName(filepath.Base(path))
		path = filepath.Dir(path)
	}
	parent := filepath.Dir(path)
	projectTasks := filepath.Dir(parent)
	tasks := filepath.Dir(projectTasks)
	if filepath.Base(path) == project.Name && strings.HasPrefix(filepath.Base(parent), "t") && filepath.Base(projectTasks) == project.Name && filepath.Base(tasks) == "tasks" {
		return filepath.Join(filepath.Dir(tasks), "mirrors", project.Name, member+".git")
	}
	return project.Root
}

func prepareSandboxForKind(kind config.Kind, sandboxPath, projectRoot string, repository ...string) error {
	switch kind.Prepare {
	case "claude-trust":
		return prepare.ClaudeTrust(sandboxPath, projectRoot, repository...)
	case "codex-trust":
		return prepare.CodexTrust(sandboxPath)
	default:
		return nil
	}
}

func (s *Service) syncTaskRepositories(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	_, err := s.syncProjectRoot(ctx, db, project, cfg, false)
	return err
}

func ensureRepositoryMirror(ctx context.Context, home string, project store.Project, repo repoTarget, target string, localOnlyOption ...bool) (string, error) {
	localOnly := len(localOnlyOption) > 0 && localOnlyOption[0]
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return "", err
	}
	repo.OriginHost = originHost(ctx, repo.Root)
	delivery := mirrorDelivery(ctx, project, cfg, repo)
	if err := config.ValidateDelivery(delivery); err != nil {
		return "", err
	}
	mirror := filepath.Join(home, "mirrors", project.Name, defaultValue(repo.Name, project.Name)+".git")
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		return "", err
	}
	lock, err := acquireFileLockWithin(ctx, mirror+".lock", fetchLockWaitBudget)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); os.IsNotExist(err) {
		origin, err := gitOutput(ctx, repo.Root, "remote", "get-url", "origin")
		if err != nil {
			origin = repo.Root
		}
		staging := mirror + ".new"
		_ = os.RemoveAll(staging)
		source := origin
		if localOnly {
			source = repo.Root
		}
		if _, err := gitOutput(ctx, repo.Root, "clone", "--bare", "--no-hardlinks", source, staging); err != nil {
			return "", err
		}
		if localOnly {
			if repo.OriginHost == "local" && !strings.Contains(origin, "://") && !filepath.IsAbs(origin) {
				origin = filepath.Join(repo.Root, origin)
			}
			if _, err := gitOutput(ctx, staging, "remote", "set-url", "origin", origin); err != nil {
				return "", err
			}
			if _, err := gitFetch(ctx, staging, repo.Root, "+refs/remotes/origin/*:refs/remotes/origin/*"); err != nil {
				return "", err
			}
			for _, branch := range []string{project.DefaultBranch, target} {
				_, _ = gitOutput(ctx, staging, "update-ref", "refs/heads/"+branch, "refs/remotes/origin/"+branch)
			}
		}
		if _, err := gitOutput(ctx, staging, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return "", err
		}
		if err := os.Rename(staging, mirror); err != nil {
			return "", err
		}
	}
	for _, key := range []string{"user.name", "user.email", "user.signingkey", "commit.gpgsign"} {
		if value, err := gitOutput(ctx, repo.Root, "config", "--get", key); err == nil {
			if _, err := gitOutput(ctx, mirror, "config", "--replace-all", key, value); err != nil {
				return "", err
			}
		} else {
			_, _ = gitOutput(ctx, mirror, "config", "--unset-all", key)
		}
	}
	for _, branch := range []string{project.DefaultBranch, target} {
		if branch == "" {
			continue
		}
		if _, err := gitOutput(ctx, mirror, "config", "--fixed-value", "--replace-all", "posse.protectedBranch", branch, branch); err != nil {
			return "", err
		}
	}
	if delivery == "greenhouse" {
		if err := removeMirrorPushHook(mirror); err != nil {
			return "", err
		}
	} else {
		if err := os.MkdirAll(filepath.Join(mirror, "hooks"), 0700); err != nil {
			return "", err
		}
		if err := atomicfile.Write(filepath.Join(mirror, "hooks", "pre-push"), []byte(mirrorPushHook), 0700); err != nil {
			return "", err
		}
	}
	if !localOnly {
		_, err = gitFetch(ctx, mirror, "origin")
	}
	return mirror, err
}

func (s *Service) migrateGreenhouseMirrorHooks(ctx context.Context, home string, db *store.DB) error {
	projects, err := db.Projects(ctx)
	if err != nil {
		return err
	}
	for _, project := range projects {
		for err, state := store.ErrBusy, (&watchPassState{lastFailures: map[string]string{}}); store.IsOnlyBusy(err) && ctx.Err() == nil; {
			err = migrateProjectMirrorHooks(ctx, home, db, project)
			settleWatchPhase(&axi.Context{Context: ctx, ErrOut: os.Stderr}, db, project, state, "startup", err)
		}
	}
	return nil
}

func migrateProjectMirrorHooks(ctx context.Context, home string, db *store.DB, project store.Project) error {
	cfg, err := config.Load(home, project.Name)
	if err != nil || project.IsDirectory() {
		return err
	}
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return err
	}
	for _, target := range targets {
		// The stored origin is stale for a member that gained one after registration.
		target.OriginHost = ""
		if target.Greenhouse, err = openGreenhouseMember(ctx, db, project, target.Name); err != nil {
			return err
		}
		if mirrorDelivery(ctx, project, cfg, target) != "greenhouse" {
			continue
		}
		mirror := filepath.Join(home, "mirrors", project.Name, target.Name+".git")
		if _, err := os.Stat(filepath.Join(mirror, "HEAD")); os.IsNotExist(err) {
			continue
		}
		lock, err := acquireFileLock(ctx, mirror+".lock")
		if err != nil {
			return err
		}
		if err := errors.Join(removeMirrorPushHook(mirror), lock.Close()); err != nil {
			return err
		}
	}
	return nil
}

// openGreenhouseMember reports whether an open Task Merges the member through
// Greenhouse, which refuses the push hook of the mirror they share.
func openGreenhouseMember(ctx context.Context, db *store.DB, project store.Project, name string) (bool, error) {
	tasks, err := db.OpenTasks(ctx, project.ID)
	if err != nil {
		return false, err
	}
	for _, task := range tasks {
		plan, err := task.AdmittedBrief()
		if err != nil {
			return false, err
		}
		if plan != nil && slices.ContainsFunc(plan.Execution.Members, func(member store.Member) bool { return member.Name == name && member.Delivery == "greenhouse" }) {
			return true, nil
		}
	}
	return false, nil
}

func removeMirrorPushHook(mirror string) error {
	path := filepath.Join(mirror, "hooks", "pre-push")
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(content) != mirrorPushHook {
		return fmt.Errorf("mirror %s has a pre-push hook not written by Posse", mirror)
	}
	return os.Remove(path)
}

const mirrorPushHook = `#!/bin/sh
while read -r local_ref local_sha remote_ref remote_sha; do
  case "$remote_ref" in
    refs/heads/*)
      if git config --get-all posse.protectedBranch | grep -Fxq -- "${remote_ref#refs/heads/}"; then
        echo "posse: refusing push to protected target $remote_ref; publish the Task branch instead" >&2
        exit 1
      fi
      ;;
  esac
done
`
