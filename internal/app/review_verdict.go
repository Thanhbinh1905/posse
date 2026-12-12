package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

// shipCandidateTargets resolves the commits a Change Task currently offers for
// merging: its branch tip in the Project repository, or in each changed Member
// of a workspace.
func changeCandidateTargets(ctx context.Context, db *store.DB, project store.Project, change store.Task) ([]store.ReviewTarget, error) {
	if change.Branch == "" {
		return nil, fmt.Errorf("task %s has no branch", taskIDString(change.Seq))
	}
	ref := "refs/heads/" + change.Branch
	if !project.IsWorkspace() {
		sha, err := gitOutput(ctx, taskRepositoryRoot(project, change), "rev-parse", "--verify", ref+"^{commit}")
		if err != nil {
			return nil, err
		}
		return []store.ReviewTarget{{Repository: project.Name, Commit: sha}}, nil
	}
	members, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	paths := map[string]string{}
	for _, member := range members {
		paths[member.Name] = filepath.Join(project.Root, member.Path)
	}
	repos, err := db.TaskRepos(ctx, change.ID)
	if err != nil {
		return nil, err
	}
	var targets []store.ReviewTarget
	for _, repo := range repos {
		if repo.State == store.TaskRepoUnchanged {
			continue
		}
		root, found := paths[repo.Repo]
		if !found {
			return nil, fmt.Errorf("member %s of task %s is not in the workspace", repo.Repo, taskIDString(change.Seq))
		}
		sha, err := gitOutput(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
		if err != nil {
			return nil, err
		}
		targets = append(targets, store.ReviewTarget{Repository: repo.Repo, Commit: sha})
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("task %s has no changed repository", taskIDString(change.Seq))
	}
	return targets, nil
}

// reviewableChange refuses a Change Task that has not completed. Only a completed
// candidate has a revision that can be pinned.
func reviewableChange(change store.Task) error {
	if change.State != store.StateDone && change.State != store.StateMerging {
		return axi.Failure("review_target_incomplete", fmt.Sprintf("Change Task %s is %s; a Review Task targets a completed Change revision", taskIDString(change.Seq), change.State), false, "Wait until the Change Task is done, then dispatch the Review")
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:]), nil
}

// verifyReviewerSawTargets checks that the Reviewer's own checkout contains
// every bound commit, so a verdict cannot be recorded for a revision the
// Reviewer's worktree never held.
func verifyReviewerSawTargets(ctx context.Context, db *store.DB, project store.Project, review store.Task, targets []store.ReviewTarget) error {
	roots := map[string]string{project.Name: review.WorktreePath}
	if project.IsWorkspace() {
		repos, err := db.TaskRepos(ctx, review.ID)
		if err != nil {
			return err
		}
		roots = map[string]string{}
		for _, repo := range repos {
			roots[repo.Repo] = repo.WorktreePath
		}
	}
	for _, target := range targets {
		root := roots[target.Repository]
		if root == "" {
			return fmt.Errorf("the Review worktree has no checkout of %s", target.Repository)
		}
		if _, err := gitOutput(ctx, root, "merge-base", "--is-ancestor", target.Commit, "HEAD"); err != nil {
			return fmt.Errorf("the Review worktree does not contain the bound commit %s of %s", shortSHA(target.Commit), target.Repository)
		}
	}
	return nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// requireNoChangesRequested blocks Merge while the newest decisive Review
// verdict of the Change requests changes, until a later Review passes.
func requireNoChangesRequested(ctx context.Context, db *store.DB, task store.Task) error {
	verdicts, err := db.ReviewVerdictsFor(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, verdict := range verdicts {
		if verdict.Verdict == store.ReviewChangesRequested {
			return axi.Failure("review_changes_requested", "the latest Review verdict requested changes; Merge needs a later pass", false, "Fix the Change, then start a new Review with `review_of`")
		}
		if verdict.Verdict == store.ReviewPass {
			break
		}
	}
	return nil
}

func reviewVerdictView(verdict store.ReviewVerdict, current bool) map[string]any {
	targets := make([]string, 0, len(verdict.Targets))
	for _, target := range verdict.Targets {
		targets = append(targets, target.Repository+"@"+target.Commit)
	}
	return map[string]any{
		"verdict": verdict.Verdict, "current": current, "targets": strings.Join(targets, ","), "report_sha256": verdict.ReportSHA256,
		"reviewer_launch": verdict.Reviewer.LaunchNumber, "reviewer_profile": verdict.Reviewer.Profile, "reviewer_model": verdict.Reviewer.ConfiguredModel,
	}
}
