package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

func resolveLocalOrigin(root, remote string) string {
	if remoteOriginHost(remote) == "local" && !strings.Contains(remote, "://") && !filepath.IsAbs(remote) {
		return filepath.Join(root, remote)
	}
	return remote
}

func mirrorOriginURL(ctx context.Context, repo repoTarget) string {
	origin, err := gitOutput(ctx, repo.Root, "remote", "get-url", "origin")
	if err != nil || origin == "" {
		return repo.Root
	}
	return resolveLocalOrigin(repo.Root, origin)
}

func syncMirrorOrigin(ctx context.Context, repo repoTarget, mirror, origin string) error {
	if current, err := gitOutput(ctx, mirror, "config", "--get", "remote.origin.url"); err != nil || current != origin {
		if _, err := gitOutput(ctx, mirror, "config", "--replace-all", "remote.origin.url", origin); err != nil {
			return err
		}
	}
	if pushURL, err := gitOutput(ctx, repo.Root, "remote", "get-url", "--push", "origin"); err == nil && pushURL != "" {
		if pushURL = resolveLocalOrigin(repo.Root, pushURL); pushURL != origin {
			if current, err := gitOutput(ctx, mirror, "config", "--get", "remote.origin.pushurl"); err != nil || current != pushURL {
				if _, err := gitOutput(ctx, mirror, "config", "--replace-all", "remote.origin.pushurl", pushURL); err != nil {
					return err
				}
			}
			return nil
		}
	}
	_, _ = gitOutput(ctx, mirror, "config", "--unset-all", "remote.origin.pushurl")
	return nil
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
	origin := mirrorOriginURL(ctx, repo)
	if _, err := os.Stat(filepath.Join(mirror, "HEAD")); os.IsNotExist(err) {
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
			if err := syncMirrorOrigin(ctx, repo, staging, origin); err != nil {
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
	// The Project's origin or pushurl can be added or changed after the mirror was cloned.
	if err := syncMirrorOrigin(ctx, repo, mirror, origin); err != nil {
		return "", err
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
	}
	if err := prepareMirrorPushHook(ctx, mirror); err != nil {
		return "", err
	}
	if !localOnly {
		_, err = gitFetch(ctx, mirror, "origin")
	}
	return mirror, err
}

// Greenhouse refuses any executable hook it can see, so the push hook lives
// outside the mirror's shared hooks and each protected worktree points at it.
func prepareMirrorPushHook(ctx context.Context, mirror string) error {
	hooks := filepath.Join(mirror, "posse-hooks")
	if err := os.MkdirAll(hooks, 0700); err != nil {
		return err
	}
	// Read-only, so a hook installer cannot write over the refusal.
	for name, content := range map[string]string{"pre-push": guardedPushHook, "forward": "#!/bin/sh\n" + forwardHook} {
		if err := atomicfile.Write(filepath.Join(hooks, name), []byte(content), 0500); err != nil {
			return err
		}
	}
	for _, name := range strings.Fields("pre-commit pre-merge-commit prepare-commit-msg commit-msg post-commit pre-rebase post-checkout post-merge post-rewrite applypatch-msg pre-applypatch post-applypatch pre-auto-gc post-index-change sendemail-validate") {
		if err := os.Symlink("forward", filepath.Join(hooks, name)); err != nil && !os.IsExist(err) {
			return err
		}
	}
	if enabled, _ := gitOutput(ctx, mirror, "config", "--get", "extensions.worktreeConfig"); enabled == "true" {
		return nil
	}
	// With worktreeConfig on, a shared core.bare would make every worktree bare.
	for _, args := range [][]string{{"--file", filepath.Join(mirror, "config.worktree"), "core.bare", "true"}, {"core.bare", "false"}, {"extensions.worktreeConfig", "true"}} {
		if _, err := gitOutput(ctx, mirror, append([]string{"config"}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// refuseTargetPushes covers a push from the worktree or from the mirror itself.
// `git worktree add` copies the mirror's setting, so a Greenhouse worktree unsets it.
func refuseTargetPushes(ctx context.Context, mirror, worktree string) error {
	hooks := filepath.Join(mirror, "posse-hooks")
	if _, err := gitOutput(ctx, mirror, "config", "--file", filepath.Join(mirror, "config.worktree"), "core.hooksPath", hooks); err != nil {
		return err
	}
	_, err := gitOutput(ctx, worktree, "config", "--worktree", "core.hooksPath", hooks)
	return err
}

// migrateMirrorPushHooks moves mirrors off the shared push hook of older builds.
func (s *Service) migrateMirrorPushHooks(ctx context.Context, home string, db *store.DB) error {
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
	if project.IsDirectory() {
		return nil
	}
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return err
	}
	tasks, err := db.OpenTasks(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, target := range targets {
		mirror := filepath.Join(home, "mirrors", project.Name, target.Name+".git")
		if _, err := os.Stat(filepath.Join(mirror, "HEAD")); os.IsNotExist(err) {
			continue
		}
		lock, err := acquireFileLock(ctx, mirror+".lock")
		if err != nil {
			return err
		}
		if err := errors.Join(migrateMirrorHook(ctx, db, mirror, target.Name, tasks), lock.Close()); err != nil {
			return err
		}
	}
	return nil
}

// The shared hook goes last, so a failed migration leaves pushes refused.
func migrateMirrorHook(ctx context.Context, db *store.DB, mirror, member string, tasks []store.Task) error {
	if err := prepareMirrorPushHook(ctx, mirror); err != nil {
		return err
	}
	for _, task := range tasks {
		repos, err := db.TaskRepos(ctx, task.ID)
		if err != nil {
			return err
		}
		for _, repo := range repos {
			if repo.Repo != member || task.Type == "change" && repo.MergeMode == "greenhouse" {
				continue
			}
			// A Sandbox that is gone, or not this mirror's, is not Posse's to configure.
			common, err := gitOutput(ctx, repo.WorktreePath, "rev-parse", "--path-format=absolute", "--git-common-dir")
			if err != nil || resolvedPath(common) != resolvedPath(mirror) {
				continue
			}
			if err := refuseTargetPushes(ctx, mirror, repo.WorktreePath); err != nil {
				return err
			}
		}
	}
	// Another pre-push here is the repository's own, which posse-hooks forwards to.
	legacy := filepath.Join(mirror, "hooks", "pre-push")
	if content, _ := os.ReadFile(legacy); string(content) == mirrorPushHook {
		return os.Remove(legacy)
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
		return fmt.Errorf("mirror %s has a pre-push hook not written by Posse", mirror)
	}
	return os.Remove(path)
}

// Posse's core.hooksPath hides the repository's own hooks, so each one forwards to them.
const forwardHook = `common=$(git rev-parse --path-format=absolute --git-common-dir)
dir=$(git config --file "$common/config" --path core.hooksPath || git config --global --path core.hooksPath || echo "$common/hooks")
[ ! -x "$dir/${0##*/}" ] || exec "$dir/${0##*/}" "$@"
`

// The refusal runs first, then the repository's pre-push gets the same stdin.
const guardedPushHook = `#!/bin/sh
input=$(cat)
feed() { [ -z "$input" ] || printf '%s\n' "$input"; }
feed | (
` + mirrorPushHook + `) || exit 1
feed | (
` + forwardHook + `)
`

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
