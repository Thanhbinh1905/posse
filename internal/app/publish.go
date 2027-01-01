package app

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

type publishDescription struct {
	summary, verification, proof, risk string
}

func remoteBranchHead(ctx context.Context, root, remote, ref string) (string, error) {
	output, err := gitOutput(ctx, root, "ls-remote", "--heads", remote, ref)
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
		return cli.Fail("usage", err.Error())
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if !s.workerCaller(out.Context, home) {
		return cli.Fail("not_in_task", "publish must run from a Worker")
	}
	task, err := s.workerTask(out.Context, db)
	if err != nil {
		return cli.Fail("not_in_task", "cannot find the Worker's Task")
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
	if project.Kind == store.ProjectKindWorkspace {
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
		return cli.Fail("git_failed", "git rev-parse "+ref+": "+err.Error()).WithRetry(true)
	}
	if err := refuseAgentAttribution(out.Context, task.WorktreePath, sha, task); err != nil {
		return err
	}
	forge, err := forgeForRepository(out.Context, project.Root, cfg, repoFilter)
	if err != nil {
		return err
	}
	intent, err := s.startTaskAction(out.Context, db, project.ID, task.ID, "publish")
	if err != nil {
		return actionStartFailure(err)
	}
	defer func() {
		if err := db.FinishAction(out.Context, intent.ID, intent.ProcessID); returnErr == nil && err != nil {
			returnErr = err
		}
	}()
	remote := publishRemote(out.Context, project.Root, task.WorktreePath)
	var pushOptions []string
	if rewrite {
		previousRemoteHead, err := remoteBranchHead(out.Context, task.WorktreePath, remote, ref)
		if err != nil {
			return cli.Fail("git_failed", "git ls-remote "+remote+" "+ref+": "+err.Error()).WithRetry(true)
		}
		if gitAncestor(out.Context, task.WorktreePath, previousRemoteHead, sha) {
			return cli.Fail("usage", "publishing this head rewrites no published history", "Run `posse publish` without --rewrite")
		}
		published, err := db.WasPublished(out.Context, task.ID, repoFilter, "head_sha", previousRemoteHead)
		if err != nil {
			return err
		}
		if !published {
			return cli.Fail("user_only", "the Task branch on origin is not the head Posse last published for this Task", "Ask the Lead to resolve the unknown commits on origin before rewriting")
		}
		pushOptions = append(pushOptions, "--force-with-lease="+ref+":"+previousRemoteHead)
	}
	if err := pushRemoteWithCredentialRetry(out.Context, task.WorktreePath, remote, sha+":"+ref, pushOptions...); err != nil {
		return cli.Fail("git_failed", "git push "+remote+" "+sha+":"+ref, pushFailureHelp(out.Context, task.WorktreePath, err)...).WithRetry(true)
	}
	description := publishDescription{
		summary:      cmp.Or(strings.TrimSpace(strings.Join(parsed.Positionals, " ")), task.Title),
		verification: strings.Join(parsed.Repeated["verify"], "\n"),
		proof:        strings.Join(parsed.Repeated["proof"], "\n\n"),
		risk:         strings.Join(parsed.Repeated["risk"], "\n\n"),
	}
	prURL, _, notice, err := s.findOrCreatePullRequest(out.Context, db, project, task, intent, forge, repoFilter, description)
	if err != nil {
		return err
	}
	if err := db.UpdateActionPayload(out.Context, intent.ID, intent.ProcessID, marshalJSON(map[string]string{"repo": repoFilter, "head_sha": sha, "pr_url": prURL})); err != nil {
		return err
	}
	if member == nil {
		if err := createPROpenedNotice(out.Context, db, project, task, prURL, sha, task.Title+": pull request opened"); err != nil {
			return err
		}
	}
	help := "Run `posse signal done \"<summary>\" --pr " + prURL + "`"
	result := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "pr_url", Value: prURL}}
	if notice != "" {
		result = append(result, axi.Field{Key: "notice", Value: notice})
	}
	if rewrite {
		result = append(result, axi.Field{Key: "rewritten", Value: true})
	}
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
	helpLines := []any{help}
	if rewrite {
		helpLines = append(helpLines, "Include the rewritten PR head in the Worker done summary so the Lead can verify it")
	}
	return out.Print(append(result, axi.Field{Key: "help", Value: helpLines}))
}

func gitAncestor(ctx context.Context, root, ancestor, descendant string) bool {
	_, err := gitOutput(ctx, root, "merge-base", "--is-ancestor", ancestor, descendant)
	return err == nil
}

var pushCredentialRetries = 2

var pushCredentialRetryDelay = 500 * time.Millisecond

func isCredentialPromptFailure(err error) bool {
	message := err.Error()
	return strings.Contains(message, "could not read Username") || strings.Contains(message, "could not read Password")
}

// publishRemote uses the Project's origin when an existing mirror still points
// at the local Project checkout after a remote was added.
func publishRemote(ctx context.Context, projectRoot, worktree string) string {
	sandboxOrigin, err := gitOutput(ctx, worktree, "remote", "get-url", "--push", "origin")
	if err != nil || remoteOriginHost(sandboxOrigin) != "local" {
		return "origin"
	}
	sandboxPath := strings.TrimPrefix(sandboxOrigin, "file://")
	if resolvedPath(resolveLocalOrigin(worktree, sandboxPath)) != resolvedPath(projectRoot) {
		return "origin"
	}
	if pushURL, err := gitOutput(ctx, projectRoot, "remote", "get-url", "--push", "origin"); err == nil && pushURL != "" {
		return resolveLocalOrigin(projectRoot, pushURL)
	}
	return "origin"
}

func pushWithCredentialRetry(ctx context.Context, worktree, refspec string, options ...string) error {
	return pushRemoteWithCredentialRetry(ctx, worktree, "origin", refspec, options...)
}

func pushRemoteWithCredentialRetry(ctx context.Context, worktree, remote, refspec string, options ...string) error {
	args := append(append([]string{"push"}, options...), remote, refspec)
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
