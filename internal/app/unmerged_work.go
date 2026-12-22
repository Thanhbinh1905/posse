package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"

	"github.com/thanhbinh1905/posse/internal/store"
)

// Anything it cannot prove empty counts as work.
func (s *Service) unmergedWork(ctx context.Context, project store.Project, task store.Task) (string, error) {
	if project.Kind == store.ProjectKindWorkspace || task.Type == "review" || task.Type == "change" && task.PRURL != "" {
		return "Task may hold work beyond its base", nil
	}
	if task.WorktreePath == "" || task.BaseRef == "" {
		return "Task has no recorded Sandbox or base ref", nil
	}
	if _, err := os.Stat(task.WorktreePath); err != nil {
		if os.IsNotExist(err) {
			return "Task Sandbox is missing", nil
		}
		return "", err
	}
	baseRef, err := currentTaskBaseRef(ctx, project, task)
	if errors.Is(err, errSandboxTargetMissing) {
		if _, unbornErr := commitsAheadOfBase(ctx, task.WorktreePath, task.BaseRef); unbornErr != nil {
			return "Task base ref is unknown: " + task.BaseRef, nil
		}
		baseRef, err = task.BaseRef, nil
	}
	if err != nil {
		return "", err
	}
	count := ""
	contained, err := localBranchContainedInTarget(ctx, project, task)
	if err != nil {
		return "", err
	}
	if contained {
		count = "0"
	} else {
		count, err = commitsAheadOfBase(ctx, task.WorktreePath, baseRef)
		if err != nil {
			return "", err
		}
	}
	if ahead, convErr := strconv.Atoi(count); convErr != nil || ahead != 0 {
		return fmt.Sprintf("branch has %s commits ahead of %s", count, baseRef), nil
	}
	status, err := gitStatusOutput(ctx, task.WorktreePath, "--porcelain", "--untracked-files=all")
	if err != nil {
		return "", err
	}
	if status != "" {
		return "Sandbox has uncommitted changes", nil
	}
	return "", nil
}

func localBranchContainedInTarget(ctx context.Context, project store.Project, task store.Task) (bool, error) {
	if task.MergeMode != "local" || task.Branch == "" {
		return false, nil
	}
	branchTip, err := gitOutput(ctx, taskRepositoryRoot(project, task), "rev-parse", "--verify", "--quiet", "refs/heads/"+task.Branch+"^{commit}")
	if err != nil {
		if gitRefMissing(err) {
			return false, nil
		}
		return false, err
	}
	if _, err := gitOutput(ctx, project.Root, "cat-file", "-e", branchTip+"^{commit}"); err != nil {
		return false, nil
	}
	worktreeTip, err := gitOutput(ctx, task.WorktreePath, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil || worktreeTip != branchTip {
		return false, err
	}
	target := taskTargetBranch(project, task)
	for _, ref := range []string{"refs/heads/" + target, "refs/remotes/origin/" + target} {
		if _, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err != nil {
			if gitRefMissing(err) {
				continue
			}
			return false, err
		}
		if _, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", branchTip, ref); err == nil {
			return true, nil
		} else {
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != 1 {
				return false, err
			}
		}
	}
	return false, nil
}

func currentTaskBaseRef(ctx context.Context, project store.Project, task store.Task) (string, error) {
	baseRef, err := sandboxTargetRef(ctx, task.WorktreePath, task.BaseRef)
	if err != nil || baseRef != "refs/heads/"+project.DefaultBranch {
		return baseRef, err
	}
	remoteRef := "refs/remotes/origin/" + project.DefaultBranch
	if _, err := gitOutput(ctx, task.WorktreePath, "rev-parse", "--verify", "--quiet", remoteRef+"^{commit}"); err != nil {
		if gitRefMissing(err) {
			return baseRef, nil
		}
		return "", err
	}
	if _, err := gitOutput(ctx, task.WorktreePath, "merge-base", "--is-ancestor", baseRef, remoteRef); err == nil {
		return remoteRef, nil
	} else {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return baseRef, nil
		}
		return "", err
	}
}

func (s *Service) failedTaskEmpty(ctx context.Context, db *store.DB, project store.Project, task store.Task) (bool, error) {
	if task.Type == "research" && task.Declared == "fail" {
		work, err := s.unmergedWork(ctx, project, task)
		return work == "", err
	}
	neverStarted, err := taskNeverStarted(ctx, db, task)
	if err != nil || !neverStarted {
		return false, err
	}
	if task.WorktreePath == "" {
		return false, nil
	}
	work, err := s.unmergedWork(ctx, project, task)
	return work == "", err
}
