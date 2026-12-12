package app

import (
	"context"
	"fmt"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/prepare"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

func mirrorWritable(root, common string) []string {
	if strings.HasSuffix(root, ".git") && filepath.Base(filepath.Dir(filepath.Dir(root))) == "mirrors" {
		return []string{common}
	}
	return nil
}

func taskRepositoryRoot(project store.Project, task store.Task) string {
	parent := filepath.Dir(task.WorktreePath)
	projectTasks := filepath.Dir(parent)
	tasks := filepath.Dir(projectTasks)
	if filepath.Base(task.WorktreePath) == project.Name && filepath.Base(parent) == taskIDString(task.Seq) && filepath.Base(projectTasks) == project.Name && filepath.Base(tasks) == "tasks" {
		return repositoryMirror(filepath.Dir(tasks), project)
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
	if !project.IsWorkspace() && !project.IsDirectory() {
		_, err := ensureRepositoryMirror(ctx, filepath.Dir(db.Path), project, project.DefaultBranch)
		return err
	}
	_, err := s.syncProjectRoot(ctx, db, project, cfg, false)
	return err
}

func repositoryMirror(home string, project store.Project) string {
	return filepath.Join(home, "mirrors", project.Name, project.Name+".git")
}

func ensureRepositoryMirror(ctx context.Context, home string, project store.Project, target string) (string, error) {
	mirror := repositoryMirror(home, project)
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		return "", err
	}
	lock, err := acquireFileLock(ctx, mirror+".lock")
	if err != nil {
		return "", err
	}
	defer lock.Close()
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); os.IsNotExist(err) {
		origin, err := gitOutput(ctx, project.Root, "remote", "get-url", "origin")
		if err != nil {
			origin = project.Root
		}
		if _, err := gitOutput(ctx, project.Root, "clone", "--bare", "--no-hardlinks", origin, mirror); err != nil {
			return "", err
		}
		if _, err := gitOutput(ctx, mirror, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*"); err != nil {
			return "", err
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
	if err := os.MkdirAll(filepath.Join(mirror, "hooks"), 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(mirror, "hooks", "pre-push"), []byte(mirrorPushHook), 0700); err != nil {
		return "", err
	}
	if _, err := gitFetch(ctx, mirror, "origin"); err != nil {
		return "", err
	}
	return mirror, nil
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

func acquireSandbox(ctx context.Context, db *store.DB, project store.Project, task store.Task, home, clean string, setup []string) (store.Sandbox, error) {
	return acquireSandboxWithBranch(ctx, db, project, task, home, clean, setup, false)
}

func acquireSandboxForExistingBranch(ctx context.Context, db *store.DB, project store.Project, task store.Task, home, clean string, setup []string) (store.Sandbox, error) {
	return acquireSandboxWithBranch(ctx, db, project, task, home, clean, setup, true)
}

func acquireSandboxWithBranch(ctx context.Context, db *store.DB, project store.Project, task store.Task, home, _ string, setup []string, existing bool) (store.Sandbox, error) {
	if task.SandboxID != 0 {
		return db.SandboxByTask(ctx, task.ID)
	}
	mirror, err := ensureRepositoryMirror(ctx, home, project, taskTargetBranch(project, task))
	if err != nil {
		return store.Sandbox{}, err
	}
	path := filepath.Join(home, "tasks", project.Name, taskIDString(task.Seq), project.Name)
	sandbox, err := db.CreateTaskSandbox(ctx, project.ID, task.ID, path)
	if err != nil {
		return sandbox, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return sandbox, err
	}
	args := []string{"worktree", "add"}
	if existing {
		args = append(args, path, task.Branch)
	} else if defaultBranchUnborn(ctx, projectRepoTarget(project)) {
		args = append(args, "--orphan", "-b", task.Branch, path)
	} else {
		baseRef := task.BaseRef
		if baseRef == project.DefaultBranch || baseRef == "refs/heads/"+project.DefaultBranch {
			local, err := gitOutput(ctx, project.Root, "rev-parse", "refs/heads/"+project.DefaultBranch)
			if err != nil {
				return sandbox, err
			}
			if _, err := gitFetch(ctx, mirror, project.Root, local); err != nil {
				return sandbox, err
			}
			baseRef = "refs/remotes/origin/" + project.DefaultBranch
			if _, err := gitOutput(ctx, mirror, "merge-base", "--is-ancestor", baseRef, local); err == nil {
				baseRef = local
			}
			if _, err := gitOutput(ctx, mirror, "update-ref", "refs/heads/"+project.DefaultBranch, baseRef); err != nil {
				return sandbox, err
			}
		}
		if _, err := gitOutput(ctx, mirror, "cat-file", "-e", baseRef+"^{commit}"); err != nil {
			if _, err := gitFetch(ctx, mirror, project.Root, baseRef); err != nil {
				return sandbox, err
			}
			baseRef, err = gitOutput(ctx, project.Root, "rev-parse", baseRef)
			if err != nil {
				return sandbox, err
			}
		}
		base, err := taskCheckoutBase(ctx, mirror, task, "", baseRef)
		if err != nil {
			return sandbox, err
		}
		args = append(args, "-b", task.Branch, path, base)
	}
	if _, err := os.Stat(filepath.Join(path, ".git")); err == nil {
		if _, err := gitOutput(ctx, path, "checkout", task.Branch); err != nil {
			return sandbox, err
		}
	} else if _, err := gitOutput(ctx, mirror, args...); err != nil {
		return sandbox, err
	}
	if hasSubmodules, err := worktreeHasSubmodules(ctx, path); err != nil {
		return sandbox, err
	} else if hasSubmodules {
		if _, err := commandStdoutArgsWithEnv(ctx, path, []string{"PATH=" + gitSubmodulePath()}, "git", "-C", path, "submodule", "update", "--init", "--recursive"); err != nil {
			return sandbox, err
		}
	}
	for _, command := range setup {
		if output, err := commandOutput(ctx, path, command); err != nil {
			return sandbox, fmt.Errorf("sandbox setup %q: %s: %w", command, output, err)
		}
	}
	return sandbox, nil
}
