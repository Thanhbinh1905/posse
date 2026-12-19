package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

// A workspace Task Merges member by member, each through its own Merge Mode, and
// the Task is merged only when every member with commits has Merged. The helpers
// of the single-repository path run on a per-member view of the Project and Task.

type memberMerge struct {
	repo    store.TaskRepo
	target  repoTarget
	project store.Project // the Project seen as this member: its root and default branch
	task    store.Task    // the Task seen in this member: its worktree, gated commit and PR
}

func workspaceMembers(ctx context.Context, db *store.DB, project store.Project, task store.Task) ([]memberMerge, error) {
	repos, err := db.TaskRepos(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	members := make([]memberMerge, 0, len(repos))
	for _, repo := range repos {
		target, err := projectTarget(ctx, db, project, repo.Repo)
		if err != nil {
			return nil, err
		}
		view := project
		view.Root, view.DefaultBranch, view.Kind = target.Root, target.DefaultBranch, store.ProjectKindRepo
		memberTask := task
		memberTask.WorktreePath, memberTask.BaseRef, memberTask.TargetBranch, memberTask.MergeMode = repo.WorktreePath, repo.BaseRef, repo.TargetBranch, repo.MergeMode
		memberTask.GatedSHA, memberTask.PRURL, memberTask.MergedRef = repo.GatedSHA, repo.PRURL, repo.MergedRef
		memberTask.Title = repo.Repo + ": " + task.Title
		target.Root = taskRepositoryRoot(view, memberTask)
		members = append(members, memberMerge{repo: repo, target: target, project: view, task: memberTask})
	}
	return members, nil
}

func memberFailure(repo string, err error) error {
	return fmt.Errorf("%s: %w", repo, err)
}

func releaseProjectPRPollWithRetry(db *store.DB, projectID int64, token string) {
	ctx, cancel := context.WithTimeout(context.Background(), store.PRPollClaimLease)
	err := db.ReleasePRPoll(ctx, projectID, token)
	cancel()
	if store.IsBusy(err) {
		go retryProjectPRPollRelease(db, projectID, token)
	}
}

func retryProjectPRPollRelease(db *store.DB, projectID int64, token string) {
	deadline := time.Now().Add(store.PRPollClaimLease)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), store.PRPollClaimLease)
		err := db.ReleasePRPoll(ctx, projectID, token)
		cancel()
		if err == nil || !store.IsBusy(err) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// An untouched member is only unchanged at settle time. A poll while the
// Worker is still working must not make that state permanent.
func settleUnchangedWorkspaceMembers(ctx context.Context, db *store.DB, members []memberMerge) error {
	for _, member := range members {
		if member.repo.PRURL != "" || (member.repo.State != store.TaskRepoOpen && member.repo.State != store.TaskRepoUnchanged) {
			continue
		}
		commits, err := gitOutput(ctx, member.task.WorktreePath, "rev-list", "--count", member.repo.BaseRef+"..HEAD")
		if err != nil {
			return memberFailure(member.repo.Repo, err)
		}
		state := store.TaskRepoOpen
		if commits == "0" {
			state = store.TaskRepoUnchanged
		}
		if member.repo.State != state {
			member.repo.State = state
			if err := db.UpdateTaskRepo(ctx, member.repo); err != nil {
				return err
			}
		}
	}
	return nil
}

func withRepo(data, repo string) string {
	fields := map[string]any{}
	if err := json.Unmarshal([]byte(data), &fields); err != nil || fields == nil {
		fields = map[string]any{}
	}
	fields["repo"] = repo
	return marshalJSON(fields)
}

// workspaceBranchTips records each member's Task branch tip as repo=sha pairs,
// so a discarded workspace Task stays recoverable by SHA in every member.
func (s *Service) workspaceBranchTips(ctx context.Context, db *store.DB, project store.Project, task store.Task) (string, error) {
	members, err := workspaceMembers(ctx, db, project, task)
	if err != nil {
		return "", err
	}
	tips := []string{}
	for _, member := range members {
		sha, err := gitOutput(ctx, member.target.Root, "rev-parse", "refs/heads/"+task.Branch)
		if err != nil {
			if isMissingGitRef(err) {
				continue
			}
			return "", err
		}
		tips = append(tips, member.repo.Repo+"="+sha)
	}
	return strings.Join(tips, ","), nil
}

// removeWorkspaceBranches deletes the Task branch in each member: after Merge
// only where it is merged into the member's frozen target branch; when discarding,
// exactly the tips recorded with the User's approval.
func (s *Service) removeWorkspaceBranches(ctx context.Context, db *store.DB, project store.Project, task store.Task, discardTips string) (bool, error) {
	members, err := workspaceMembers(ctx, db, project, task)
	if err != nil {
		return false, err
	}
	approved := map[string]string{}
	for _, pair := range strings.Split(discardTips, ",") {
		if name, sha, found := strings.Cut(pair, "="); found {
			approved[name] = sha
		}
	}
	ref := "refs/heads/" + task.Branch
	removed := false
	for _, member := range members {
		repo, target := member.repo, member.target
		sha, revErr := gitOutput(ctx, target.Root, "rev-parse", ref)
		if revErr != nil {
			continue
		}
		if discardTips != "" {
			if approved[repo.Repo] != sha {
				continue
			}
		} else {
			if deletes, err := taskDeletesBranchOnMerge(task, repo.Repo); err != nil {
				return removed, err
			} else if !deletes {
				continue
			}
			memberProject := project
			memberProject.Root, memberProject.DefaultBranch, memberProject.Kind = target.Root, target.DefaultBranch, store.ProjectKindRepo
			memberTask := task
			memberTask.TargetBranch = repo.TargetBranch
			targetRef := "refs/heads/" + taskTargetBranch(memberProject, memberTask)
			if repo.MergeMode != "local" {
				var targetErr error
				targetRef, targetErr = taskTargetRef(ctx, memberProject, memberTask)
				if targetErr != nil {
					continue
				}
			}
			if _, mergeErr := gitOutput(ctx, target.Root, "merge-base", "--is-ancestor", ref, targetRef); mergeErr != nil {
				// Squash and rebase merges need not contain the branch ref. Delete
				// only the exact gated head that the recorded PR delivered.
				if repo.State != store.TaskRepoMerged || repo.MergedRef == "" || repo.GatedSHA != sha {
					continue
				}
			}
		}
		if _, err := gitOutput(ctx, target.Root, "update-ref", "-d", ref, sha); err != nil {
			return removed, memberFailure(repo.Repo, err)
		}
		removed = true
	}
	return removed, nil
}
