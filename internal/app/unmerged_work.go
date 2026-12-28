package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

// Anything it cannot prove empty counts as work.
func (s *Service) unmergedWork(ctx context.Context, db *store.DB, project store.Project, task store.Task) (string, error) {
	if task.WorktreePath == "" {
		if neverStarted, err := taskNeverStarted(ctx, db, task); err != nil || neverStarted {
			return "", err
		}
	}
	if project.Kind == store.ProjectKindWorkspace {
		members, err := workspaceMembers(ctx, db, project, task)
		if err != nil || len(members) == 0 {
			return "Task may hold work beyond its base: no members could be checked", nil
		}
		home, err := s.homePath()
		if err != nil {
			return "", err
		}
		targets, err := workspaceSandboxTargets(ctx, db, project)
		if err != nil {
			return "Task may hold work beyond its base: workspace members could not be listed", nil
		}
		reserved := make(map[string]bool, len(targets))
		for _, target := range targets {
			reserved[target.Path] = true
		}
		plan, err := task.AdmittedBrief()
		if err != nil {
			return "Task may hold work beyond its base: workspace plan is unreadable", nil
		}
		if plan != nil && plan.Execution.RootContext != "" && plan.Execution.RootContext != "legacy" {
			if err := validateWorkspaceRootChanges(home, project, task, reserved); err != nil {
				return err.Error(), nil
			}
		} else if work, err := workspaceRootWork(project.Root, task.WorktreePath, reserved); err != nil || work != "" {
			if err != nil {
				return "workspace root cannot be checked", nil
			}
			return work, nil
		}
		for _, member := range members {
			if member.repo.WorktreePath == "" || member.repo.BaseRef == "" || task.Branch == "" {
				return member.repo.Repo + ": member Sandbox or base is unknown", nil
			}
			if task.Type == "research" {
				member.task.BaseRef = member.repo.BaseRef
			} else {
				if member.task.TargetBranch == "" {
					return member.repo.Repo + ": member target branch is unknown", nil
				}
				member.project.DefaultBranch = member.task.TargetBranch
				member.task.BaseRef = member.task.TargetBranch
			}
			work, err := s.unmergedWork(ctx, db, member.project, member.task)
			if err != nil {
				return "", err
			}
			if work != "" {
				return member.repo.Repo + ": " + work, nil
			}
		}
		return "", nil
	}
	if task.Type == "review" || task.Type == "change" && task.PRURL != "" {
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
	branch, err := gitOutput(ctx, task.WorktreePath, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil || branch != task.Branch {
		return "Task is not checked out on its branch", nil
	}
	stashes, err := gitOutput(ctx, task.WorktreePath, "stash", "list", "--format=%gd%x00%gs")
	if err != nil {
		return "", err
	}
	for _, stash := range strings.Split(stashes, "\n") {
		_, subject, ok := strings.Cut(stash, "\x00")
		if ok && (strings.HasPrefix(subject, "WIP on "+task.Branch+":") || strings.HasPrefix(subject, "On "+task.Branch+":")) {
			return "Task branch has a stash", nil
		}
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

func workspaceRootWork(source, sandbox string, members map[string]bool) (string, error) {
	before, err := workspaceRootFileStates(source, members)
	if err != nil {
		return "", err
	}
	after, err := workspaceRootFileStates(sandbox, members)
	if err != nil {
		return "", err
	}
	for path, state := range before {
		if after[path] != state {
			return "workspace root holds work in " + path, nil
		}
	}
	for path := range after {
		if _, ok := before[path]; !ok {
			return "workspace root holds work in " + path, nil
		}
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

func (s *Service) failedTaskEmpty(ctx context.Context, db *store.DB, project store.Project, task store.Task) (bool, string, error) {
	if task.Declared != "fail" {
		neverStarted, err := taskNeverStarted(ctx, db, task)
		if err != nil || !neverStarted || task.WorktreePath == "" {
			return false, "", err
		}
	}
	work, err := s.unmergedWork(ctx, db, project, task)
	return work == "", work, err
}
