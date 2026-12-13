package app

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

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
	if !project.IsWorkspace() && !project.IsDirectory() {
		if _, err := os.Stat(repositoryMirror(filepath.Dir(db.Path), project)); os.IsNotExist(err) {
			return nil
		}
		state, err := db.ProjectWatchState(ctx, project.ID)
		if err != nil {
			return err
		}
		now := time.Now()
		if !store.ProjectWatchInterval(state.CheckoutCheckedAt, parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute), now) {
			return nil
		}
		if _, err := ensureRepositoryMirror(ctx, filepath.Dir(db.Path), project, project.DefaultBranch); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Printf("posse: mirror fetch for %s failed: %v", project.Name, err)
		}
		return db.RecordCheckoutAttempt(ctx, project.ID, now.UnixMilli())
	}
	_, err := s.syncProjectRoot(ctx, db, project, cfg, false)
	return err
}

func repositoryMirror(home string, project store.Project) string {
	return filepath.Join(home, "mirrors", project.Name, project.Name+".git")
}

func ensureRepositoryMirror(ctx context.Context, home string, project store.Project, target string, member ...string) (string, error) {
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
	if err := os.MkdirAll(filepath.Join(mirror, "hooks"), 0700); err != nil {
		return "", err
	}
	if err := atomicfile.Write(filepath.Join(mirror, "hooks", "pre-push"), []byte(mirrorPushHook), 0700); err != nil {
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
	lock, err := acquireFileLock(ctx, mirror+".lock")
	if err != nil {
		return store.Sandbox{}, err
	}
	defer lock.Close()
	path := filepath.Join(home, "tasks", project.Name, taskIDString(task.Seq), project.Name)
	sandbox, err := db.CreateTaskSandbox(ctx, project.ID, task.ID, path)
	if err != nil {
		return sandbox, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return sandbox, err
	}
	adoptions, err := db.TaskAdoptions(ctx, task.ID)
	if err != nil {
		return sandbox, err
	}
	for _, adoption := range adoptions {
		existing = existing || adoption.TaskID == task.ID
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
	_ = lock.Close()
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
			return sandbox, axi.Failure("sandbox_setup_failed", fmt.Sprintf("setup %q failed: %s", command, truncate(strings.TrimSpace(output), 1200)), false, "Fix the setup command, then retry the Task")
		}
	}
	return sandbox, nil
}
