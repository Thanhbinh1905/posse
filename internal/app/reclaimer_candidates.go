package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) reclaimTaskCandidates(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) (bool, error) {
	candidates, err := db.ValidationCandidates(ctx, task.ID)
	if err != nil {
		return false, err
	}
	if !project.IsWorkspace() {
		for index := range candidates {
			if candidates[index].Repo == "" {
				candidates[index].Repo = project.Name
			}
		}
	}
	for _, candidate := range candidates {
		if !candidateRefBelongsToTask(task, candidate) {
			return false, fmt.Errorf("candidate %d ref %q is outside Task t%d candidate namespaces", candidate.ID, candidate.RefName, task.Seq)
		}
	}
	candidateRoot, err := taskCandidateRoot(home, project, task)
	if err != nil {
		return false, err
	}
	retainCandidateRoot := false
	roots := map[string]string{}
	missingRepos := map[string]bool{}
	if project.IsWorkspace() {
		repos, err := db.ProjectRepos(ctx, project.ID)
		if err != nil {
			return false, err
		}
		for _, repo := range repos {
			if repo.Status == store.RepoMissing {
				missingRepos[repo.Name] = true
			}
		}
		members, err := availableWorkspaceTargets(ctx, db, project)
		if err != nil {
			return false, err
		}
		for _, member := range members {
			roots[member.Name] = member.Root
		}
	} else {
		roots[project.Name] = project.Root
	}
	targetsByRef := make(map[string]string, len(candidates))
	targetsByRepo := make(map[string]string, len(candidates))
	for _, candidate := range candidates {
		if candidate.RefName != "" {
			targetsByRef[candidate.RefName] = candidate.TargetSHA
		}
		targetsByRepo[candidate.Repo] = candidate.TargetSHA
		root := roots[candidate.Repo]
		if root == "" && missingRepos[candidate.Repo] {
			continue
		}
		if root == "" {
			return false, fmt.Errorf("candidate %d has unknown repository %q", candidate.ID, candidate.Repo)
		}
		if err := reclaimCandidateWorktree(ctx, root, candidateRoot, candidate.WorktreePath); err != nil && !isPermissionError(err) {
			return false, err
		}
		if candidate.RefName != "" {
			if err := reclaimCandidateRef(ctx, db, home, project, task, candidate.Repo, root, candidate.RefName, candidate.TargetSHA); err != nil {
				return false, err
			}
		}
	}
	for repo, root := range roots {
		for _, prefix := range []string{fmt.Sprintf("refs/posse/candidate/t%d", task.Seq), fmt.Sprintf("refs/posse/candidate/archive/t%d", task.Seq)} {
			refs, err := gitOutput(ctx, root, "for-each-ref", "--format=%(refname)", prefix)
			if err != nil {
				return false, err
			}
			for _, ref := range strings.Fields(refs) {
				if ref != prefix && !strings.HasPrefix(ref, prefix+"/") {
					continue
				}
				targetSHA := targetsByRef[ref]
				if targetSHA == "" {
					targetSHA = targetsByRepo[repo]
				}
				if err := reclaimCandidateRef(ctx, db, home, project, task, repo, root, ref, targetSHA); err != nil {
					return false, err
				}
			}
		}
		if err := removeTaskScratchWorktrees(ctx, root, candidateRoot); err != nil {
			if !isPermissionError(err) {
				return false, err
			}
			path := candidateRoot
			if removal, ok := err.(*worktreeRemovalError); ok {
				path = removal.path
			}
			if noticeErr := recordTeardownRetainedPath(ctx, db, project, task, path, err); noticeErr != nil {
				return false, noticeErr
			}
			retainCandidateRoot = true
		} else {
			for _, candidate := range candidates {
				if candidate.Repo != repo {
					continue
				}
				if err := db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, fmt.Sprintf("candidate-worktree:%s:%d", candidate.Repo, candidate.ID)); err != nil {
					return false, err
				}
			}
		}
	}
	return retainCandidateRoot, nil
}

func candidateRefBelongsToTask(task store.Task, candidate store.ValidationCandidate) bool {
	if task.Seq < 1 || candidate.Generation < 1 {
		return false
	}
	privateRef := fmt.Sprintf("refs/posse/candidate/t%d", task.Seq)
	archiveRef := fmt.Sprintf("refs/posse/candidate/archive/t%d/%d", task.Seq, candidate.Generation)
	return candidate.RefName == privateRef || candidate.RefName == archiveRef
}

func taskCandidateRoot(home string, project store.Project, task store.Task) (string, error) {
	scratchPath, err := taskScratchPath(home, project, task)
	if err != nil {
		return "", err
	}
	homeRoot := filepath.Dir(filepath.Dir(filepath.Dir(scratchPath)))
	candidateRoot := filepath.Join(homeRoot, "projects", project.Name, "tasks", taskIDString(task.Seq), "candidates")
	if err := validateDirectoryPath(homeRoot, candidateRoot); err != nil {
		return "", err
	}
	return candidateRoot, nil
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
	if err := validateDirectoryPath(candidateRoot, candidatePath); err != nil {
		if isPermissionError(err) {
			return &worktreeRemovalError{path: candidatePath, err: err}
		}
		return err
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
		return &worktreeRemovalError{path: candidatePath, err: err}
	}
	return nil
}

func candidateOriginTargetRef(ctx context.Context, db *store.DB, project store.Project, task store.Task, repo string) (string, error) {
	branch := taskTargetBranch(project, task)
	if project.IsWorkspace() {
		repos, err := db.TaskRepos(ctx, task.ID)
		if err != nil {
			return "", err
		}
		for _, taskRepo := range repos {
			if taskRepo.Repo == repo && taskRepo.TargetBranch != "" {
				branch = taskRepo.TargetBranch
				break
			}
		}
		if branch == "" {
			targets, err := workspaceSandboxTargets(ctx, db, project)
			if err != nil {
				return "", err
			}
			for _, target := range targets {
				if target.Name == repo {
					branch = target.DefaultBranch
					break
				}
			}
		}
	}
	if branch == "" {
		return "", nil
	}
	return "refs/remotes/origin/" + branch, nil
}

func reclaimCandidateRef(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, repo, root, ref, targetSHA string) error {
	head, err := gitOutput(ctx, root, "rev-parse", "--verify", ref)
	if err != nil {
		if isMissingGitRef(err) {
			return db.RecordReclaimerItemApplied(ctx, project.ID, task.ID, "candidate-ref:"+repo+":"+ref)
		}
		return err
	}
	targetRef, err := candidateOriginTargetRef(ctx, db, project, task, repo)
	if err != nil {
		return err
	}
	reachable := false
	if targetRef != "" {
		if _, err := gitOutput(ctx, root, "merge-base", "--is-ancestor", head, targetRef); err == nil {
			reachable = true
		}
	}
	if !reachable && targetSHA != "" {
		resolved, err := gitOutput(ctx, root, "rev-parse", "--verify", strings.TrimSpace(targetSHA)+"^{commit}")
		if err != nil {
			return fmt.Errorf("resolve candidate TargetSHA %s for %s: %w", targetSHA, ref, err)
		}
		if strings.TrimSpace(resolved) != strings.TrimSpace(targetSHA) {
			return fmt.Errorf("candidate TargetSHA %s resolved to %s", targetSHA, strings.TrimSpace(resolved))
		}
		if _, err := gitOutput(ctx, root, "merge-base", "--is-ancestor", head, strings.TrimSpace(targetSHA)); err == nil {
			reachable = true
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
		if err := captureDiscardTip(ctx, discardTip{repository: repo, root: root, sha: strings.TrimSpace(head), baseRef: strings.TrimSpace(targetSHA)}, artifactDir, task); err != nil {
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
