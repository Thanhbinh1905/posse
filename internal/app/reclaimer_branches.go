package app

import (
	"context"
	"fmt"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) removeResearchReviewBranch(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) error {
	project.Root = taskRepositoryRoot(project, task)
	if task.Branch == "" {
		return db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, "task-branch")
	}
	ref := "refs/heads/" + task.Branch
	head, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", ref)
	if err != nil {
		if isMissingGitRef(err) {
			return db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, "task-branch")
		}
		return err
	}
	reachable := false
	refs := []string{"refs/remotes/origin/" + taskTargetBranch(project, task)}
	target, targetErr := mergedTaskTargetRef(ctx, project, task)
	if targetErr == nil {
		refs = append(refs, target)
	} else if !isMissingGitRef(targetErr) {
		return targetErr
	}
	for _, candidate := range refs {
		if _, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", head, candidate); err == nil {
			reachable = true
			break
		} else if !isMissingGitRef(err) {
			continue
		}
	}
	if !reachable {
		observation, observationErr := db.LatestPRObservation(ctx, task.ID)
		if observationErr == nil && observation.HeadSHA == head {
			reachable = true
		} else if observationErr != nil && !store.IsNotFound(observationErr) {
			return observationErr
		}
	}
	if !reachable {
		artifactDir, err := ensureDiscardArtifactDirectory(home, project, task)
		if err != nil {
			return err
		}
		base := task.BaseRef
		if base == "" {
			base = taskTargetBranch(project, task)
		}
		if err := captureDiscardTip(ctx, discardTip{repository: project.Name, root: project.Root, sha: head, baseRef: base}, artifactDir, task); err != nil {
			return fmt.Errorf("bundle unreached %s branch tip %s: %w", task.Branch, head, err)
		}
	}
	_, err = gitOutput(ctx, project.Root, "update-ref", "-d", ref, head)
	if err != nil {
		current, readErr := gitOutput(ctx, project.Root, "rev-parse", "--verify", ref)
		if readErr != nil && isMissingGitRef(readErr) {
			return db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, "task-branch")
		}
		if readErr != nil {
			return readErr
		}
		if strings.TrimSpace(current) != head {
			return fmt.Errorf("task branch %s changed during Teardown", task.Branch)
		}
		return err
	}
	return db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, "task-branch")
}
