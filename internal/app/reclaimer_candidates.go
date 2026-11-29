package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) reclaimTaskCandidates(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) error {
	candidates, err := db.ValidationCandidates(ctx, task.ID)
	if err != nil {
		return err
	}
	scratchPath, err := taskScratchPath(home, project, task)
	if err != nil {
		return err
	}
	homeRoot := filepath.Dir(filepath.Dir(filepath.Dir(scratchPath)))
	candidateRoot := filepath.Join(homeRoot, "projects", project.Name, "tasks", taskIDString(task.Seq), "candidates")
	roots := map[string]string{}
	if project.IsWorkspace() {
		members, err := workspaceSandboxTargets(ctx, db, project)
		if err != nil {
			return err
		}
		for _, member := range members {
			roots[member.Name] = member.Root
		}
	} else {
		roots[project.Name] = project.Root
	}
	for _, candidate := range candidates {
		root := roots[candidate.Repo]
		if root == "" {
			return fmt.Errorf("candidate %d has unknown repository %q", candidate.ID, candidate.Repo)
		}
		if err := reclaimCandidateWorktree(ctx, root, candidateRoot, candidate.WorktreePath); err != nil {
			return err
		}
		if err := db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, fmt.Sprintf("candidate-worktree:%s:%d", candidate.Repo, candidate.ID)); err != nil {
			return err
		}
		if candidate.RefName != "" {
			if err := reclaimCandidateRef(ctx, db, home, project, task, candidate.Repo, root, candidate.RefName); err != nil {
				return err
			}
		}
	}
	for repo, root := range roots {
		for _, prefix := range []string{fmt.Sprintf("refs/posse/candidate/t%d", task.Seq), fmt.Sprintf("refs/posse/candidate/archive/t%d", task.Seq)} {
			refs, err := gitOutput(ctx, root, "for-each-ref", "--format=%(refname)", prefix)
			if err != nil {
				return err
			}
			for _, ref := range strings.Fields(refs) {
				if ref != prefix && !strings.HasPrefix(ref, prefix+"/") {
					continue
				}
				if err := reclaimCandidateRef(ctx, db, home, project, task, repo, root, ref); err != nil {
					return err
				}
			}
		}
		if err := removeTaskScratchWorktrees(ctx, root, candidateRoot); err != nil {
			return err
		}
	}
	return nil
}

func reclaimCandidateWorktree(ctx context.Context, root, candidateRoot, candidatePath string) error {
	if candidatePath == "" {
		return nil
	}
	candidatePath, err := filepath.Abs(candidatePath)
	if err != nil {
		return err
	}
	candidateRoot, err = filepath.Abs(candidateRoot)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(candidateRoot, candidatePath)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || filepath.IsAbs(relative) {
		return fmt.Errorf("refuse to remove candidate worktree outside validated candidate root: %s", candidatePath)
	}
	if info, err := os.Lstat(candidatePath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("refuse to remove candidate worktree symlink %s", candidatePath)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	registered, err := gitWorktreeRegistered(ctx, root, candidatePath)
	if err != nil || !registered {
		return err
	}
	if _, err := gitOutput(ctx, root, "worktree", "remove", "--force", candidatePath); err != nil {
		if _, statErr := os.Lstat(candidatePath); os.IsNotExist(statErr) {
			return fmt.Errorf("remove candidate worktree registration %s: %w", candidatePath, err)
		}
		return fmt.Errorf("remove candidate worktree %s: %w", candidatePath, err)
	}
	return nil
}

func reclaimCandidateRef(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, repo, root, ref string) error {
	head, err := gitOutput(ctx, root, "rev-parse", "--verify", ref)
	if err != nil {
		if isMissingGitRef(err) {
			return db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, "candidate-ref:"+repo+":"+ref)
		}
		return err
	}
	base := task.BaseRef
	if base == "" {
		base = taskTargetBranch(project, task)
	}
	reachable := false
	for _, target := range []string{"refs/remotes/origin/" + base, base} {
		if _, err := gitOutput(ctx, root, "merge-base", "--is-ancestor", head, target); err == nil {
			reachable = true
			break
		}
	}
	if !reachable {
		observation, observationErr := db.LatestPRObservation(ctx, task.ID)
		if observationErr == nil && observation.HeadSHA == strings.TrimSpace(head) {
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
		if err := captureDiscardTip(ctx, discardTip{repository: repo, root: root, sha: strings.TrimSpace(head), baseRef: base}, artifactDir, task); err != nil {
			return fmt.Errorf("bundle unreached candidate ref %s at %s: %w", ref, strings.TrimSpace(head), err)
		}
	}
	if _, err := gitOutput(ctx, root, "update-ref", "-d", ref, strings.TrimSpace(head)); err != nil {
		return fmt.Errorf("delete candidate ref %s: %w", ref, err)
	}
	if err := db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, "candidate-ref:"+repo+":"+ref); err != nil {
		return err
	}
	return nil
}
