package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/cli"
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

func repositoryMirror(home string, project store.Project) string {
	return filepath.Join(home, "mirrors", project.Name, project.Name+".git")
}

func ensureRepositoryMirror(ctx context.Context, home string, project store.Project, target string, member ...string) (string, error) {
	return ensureRepositoryMirrorForDelivery(ctx, home, project, target, "pr", member...)
}

func ensureRepositoryMirrorForDelivery(ctx context.Context, home string, project store.Project, target, delivery string, member ...string) (string, error) {
	mirror := repositoryMirror(home, project)
	if len(member) > 0 {
		mirror = filepath.Join(home, "mirrors", project.Name, member[0]+".git")
	}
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
		for _, key := range []string{"user.name", "user.email", "user.signingkey", "commit.gpgsign"} {
			if value, err := gitOutput(ctx, project.Root, "config", "--local", "--get", key); err == nil {
				if _, err := gitOutput(ctx, mirror, "config", key, value); err != nil {
					return "", err
				}
			}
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
	if _, err := gitFetch(ctx, mirror, "origin"); err != nil {
		return "", err
	}
	return mirror, nil
}

func (s *Service) migrateGreenhouseMirrorHooks(ctx context.Context, home string, db *store.DB) error {
	projects, err := db.Projects(ctx)
	if err != nil {
		return err
	}
	for _, project := range projects {
		cfg, err := config.Load(home, project.Name)
		if err != nil {
			return err
		}
		if project.IsDirectory() {
			continue
		}
		targets, err := projectTargets(ctx, db, project)
		if err != nil {
			return err
		}
		for _, target := range targets {
			if mirrorDelivery(project, cfg, target) != "greenhouse" {
				continue
			}
			mirror := filepath.Join(home, "mirrors", project.Name, target.Name+".git")
			if _, err := os.Stat(filepath.Join(mirror, "HEAD")); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			lock, err := acquireFileLock(ctx, mirror+".lock")
			if err != nil {
				return err
			}
			removeErr := removeMirrorPushHook(mirror)
			closeErr := lock.Close()
			if removeErr != nil {
				return removeErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
	}
	return nil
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
		return nil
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

func acquireSandbox(ctx context.Context, db *store.DB, project store.Project, task store.Task, home, _ string, setup []string, delivery string) (string, error) {
	mirror, err := ensureRepositoryMirrorForDelivery(ctx, home, project, taskTargetBranch(project, task), delivery)
	if err != nil {
		return "", err
	}
	lock, err := acquireFileLock(ctx, mirror+".lock")
	if err != nil {
		return "", err
	}
	defer lock.Close()
	path := filepath.Join(home, "tasks", project.Name, taskIDString(task.Seq), project.Name)
	if err := db.SetTaskWorktree(ctx, task.ID, path); err != nil {
		return path, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return path, err
	}
	args := []string{"worktree", "add"}
	if defaultBranchUnborn(ctx, projectRepoTarget(project)) {
		args = append(args, "--orphan", "-b", task.Branch, path)
	} else {
		baseRef := task.BaseRef
		if baseRef == project.DefaultBranch || baseRef == "refs/heads/"+project.DefaultBranch {
			local, err := gitOutput(ctx, project.Root, "rev-parse", "refs/heads/"+project.DefaultBranch)
			if err != nil {
				return path, err
			}
			if _, err := gitFetch(ctx, mirror, project.Root, local); err != nil {
				return path, err
			}
			baseRef = "refs/remotes/origin/" + project.DefaultBranch
			if _, err := gitOutput(ctx, mirror, "merge-base", "--is-ancestor", baseRef, local); err == nil {
				baseRef = local
			}
			if _, err := gitOutput(ctx, mirror, "update-ref", "refs/heads/"+project.DefaultBranch, baseRef); err != nil {
				return path, err
			}
		}
		if _, err := gitOutput(ctx, mirror, "cat-file", "-e", baseRef+"^{commit}"); err != nil {
			if _, err := gitFetch(ctx, mirror, project.Root, baseRef); err != nil {
				return path, err
			}
			baseRef, err = gitOutput(ctx, project.Root, "rev-parse", baseRef)
			if err != nil {
				return path, err
			}
		}
		base, err := taskCheckoutBase(ctx, mirror, task, "", baseRef)
		if err != nil {
			return path, err
		}
		args = append(args, "-b", task.Branch, path, base)
	}
	_ = lock.Close()
	if _, err := os.Stat(filepath.Join(path, ".git")); err == nil {
		if _, err := gitOutput(ctx, path, "checkout", task.Branch); err != nil {
			return path, err
		}
	} else if _, err := gitOutput(ctx, mirror, args...); err != nil {
		return path, err
	}
	if hasSubmodules, err := worktreeHasSubmodules(ctx, path); err != nil {
		return path, err
	} else if hasSubmodules {
		if _, err := commandStdoutArgsWithEnv(ctx, path, []string{"PATH=" + gitSubmodulePath()}, "git", "-C", path, "submodule", "update", "--init", "--recursive"); err != nil {
			return path, err
		}
	}
	for _, command := range setup {
		if output, err := commandOutput(ctx, path, command); err != nil {
			return path, cli.Fail("sandbox_setup_failed", fmt.Sprintf("setup %q failed: %s", command, truncate(strings.TrimSpace(output), 1200)), "Fix the setup command, then retry the Task")
		}
	}
	return path, nil
}
