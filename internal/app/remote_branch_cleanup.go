package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

// deleteMergedRemoteBranch removes only the recorded Task head, after a fresh
// forge read and an atomic Git lease check against the recorded merged head.
// It returns an error with the cause when a read or the push fails, and false
// with no error when the branch must stay or is already gone.
func deleteMergedRemoteBranch(ctx context.Context, project store.Project, task store.Task, cfg config.Config, headSHA string) (bool, error) {
	if task.Branch == "" || task.PRURL == "" || headSHA == "" || task.Branch == project.DefaultBranch || task.Branch == taskTargetBranch(project, task) {
		return false, nil
	}
	forge, err := forgeForRepository(ctx, project.Root, cfg, "")
	if err != nil {
		return false, fmt.Errorf("resolve forge: %w", err)
	}
	merged, err := remotePRMergedAt(ctx, forge, task, headSHA)
	if err != nil || !merged {
		return false, err
	}
	ref := "refs/heads/" + task.Branch
	remoteHead, err := gitOutput(ctx, project.Root, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return false, err
	}
	defaultKnown := false
	for _, line := range strings.Split(remoteHead, "\n") {
		if strings.HasPrefix(line, "ref: refs/heads/") {
			defaultKnown = true
			if strings.TrimPrefix(strings.SplitN(line, "\t", 2)[0], "ref: ") == ref {
				return false, nil
			}
		}
	}
	if !defaultKnown {
		return false, fmt.Errorf("origin HEAD does not name a default branch: %q", remoteHead)
	}
	if atHead, err := remoteBranchAt(ctx, project.Root, ref, headSHA); err != nil || !atHead {
		return false, err
	}
	// Re-read immediately before deletion. The push lease also preserves a
	// concurrent branch advance between this read and the delete request.
	if merged, err := remotePRMergedAt(ctx, forge, task, headSHA); err != nil || !merged {
		return false, err
	}
	if atHead, err := remoteBranchAt(ctx, project.Root, ref, headSHA); err != nil || !atHead {
		return false, err
	}
	if _, err := gitOutput(ctx, project.Root, "push", "--force-with-lease="+ref+":"+headSHA, "origin", ":"+ref); err != nil {
		return false, err
	}
	return true, nil
}

// taskDeletesBranchOnMerge reports the Task's frozen delete_branch_on_merge
// for a workspace Member, or for the Task when repo is empty.
func taskDeletesBranchOnMerge(task store.Task, repo string) (bool, error) {
	plan, err := task.AdmittedPlan()
	if err != nil {
		return false, admittedPlanFailure(err)
	}
	return plan.DeletesBranchOnMerge(repo), nil
}

func remotePRMergedAt(ctx context.Context, forge repositoryForge, task store.Task, headSHA string) (bool, error) {
	state, head, branch, err := readRemotePRHead(ctx, forge, task.PRURL)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", task.PRURL, err)
	}
	return state == "MERGED" && head == headSHA && branch == task.Branch, nil
}

func remoteBranchAt(ctx context.Context, root, ref, headSHA string) (bool, error) {
	remote, err := gitOutput(ctx, root, "ls-remote", "--heads", "origin", ref)
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(remote) == headSHA+"\t"+ref, nil
}

// cleanUpMergedRemoteBranch deletes a merged Task branch from origin and
// returns the cause of a failed deletion.
func cleanUpMergedRemoteBranch(ctx context.Context, project store.Project, task store.Task, repo string, cfg config.Config, headSHA string) (bool, string, error) {
	if deletes, err := taskDeletesBranchOnMerge(task, repo); err != nil || !deletes {
		return false, "", err
	}
	removed, cause := deleteMergedRemoteBranch(ctx, project, task, cfg, headSHA)
	if cause != nil {
		return false, cause.Error(), nil
	}
	return removed, "", nil
}

func readRemotePRHead(ctx context.Context, forge repositoryForge, prURL string) (state, head, branch string, err error) {
	number, err := forgeReference(prURL, forge)
	if err != nil {
		return "", "", "", err
	}
	if forge.Kind == "gitlab" {
		mr, readErr := gitlabMR(ctx, forge, number)
		if readErr != nil {
			return "", "", "", readErr
		}
		state = strings.ToUpper(mr.State)
		if state == "OPENED" {
			state = "OPEN"
		}
		if mr.WebURL != prURL || mr.SourceProjectID == 0 || mr.SourceProjectID != mr.TargetProjectID {
			return "", "", "", fmt.Errorf("forge pull request source does not match its target repository")
		}
		return state, mr.SHA, mr.SourceBranch, nil
	}
	output, err := commandStdoutArgs(ctx, forge.Root, "gh", "pr", "view", prURL, "--json", "url,state,headRefOid,headRefName,headRepository,headRepositoryOwner")
	if err != nil {
		return "", "", "", err
	}
	var result struct {
		URL            string `json:"url"`
		State          string `json:"state"`
		Head           string `json:"headRefOid"`
		Branch         string `json:"headRefName"`
		HeadRepository struct {
			Name          string `json:"name"`
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"headRepository"`
		HeadRepositoryOwner struct {
			Login string `json:"login"`
		} `json:"headRepositoryOwner"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		return "", "", "", err
	}
	// Older gh releases, such as 2.46, omit headRepository.nameWithOwner.
	repository := result.HeadRepository.NameWithOwner
	if repository == "" && result.HeadRepositoryOwner.Login != "" && result.HeadRepository.Name != "" {
		repository = result.HeadRepositoryOwner.Login + "/" + result.HeadRepository.Name
	}
	if result.URL != prURL || !strings.EqualFold(repository, forge.Path) {
		return "", "", "", fmt.Errorf("forge returned a different pull request or source repository")
	}
	return strings.ToUpper(result.State), result.Head, result.Branch, nil
}
