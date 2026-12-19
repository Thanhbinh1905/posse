package app

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

type publishDescription struct {
	summary, verification, proof, risk string
}

func remoteBranchHead(ctx context.Context, root, ref string) (string, error) {
	output, err := gitOutput(ctx, root, "ls-remote", "--heads", "origin", ref)
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if len(fields) != 2 {
			return "", fmt.Errorf("unexpected git ls-remote output %q", line)
		}
		if fields[1] == ref {
			return fields[0], nil
		}
	}
	return "", nil
}

// publish is the only supported direct delivery path for a normal PR-mode Worker.
// It never accepts a branch, remote, refspec, or merge option from the caller.
func (s *Service) publish(out *axi.Context, args []string) (returnErr error) {
	parsed, err := parseArgs("publish", args, map[string]flagSpec{"repo": {}, "verify": {repeatable: true}, "proof": {repeatable: true}, "risk": {repeatable: true}, "summary-file": {}, "verify-file": {repeatable: true}, "proof-file": {repeatable: true}, "risk-file": {repeatable: true}, "rewrite": {boolean: true}, "user-approved": {}})
	if err != nil {
		return err
	}
	rewrite, rewriteQuote := parsed.Bool("rewrite"), parsed.Flags["user-approved"]
	if rewrite != (strings.TrimSpace(rewriteQuote) != "") {
		return axi.Usage("publish --rewrite requires --user-approved \"<User's words>\", and --user-approved requires --rewrite")
	}
	if err := loadPublishProse(&parsed); err != nil {
		return axi.Failure("prose_input_failed", err.Error(), false)
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if !s.workerCaller(out.Context, home) {
		return axi.Failure("worker_only", "publish must run from a Worker", false)
	}
	task, err := s.workerTask(out.Context, db)
	if err != nil {
		return axi.Failure("worker_task_unknown", "cannot find the Worker's Task", false)
	}
	project, err := db.ProjectByID(out.Context, task.ProjectID)
	if err != nil {
		return err
	}
	if project.IsDirectory() {
		return executionUnavailable(project)
	}
	cfg, err := s.prepareTaskProject(out.Context, db, project, task.ID)
	if err != nil {
		return err
	}
	repoFilter := parsed.Flags["repo"]
	cwd, err := currentDir()
	if err != nil || task.WorktreePath == "" || !pathInside(cwd, task.WorktreePath) {
		return axi.Usage("publish must run inside this Worker's Task Sandbox")
	}
	var member *memberMerge
	if project.IsWorkspace() {
		if rewrite {
			return axi.Usage("--rewrite supports single-repository Tasks only")
		}
		members, err := workspaceMembers(out.Context, db, project, task)
		if err != nil {
			return err
		}
		for i := range members {
			if members[i].repo.Repo == repoFilter {
				member = &members[i]
				break
			}
		}
		if member == nil || member.repo.MergeMode != "pr" {
			return axi.Usage("publish requires --repo <PR member>")
		}
		project, task = member.project, member.task
	} else if repoFilter != "" || task.MergeMode != "pr" || task.Branch == "" {
		return axi.Usage("publish requires a PR-mode Task branch")
	}
	ref := "refs/heads/" + task.Branch
	sha, err := gitOutput(out.Context, task.WorktreePath, "rev-parse", "--verify", ref)
	if err != nil {
		return axi.Failure("git_failed", "git rev-parse "+ref, true, err.Error())
	}
	forge, err := forgeForRepository(out.Context, project.Root, cfg, repoFilter)
	if err != nil {
		return err
	}
	intent, err := s.startTaskAction(out.Context, db, project.ID, task.ID, "publish")
	if err != nil {
		return axi.Failure("intent_active", "Task already has an unfinished command", true, err.Error())
	}
	defer func() {
		if err := db.FinishAction(out.Context, intent.ID, intent.ProcessID); returnErr == nil && err != nil {
			returnErr = err
		}
	}()
	var pushOptions []string
	if rewrite {
		previousRemoteHead, err := remoteBranchHead(out.Context, task.WorktreePath, ref)
		if err != nil {
			return axi.Failure("git_failed", "git ls-remote origin "+ref, true, err.Error())
		}
		if _, err := gitOutput(out.Context, task.WorktreePath, "merge-base", "--is-ancestor", previousRemoteHead, sha); err == nil {
			return axi.Failure("rewrite_not_needed", "publishing this head rewrites no published history", false, "Run `posse publish` without --rewrite")
		}
		published, err := db.WasVerifiedTaskHead(out.Context, task.ID, previousRemoteHead)
		if err != nil {
			return err
		}
		if !published {
			return axi.Failure("publish_rewrite_refused", "the Task branch on origin is not the head Posse last published for this Task", false, "Ask the Lead to resolve the unknown commits on origin before rewriting")
		}
		pushOptions = append(pushOptions, "--force-with-lease="+ref+":"+previousRemoteHead)
		if err := recordBranchRewrite(out.Context, db, project, task, repoFilter, previousRemoteHead, sha, rewriteQuote); err != nil {
			return err
		}
	}
	if err := pushWithCredentialRetry(out.Context, task.WorktreePath, sha+":"+ref, pushOptions...); err != nil {
		return axi.Failure("git_failed", "git push origin "+sha+":"+ref, true, pushFailureHelp(out.Context, task.WorktreePath, err)...)
	}
	description := publishDescription{
		summary:      cmp.Or(strings.TrimSpace(strings.Join(parsed.Positionals, " ")), task.Title),
		verification: strings.Join(parsed.Repeated["verify"], "\n"),
		proof:        strings.Join(parsed.Repeated["proof"], "\n\n"),
		risk:         strings.Join(parsed.Repeated["risk"], "\n\n"),
	}
	prURL, _, err := s.findOrCreatePullRequest(out.Context, db, project, task, intent, forge, repoFilter, description)
	if err != nil {
		return err
	}
	if member == nil {
		if err := db.RecordVerifiedPRHead(out.Context, task.ID, prURL, sha); err != nil {
			return err
		}
		if err := createPROpenedNotice(out.Context, db, project, task, prURL, sha, task.Title+": pull request opened"); err != nil {
			return err
		}
	}
	help := "Run `posse signal done \"<summary>\" --pr " + prURL + "`"
	result := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "pr_url", Value: prURL}}
	if member != nil {
		member.repo.PRURL = prURL
		if err := db.UpdateTaskRepo(out.Context, member.repo); err != nil {
			return err
		}
		help = "Publish every changed PR member, then run `posse signal done \"<summary>\"`"
		result = append(result, axi.Field{Key: "repo", Value: member.repo.Repo})
	}
	if checklist, err := taskSkillChecklist(out.Context, db, home, project, task, "publish"); err != nil {
		return err
	} else {
		result = append(result, checklist...)
	}
	return out.Print(append(result, axi.Field{Key: "help", Value: []any{help}}))
}

// Check the remote branch as well as the forge's source repository, branch,
// target, URL, state and head. A matching commit from a fork is not sufficient.
func validateWorkerPullRequest(ctx context.Context, project store.Project, task store.Task, forge repositoryForge, prURL, sha string) error {
	return validateWorkerPullRequestWithRemote(ctx, project, task, forge, prURL, sha, true)
}

func validateWorkerPullRequestWithRemote(ctx context.Context, project store.Project, task store.Task, forge repositoryForge, prURL, sha string, checkRemote bool) error {
	number, err := forgeReference(prURL, forge)
	if err != nil {
		return axi.Failure("pr_url_invalid", "pull request is not in the Project repository", false, err.Error())
	}
	if task.Branch == "" || task.WorktreePath == "" {
		return axi.Failure("pr_branch_mismatch", "Task has no own branch", false)
	}
	// Greenhouse pushes its own candidate branch and opens the PR from it.
	greenhouse := task.MergeMode == "greenhouse"
	if forge.Kind == "gitlab" {
		mr, err := gitlabMR(ctx, forge, number)
		if err != nil {
			return axi.Failure("pr_view_failed", "could not verify the merge request", true, err.Error())
		}
		if mr.WebURL != prURL || (mr.State != "opened" && mr.State != "merged") || mr.SHA != sha || mr.SourceBranch != task.Branch && !greenhouse || mr.TargetBranch != taskTargetBranch(project, task) || mr.SourceProjectID == 0 || mr.SourceProjectID != mr.TargetProjectID {
			return axi.Failure("pr_head_mismatch", "merge request does not target this Project from its Task branch and commit", false)
		}
		if !checkRemote || greenhouse {
			return nil
		}
		return validateWorkerRemoteBranch(ctx, project, task, sha, mr.State == "merged")
	}
	output, err := commandOutputArgs(ctx, project.Root, "gh", "pr", "view", prURL, "--json", "url,state,headRefOid,headRefName,baseRefName,headRepository")
	if err != nil {
		return axi.Failure("pr_view_failed", "could not verify the pull request", true, strings.TrimSpace(output))
	}
	var pull struct {
		URL            string `json:"url"`
		State          string `json:"state"`
		HeadRefOID     string `json:"headRefOid"`
		HeadRefName    string `json:"headRefName"`
		BaseRefName    string `json:"baseRefName"`
		HeadRepository struct {
			NameWithOwner string `json:"nameWithOwner"`
		} `json:"headRepository"`
	}
	if err := json.Unmarshal([]byte(output), &pull); err != nil {
		return axi.Failure("pr_view_failed", "gh returned invalid pull request data", true, err.Error())
	}
	if pull.URL != prURL || (pull.State != "OPEN" && pull.State != "MERGED") || pull.HeadRefOID != sha || pull.HeadRefName != task.Branch && !greenhouse || pull.BaseRefName != taskTargetBranch(project, task) || !strings.EqualFold(pull.HeadRepository.NameWithOwner, forge.Path) {
		return axi.Failure("pr_head_mismatch", fmt.Sprintf("pull request does not target %s from its Task branch and commit", forge.Path), false)
	}
	if !checkRemote || greenhouse {
		return nil
	}
	return validateWorkerRemoteBranch(ctx, project, task, sha, pull.State == "MERGED")
}

func validateWorkerRemoteBranch(ctx context.Context, project store.Project, task store.Task, sha string, allowDeleted bool) error {
	ref := "refs/heads/" + task.Branch
	root := task.WorktreePath
	if _, err := os.Stat(root); err != nil {
		root = taskRepositoryRoot(project, task) // Release removed the checkout.
	}
	remote, err := gitOutput(ctx, root, "ls-remote", "origin", ref)
	if err != nil {
		return axi.Failure("pr_head_unavailable", "could not verify the pushed Task branch", true, err.Error())
	}
	if remote == sha+"\t"+ref || (allowDeleted && remote == "") {
		return nil
	}
	return axi.Failure("pr_head_mismatch", "origin Task branch differs from the local Task commit", false)
}

// pushCredentialRetries covers a credential helper that transiently returns no
// credentials, which git reports as a missing HTTPS username.
var pushCredentialRetries = 2

var pushCredentialRetryDelay = 500 * time.Millisecond

func isCredentialPromptFailure(err error) bool {
	message := err.Error()
	return strings.Contains(message, "could not read Username") || strings.Contains(message, "could not read Password")
}

func pushWithCredentialRetry(ctx context.Context, worktree, refspec string, options ...string) error {
	args := append(append([]string{"push"}, options...), "origin", refspec)
	var err error
	for attempt := 0; attempt <= pushCredentialRetries; attempt++ {
		if _, err = gitOutput(ctx, worktree, args...); err == nil || !isCredentialPromptFailure(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pushCredentialRetryDelay):
		}
	}
	return err
}

// pushFailureHelp names the credential helper when git could not get HTTPS credentials.
func pushFailureHelp(ctx context.Context, worktree string, pushErr error) []string {
	help := []string{pushErr.Error()}
	if !isCredentialPromptFailure(pushErr) {
		return help
	}
	helper, err := gitOutput(ctx, worktree, "config", "--get-urlmatch", "credential.helper", "https://github.com")
	if err != nil || helper == "" {
		return append(help, "git has no credential helper for https://github.com; configure one such as `gh auth setup-git`")
	}
	return append(help, fmt.Sprintf("git credential helper %q returned no credentials; run `gh auth status` and `printf 'protocol=https\\nhost=github.com\\n\\n' | git credential fill` in this pane, then retry `posse publish`", helper))
}
