package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

// deleteMergedRemoteBranch removes from origin the Task branch and the head
// branch of its merged PR, which differs under Greenhouse delivery. Each delete
// is leased to a tip that is the merged head or part of it. kept says why each
// branch stays or why cleanup did not finish.
func deleteMergedRemoteBranch(ctx context.Context, project store.Project, task store.Task, repo string, cfg config.Config, headSHA string) (removed bool, kept []string) {
	if task.Branch == "" || task.PRURL == "" || headSHA == "" {
		return false, nil
	}
	fail := func(err error) (bool, []string) {
		return false, []string{"cleanup of the branches of " + task.PRURL + " did not finish: " + err.Error()}
	}
	forge, err := forgeForRepository(ctx, project.Root, cfg, repo)
	if err != nil {
		return fail(fmt.Errorf("resolve forge: %w", err))
	}
	state, head, prBranch, err := readRemotePRHead(ctx, forge, task.PRURL)
	if err != nil {
		return fail(fmt.Errorf("read the pull request: %w", err))
	}
	heads, err := gitOutput(ctx, project.Root, "ls-remote", "--heads", "origin", "refs/heads/"+prBranch, "refs/heads/"+task.Branch)
	if err != nil {
		return fail(err)
	}
	if heads == "" {
		return false, nil
	}
	if state != "MERGED" || head != headSHA {
		return fail(fmt.Errorf("the pull request is %s at %s, not merged at %s", state, head, headSHA))
	}
	remoteHead, err := gitOutput(ctx, project.Root, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return fail(err)
	}
	symref, _, _ := strings.Cut(remoteHead, "\t")
	defaultBranch, defaultKnown := strings.CutPrefix(symref, "ref: refs/heads/")
	if !defaultKnown {
		return fail(fmt.Errorf("origin HEAD does not name a default branch: %q", remoteHead))
	}
	for _, line := range strings.Split(heads, "\n") {
		tip, ref, _ := strings.Cut(line, "\t")
		name := strings.TrimPrefix(ref, "refs/heads/")
		if name != prBranch && name != task.Branch || name == defaultBranch || name == project.DefaultBranch || name == taskTargetBranch(project, task) {
			continue
		}
		if tip != headSHA {
			// The merged head can hold commits this checkout never had.
			if _, err := gitOutput(ctx, project.Root, "fetch", "--no-tags", "--no-write-fetch-head", "origin", headSHA); err != nil {
				kept = append(kept, name+": fetch merged head: "+err.Error())
				continue
			}
			if _, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", tip, headSHA); err != nil {
				kept = append(kept, fmt.Sprintf("%s: tip %s is not part of merged head %s", name, tip, headSHA))
				continue
			}
		}
		if _, err := gitOutput(ctx, project.Root, "push", "--force-with-lease="+ref+":"+tip, "origin", ":"+ref); err != nil {
			kept = append(kept, name+": "+err.Error())
			continue
		}
		removed = true
	}
	return removed, kept
}

// cleanUpMergedRemoteBranch applies the repository's delete_branch_on_merge.
func cleanUpMergedRemoteBranch(ctx context.Context, project store.Project, task store.Task, repo string, cfg config.Config, headSHA string) (bool, []string) {
	if !cfg.MemberDeleteBranchOnMerge(repo) {
		return false, nil
	}
	return deleteMergedRemoteBranch(ctx, project, task, repo, cfg, headSHA)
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
