package app

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

// selectedBaseCommit reads the selected branch's tip without fetching or moving
// any ref. The branch name remains in the plan alongside this pinned commit.
func selectedBaseCommit(ctx context.Context, root, ref string) (string, error) {
	if branch, remote := strings.CutPrefix(ref, "refs/remotes/origin/"); remote {
		output, err := gitOutput(ctx, root, "ls-remote", "--heads", "origin", "refs/heads/"+branch)
		if err != nil {
			return "", err
		}
		for _, line := range strings.Split(output, "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[1] == "refs/heads/"+branch {
				return fields[0], nil
			}
		}
		return "", cli.Fail("brief_invalid", "selected base branch disappeared from origin").WithRetry(true)
	}
	return gitOutput(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
}

func taskCheckoutBase(ctx context.Context, root string, task store.Task, member, fallback string) (string, error) {
	plan, err := task.AdmittedBrief()
	if err != nil || plan == nil {
		return fallback, err
	}
	commit, ref := plan.Execution.BaseCommit, plan.Execution.Base
	if member != "" {
		commit = ""
		for _, selected := range plan.Execution.Members {
			if selected.Name == member {
				commit, ref = selected.BaseCommit, selected.Base
				break
			}
		}
	}
	if commit == "" {
		if len(plan.Dependencies) > 0 {
			branch := strings.TrimPrefix(strings.TrimPrefix(ref, "refs/remotes/origin/"), "refs/heads/")
			if _, err := gitOutput(ctx, root, "remote", "get-url", "origin"); err == nil {
				if _, err := gitFetch(ctx, root, "origin", "refs/heads/"+branch); err != nil {
					return "", err
				}
				ref = "refs/remotes/origin/" + branch
			}
			return gitOutput(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
		}
		return fallback, nil
	}
	if _, err := gitOutput(ctx, root, "cat-file", "-e", commit+"^{commit}"); err != nil {
		if branch, remote := strings.CutPrefix(ref, "refs/remotes/origin/"); remote {
			if _, err := gitFetch(ctx, root, "origin", "refs/heads/"+branch); err != nil {
				return "", err
			}
		}
		if _, err := gitOutput(ctx, root, "cat-file", "-e", commit+"^{commit}"); err != nil {
			return "", cli.Fail("git_failed", "the admitted base commit is no longer available", "Restore the selected commit; Posse will not substitute today's branch tip")
		}
	}
	return commit, nil
}

var errSandboxTargetMissing = errors.New("Sandbox target ref is missing")

func sandboxTargetRef(ctx context.Context, worktree, target string) (string, error) {
	if strings.HasPrefix(target, "refs/") {
		if _, err := gitOutput(ctx, worktree, "rev-parse", "--verify", "--quiet", target+"^{commit}"); err == nil {
			return target, nil
		} else if !gitRefMissing(err) {
			return "", err
		}
		return "", fmt.Errorf("%w: %s", errSandboxTargetMissing, target)
	}
	for _, ref := range []string{"refs/heads/" + target, "refs/remotes/origin/" + target} {
		if _, err := gitOutput(ctx, worktree, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			return ref, nil
		} else if !gitRefMissing(err) {
			return "", err
		}
	}
	if _, err := gitOutput(ctx, worktree, "rev-parse", "--verify", "--quiet", target+"^{commit}"); err == nil {
		return target, nil
	} else if !gitRefMissing(err) {
		return "", err
	}
	return "", fmt.Errorf("%w: %s", errSandboxTargetMissing, target)
}

func defaultBranchBase(ctx context.Context, project store.Project) (string, error) {
	originRef := "refs/remotes/origin/" + project.DefaultBranch
	localRef := "refs/heads/" + project.DefaultBranch
	_, originErr := gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", originRef+"^{commit}")
	_, localErr := gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", localRef+"^{commit}")
	if originErr != nil && !gitRefMissing(originErr) {
		return "", originErr
	}
	if localErr != nil && !gitRefMissing(localErr) {
		return "", localErr
	}
	originExists, localExists := originErr == nil, localErr == nil
	if originExists && localExists {
		if _, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", originRef, localRef); err == nil {
			return project.DefaultBranch, nil
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return "", err
			}
			return originRef, nil
		}
	}
	if originExists {
		return originRef, nil
	}
	if localExists {
		return project.DefaultBranch, nil
	}
	if defaultBranchUnborn(ctx, projectRepoTarget(project)) {
		return project.DefaultBranch, nil
	}
	return "", cli.Fail("git_failed", fmt.Sprintf("Project %s has no branch %s to start Tasks from", project.Name, project.DefaultBranch), "Create it in "+project.Root+" with `git branch "+project.DefaultBranch+" <commit>`, then retry")
}

// commitsAheadOfBase counts the commits on HEAD that base lacks. While base is
// the repository's default branch with no commit yet, every commit on HEAD is
// ahead of it; any other missing base is an error.
func commitsAheadOfBase(ctx context.Context, worktree, base string) (string, error) {
	resolved, resolveErr := sandboxTargetRef(ctx, worktree, base)
	if resolveErr == nil {
		base = resolved
	} else if !errors.Is(resolveErr, errSandboxTargetMissing) {
		return "", resolveErr
	}
	_, err := gitOutput(ctx, worktree, "rev-parse", "--verify", "--quiet", base+"^{commit}")
	if err == nil {
		return gitOutput(ctx, worktree, "rev-list", "--count", base+"..HEAD")
	}
	if !gitRefMissing(err) {
		return "", err
	}
	common, err := gitOutput(ctx, worktree, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !defaultBranchUnborn(ctx, repoTarget{Root: common, DefaultBranch: base}) {
		return "", fmt.Errorf("base ref %s does not exist", base)
	}
	if _, err := gitOutput(ctx, worktree, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		if gitRefMissing(err) {
			return "0", nil
		}
		return "", err
	}
	return gitOutput(ctx, worktree, "rev-list", "--count", "HEAD")
}

// gitRefMissing reports whether `git rev-parse --verify --quiet` failed only
// because the revision does not exist.
func gitRefMissing(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 1
}
