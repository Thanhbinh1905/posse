package app

import (
	"context"
	"os"
	"path/filepath"

	"github.com/thanhbinh1905/posse/internal/store"
)

// checkClosedWork refuses to close a merged Task whose Sandbox holds work that
// neither the merge nor the kept Task branch holds: dirty or untracked files,
// or commits off the Task branch.
func (s *Service) checkClosedWork(ctx context.Context, db *store.DB, project store.Project, task store.Task) error {
	if project.Kind == store.ProjectKindRepo {
		if !deliveredByPullRequest(task.MergeMode) {
			return nil
		}
		return closedWorkLanded(ctx, db, project, task, task.PRURL, "")
	}
	members, err := workspaceMembers(ctx, db, project, task)
	if err != nil {
		return err
	}
	requested := map[string]bool{}
	for _, member := range members {
		requested[member.repo.Repo] = true
		prURL := ""
		if member.repo.State == store.TaskRepoMerged {
			prURL = member.repo.PRURL
		}
		if err := closedWorkLanded(ctx, db, member.project, member.task, prURL, member.repo.Repo); err != nil {
			return err
		}
	}
	targets, err := workspaceSandboxTargets(ctx, db, project)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if requested[target.Name] {
			continue
		}
		memberTask := task
		memberTask.WorktreePath = filepath.Join(task.WorktreePath, target.Path)
		if _, err := os.Stat(filepath.Join(memberTask.WorktreePath, ".git")); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return err
		}
		memberProject := project
		memberProject.Root, memberProject.DefaultBranch = target.Root, target.DefaultBranch
		if err := closedWorkLanded(ctx, db, memberProject, memberTask, "", target.Name); err != nil {
			return err
		}
	}
	return nil
}

func closedWorkLanded(ctx context.Context, db *store.DB, project store.Project, task store.Task, prURL, member string) error {
	path := task.WorktreePath
	if path == "" {
		return nil
	}
	// An interrupted teardown leaves members it already removed: no work is left there.
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	if prURL != "" {
		var observation store.PRObservation
		var err error
		if member == "" {
			observation, err = db.LatestPRObservation(ctx, task.ID)
		} else {
			observation, err = db.LatestMemberPRObservation(ctx, task.ID, member)
		}
		if err != nil && !store.IsNotFound(err) {
			return err
		}
		if err == nil {
			candidate := task
			candidate.MergedRef = observation.MergeCommit
			if safe, err := safeMergedPRWorktree(ctx, db, project, candidate, observation); err != nil || safe {
				return err
			}
		}
	}
	status, err := gitStatusOutput(ctx, path, "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	keepers := []string{}
	if task.Branch != "" {
		keepers = append(keepers, "refs/heads/"+task.Branch)
	}
	targetRef, targetErr := mergedTaskTargetRef(ctx, project, task)
	if targetErr == nil {
		keepers = append(keepers, targetRef)
	}
	for _, ref := range keepers {
		if status != "" {
			break
		}
		if _, err := gitOutput(ctx, path, "merge-base", "--is-ancestor", "HEAD", ref); err == nil {
			return nil
		}
	}
	if _, err := gitOutput(ctx, path, "add", "-A"); err != nil {
		return err
	}
	tree, err := gitOutput(ctx, path, "write-tree")
	if err != nil {
		return err
	}
	for _, base := range []string{task.MergedRef, targetRef} {
		if base == "" {
			continue
		}
		if baseTree, err := gitOutput(ctx, path, "rev-parse", "--verify", base+"^{tree}"); err == nil && baseTree == tree {
			return nil
		}
	}
	if member != "" {
		path = member
	}
	return leftoverWork("unmerged work remains in " + path)
}

type leftoverWork string

func (w leftoverWork) Error() string { return string(w) + " and requires an approved discard" }
