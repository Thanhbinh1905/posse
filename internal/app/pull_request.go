package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

type pullRequestReference struct {
	Host   string
	Owner  string
	Repo   string
	Number int
}

func createPROpenedNotice(ctx context.Context, db *store.DB, project store.Project, task store.Task, prURL, head, summary string) error {
	_, err := db.CreatePROpenedNoticeOnce(ctx, project.ID, task.ID, summary, prURL, head)
	return err
}

const (
	publishBodyStart = "<!-- posse:publish:start -->"
	publishBodyEnd   = "<!-- posse:publish:end -->"
)

func (s *Service) findOrCreatePullRequest(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Action, forge repositoryForge, member string, description publishDescription) (string, bool, string, error) {
	findOrCreate := s.findOrCreateGitHubPullRequest
	if forge.Kind == "gitlab" {
		findOrCreate = s.findOrCreateGitLabMR
	}
	return findOrCreate(ctx, db, project, task, intent, forge, member, description)
}

func updateExistingPullRequest(ctx context.Context, db *store.DB, intent store.Action, forge repositoryForge, homeFor func() (string, error), prURL, currentTitle, currentBody string, task store.Task, project store.Project, member string, description publishDescription, kind string) (string, bool, string, error) {
	title, body, err := prDetails(ctx, db, project, task, homeFor, member, description)
	published, publishedErr := db.WasPublished(ctx, task.ID, member, "pr_url", prURL)
	if err = errors.Join(err, publishedErr); err != nil {
		return "", false, "", err
	}
	notice := ""
	if published {
		notice = fmt.Sprintf("PR/MR title kept: %q; the Task title is %q. If the kept title no longer describes the change, edit it on the PR/MR; later publishes keep the edit. ", currentTitle, title)
		title = currentTitle
	}
	body, marked := replaceManagedPublishBody(currentBody, body)
	if !marked {
		notice += "PR/MR body was not updated because this PR/MR body has no valid Posse markers. To enable updates, keep one " + publishBodyStart + " before one " + publishBodyEnd + " around the text Posse may replace."
	}
	if currentTitle == title && (!marked || currentBody == body) {
		return prURL, false, strings.TrimSpace(notice), nil
	}
	args := []string{"pr", "edit", prURL, "--title", title}
	if marked {
		args = append(args, "--body", body)
	}
	cliName := "gh"
	if kind == "gitlab" {
		cliName = "glab"
		ref, err := forgeReference(prURL, forge)
		if err != nil {
			return "", false, "", err
		}
		args = []string{"api", "--hostname", forge.Host, "-X", "PUT", "projects/" + url.PathEscape(forge.Path) + "/merge_requests/" + strconv.Itoa(ref), "-f", "title=" + title}
		if marked {
			args = append(args, "-f", "description="+body)
		}
	}
	if _, err := runOutputStep(ctx, db, intent, "pr.update", forge.Root, cliName, args...); err != nil {
		return "", false, "", cli.Fail("gh_failed", "could not update existing PR/MR: "+err.Error(), forgeLoginFix(forge)).WithRetry(true)
	}
	return prURL, false, strings.TrimSpace(notice), nil
}

func replaceManagedPublishBody(current, desired string) (string, bool) {
	start := strings.Index(current, publishBodyStart)
	end := strings.Index(current, publishBodyEnd)
	if start < 0 || end < 0 || end < start || strings.Count(current, publishBodyStart) != 1 || strings.Count(current, publishBodyEnd) != 1 {
		return current, false
	}
	return current[:start] + strings.TrimSpace(desired) + current[end+len(publishBodyEnd):], true
}

func (s *Service) findOrCreateGitHubPullRequest(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Action, forge repositoryForge, member string, description publishDescription) (string, bool, string, error) {
	args := []string{"pr", "list", "--state", "open", "--head", task.Branch, "--json", "url,headRefName,headRefOid,baseRefName,headRepository,title,body", "--limit", "100"}
	output, err := runOutputStep(ctx, db, intent, "pr.lookup", project.Root, "gh", args...)
	if err != nil {
		return "", false, "", cli.Fail("gh_failed", "gh pr list --head "+task.Branch+": "+err.Error(), forgeLoginFix(forge)).WithRetry(true)
	}
	pulls, err := openPullRequestsForBranch(output, task.Branch)
	if err != nil {
		return "", false, "", cli.Fail("gh_failed", "gh pr list returned invalid data: "+err.Error()).WithRetry(true)
	}
	for _, pull := range pulls {
		if pull.HeadRepository.NameWithOwner != "" && !strings.EqualFold(pull.HeadRepository.NameWithOwner, forge.Path) {
			continue
		}
		if pull.BaseRefName == "" || pull.BaseRefName == taskTargetBranch(project, task) {
			return updateExistingPullRequest(ctx, db, intent, forge, s.homePath, pull.URL, pull.Title, pull.Body, task, project, member, description, "github")
		}
	}
	title, body, err := prDetails(ctx, db, project, task, s.homePath, member, description)
	if err != nil {
		return "", false, "", err
	}
	created, err := runOutputStep(ctx, db, intent, "pr.create", project.Root, "gh", "pr", "create", "--base", taskTargetBranch(project, task), "--head", task.Branch, "--title", title, "--body", body)
	if err != nil {
		return "", false, "", cli.Fail("gh_failed", "gh pr create failed", truncate(err.Error(), 1200), forgeLoginFix(forge)).WithRetry(true)
	}
	urlValue, err := pullRequestURLFromOutput(created)
	if err != nil {
		return "", false, "", cli.Fail("gh_failed", "gh pr create did not return a pull request URL: "+strings.TrimSpace(created)).WithRetry(true)
	}
	if err := validatePullRequestOrigin(ctx, project.Root, urlValue); err != nil {
		return "", false, "", err
	}
	return urlValue, true, "", nil
}

type openGitHubPullRequest struct {
	URL            string `json:"url"`
	HeadRefName    string `json:"headRefName"`
	HeadRefOID     string `json:"headRefOid"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	BaseRefName    string `json:"baseRefName"`
	HeadRepository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"headRepository"`
}

func openPullRequestsForBranch(output, branch string) ([]openGitHubPullRequest, error) {
	var pullRequests []openGitHubPullRequest
	if err := json.Unmarshal([]byte(output), &pullRequests); err != nil {
		return nil, err
	}
	matches := make([]openGitHubPullRequest, 0, len(pullRequests))
	for _, pull := range pullRequests {
		if pull.HeadRefName != branch {
			continue
		}
		if _, err := pullRequestReferenceFromURL(pull.URL); err != nil {
			return nil, err
		}
		matches = append(matches, pull)
	}
	return matches, nil
}

func mergeCommitSubject(title string, number int) string {
	return fmt.Sprintf("%s (#%d)", strings.TrimSpace(title), number)
}

func runOutputStep(ctx context.Context, db *store.DB, intent store.Action, step, cwd, name string, args ...string) (string, error) {
	if err := db.UpdateActionStep(ctx, intent.ID, intent.ProcessID, "in_progress:"+step); err != nil {
		return "", err
	}
	crashActionAt(intent.Command, "before", step)
	output, err := commandOutputArgs(ctx, cwd, name, args...)
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(output))
	}
	if err := db.UpdateActionStep(ctx, intent.ID, intent.ProcessID, "done:"+step); err != nil {
		return output, err
	}
	crashActionAt(intent.Command, "after", step)
	return output, nil
}

func prDetails(ctx context.Context, db *store.DB, project store.Project, task store.Task, homeFor func() (string, error), member string, description publishDescription) (string, string, error) {
	summary, verification, proof, risk := description.summary, description.verification, description.proof, description.risk
	if strings.TrimSpace(summary) == "" {
		signals, err := db.TaskSignals(ctx, task.ID, 20)
		if err != nil {
			return "", "", err
		}
		for _, signal := range signals {
			if signal.Verb == "done" {
				summary = signal.Note
				break
			}
		}
	}
	if strings.TrimSpace(summary) == "" {
		return "", "", cli.Fail("usage", "Worker completion summary is missing")
	}
	home, err := homeFor()
	if err != nil {
		return "", "", err
	}
	brief, err := readTaskBrief(home, project, task)
	if err != nil {
		if failure, ok := errors.AsType[*axi.Error](err); ok {
			return "", "", failure
		}
		return "", "", cli.Fail("brief_invalid", "could not read the Task Brief for the pull request body: "+err.Error())
	}
	changesBase := task.BaseRef
	if changesBase == project.DefaultBranch {
		changesBase, err = defaultBranchBase(ctx, project)
		if err != nil {
			return "", "", err
		}
	}
	if ref, err := sandboxTargetRef(ctx, task.WorktreePath, changesBase); err == nil {
		changesBase = ref
	}
	changes, err := gitOutput(ctx, task.WorktreePath, "log", "--reverse", "--format=- %s", changesBase+"..refs/heads/"+task.Branch)
	if err != nil {
		return "", "", cli.Fail("git_failed", "git log failed for the Task branch: "+err.Error()).WithRetry(true)
	}
	changes = strings.TrimSpace(changes)
	if changes == "" {
		changes = "_No commits ahead of the base._"
	}
	changedFiles, err := gitOutput(ctx, task.WorktreePath, "diff", "--name-only", "-z", changesBase+"...refs/heads/"+task.Branch)
	if err != nil {
		return "", "", cli.Fail("git_failed", "git diff failed for the Task branch: "+err.Error()).WithRetry(true)
	}
	documentation := documentationChecklistForChangedFiles(strings.Split(changedFiles, "\x00"))
	verification = verificationChecklist(verification)
	proof = stripDuplicatePublishHeading(proof, "Proof")
	proof = strings.TrimSpace(proof)
	if proof == "" {
		proof = "_No proof supplied._"
	}
	risk = stripDuplicatePublishHeading(risk, "Risk And Rollback")
	risk = strings.TrimSpace(risk)
	if risk == "" {
		risk = "Risk: not stated\nRollback: revert this PR"
	}
	issueLinks := strings.Join(issueLinkLines(brief, member), "\n")
	issueSection := "## Issue Link"
	if issueLinks != "" {
		issueSection += "\n\n" + issueLinks
	}
	sections := []string{
		"## Summary\n\n" + strings.TrimSpace(summary),
		issueSection,
		"## Changes\n\n" + changes,
		"## Verification\n\n" + verification,
		"## Proof\n\n" + proof,
		"## Risk And Rollback\n\n" + risk,
		"## Documentation\n\n" + documentation,
	}
	body := publishBodyStart + "\n\n" + strings.Join(sections, "\n\n") + "\n\n" + publishBodyEnd + "\n"
	title := task.PRTitle
	if title == "" {
		title = brief.Title
	}
	return title, body, nil
}

func verificationChecklist(value string) string {
	if strings.TrimSpace(value) == "" {
		return "- [ ] Not run; reason: not supplied"
	}
	return value
}

func documentationChecklistForChangedFiles(files []string) string {
	documentationUpdated, agentGuidanceUpdated := false, false
	for _, file := range files {
		file = strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "./")
		if file == "" {
			continue
		}
		lower := strings.ToLower(file)
		base := lower[strings.LastIndex(lower, "/")+1:]
		extension := ""
		if dot := strings.LastIndex(base, "."); dot >= 0 {
			extension = base[dot:]
		}
		if strings.HasPrefix(lower, "docs/") || strings.HasPrefix(base, "readme") || oneOfString(extension, ".md", ".mdx", ".rst", ".adoc") {
			documentationUpdated = true
		}
		if base == "claude.md" || base == "agents.md" {
			agentGuidanceUpdated = true
		}
	}
	documentationCheck, guidanceCheck := " ", " "
	if documentationUpdated {
		documentationCheck = "x"
	}
	if agentGuidanceUpdated {
		guidanceCheck = "x"
	}
	return "- [" + documentationCheck + "] Documentation updated for this change\n- [" + guidanceCheck + "] CLAUDE.md/AGENTS.md updated if needed"
}

func stripDuplicatePublishHeading(value, section string) string {
	value = strings.TrimSpace(value)
	line, rest, hasRest := strings.Cut(value, "\n")
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "#") {
		return value
	}
	heading := strings.TrimSpace(strings.TrimRight(strings.TrimLeft(line, "#"), "#"))
	if !strings.EqualFold(strings.Join(strings.Fields(heading), " "), strings.Join(strings.Fields(section), " ")) {
		return value
	}
	if !hasRest {
		return ""
	}
	return strings.TrimSpace(rest)
}

func pullRequestURLFromOutput(output string) (string, error) {
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		candidate := strings.TrimSpace(line)
		if _, err := pullRequestReferenceFromURL(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("no GitHub pull request URL was found")
}

func pullRequestReferenceFromURL(value string) (pullRequestReference, error) {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return pullRequestReference{}, errors.New("expected an HTTPS pull request URL")
	}
	if before, after, ok := strings.Cut(strings.Trim(parsed.Path, "/"), "/-/merge_requests/"); ok {
		number, err := strconv.Atoi(after)
		if err != nil || number < 1 || before == "" || strings.Contains(before, "..") {
			return pullRequestReference{}, errors.New("invalid GitLab merge request URL")
		}
		parts := strings.Split(before, "/")
		if len(parts) < 2 {
			return pullRequestReference{}, errors.New("invalid GitLab repository path")
		}
		return pullRequestReference{Host: strings.ToLower(parsed.Hostname()), Owner: strings.Join(parts[:len(parts)-1], "/"), Repo: parts[len(parts)-1], Number: number}, nil
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 4 || parts[2] != "pull" {
		return pullRequestReference{}, errors.New("expected a URL ending in /<owner>/<repo>/pull/<number>")
	}
	number, err := strconv.Atoi(parts[3])
	if err != nil || number < 1 || parts[0] == "" || parts[1] == "" {
		return pullRequestReference{}, errors.New("pull request URL has an invalid owner, repository or number")
	}
	return pullRequestReference{Host: strings.ToLower(parsed.Hostname()), Owner: parts[0], Repo: parts[1], Number: number}, nil
}

func validatePullRequestOrigin(ctx context.Context, root, value string) error {
	pull, err := pullRequestReferenceFromURL(value)
	if err != nil {
		return cli.Fail("usage", "pull request URL is invalid: "+err.Error())
	}
	remote, err := originURL(ctx, root)
	if err != nil {
		return cli.Fail("git_failed", "could not read the Project origin URL: "+err.Error()).WithRetry(true)
	}
	host, path, err := remoteRepository(remote)
	if err != nil {
		return cli.Fail("git_failed", "Project origin is not a forge repository URL: "+err.Error())
	}
	parts := strings.Split(path, "/")
	origin := pullRequestReference{Host: host, Owner: strings.Join(parts[:len(parts)-1], "/"), Repo: parts[len(parts)-1]}
	if !strings.EqualFold(pull.Host, origin.Host) || !strings.EqualFold(pull.Owner, origin.Owner) || !strings.EqualFold(pull.Repo, origin.Repo) {
		return cli.Fail("gh_failed", "pull request does not belong to the Project origin repository", fmt.Sprintf("Use a pull request for %s/%s on %s", origin.Owner, origin.Repo, origin.Host))
	}
	return nil
}

func pullRequestDisplay(ctx context.Context, db *store.DB, task store.Task) (map[string]any, string, error) {
	if task.PRURL == "" {
		return nil, "", nil
	}
	reviewStatus := func(observed string) string {
		if observed != "" {
			return strings.ToLower(observed)
		}
		plan, err := task.AdmittedBrief()
		if err == nil && plan != nil && plan.Review == "none" {
			return "none"
		}
		return "unknown"
	}
	observation, err := db.LatestPRObservation(ctx, task.ID)
	if errors.Is(err, store.ErrNotFound) {
		return map[string]any{"url": task.PRURL, "state": "OPEN", "checks": "pending", "review": reviewStatus(""), "mergeable": "unknown", "updated": ""}, "OPEN", nil
	}
	if err != nil {
		return nil, "", err
	}
	checks := decodeChecks(observation.Checks)
	checkLabel := strings.ToLower(checks.State)
	if len(checks.Failures) > 0 {
		checkLabel = "failed: " + failedCheckNames(checks.Failures)
	}
	updated := time.UnixMilli(observation.ObservedAt).Local().Format(time.RFC3339)
	view := map[string]any{
		"url": observation.PRURL, "state": observation.State, "checks": checkLabel,
		"review":    reviewStatus(observation.Review),
		"mergeable": defaultValue(strings.ToLower(observation.Mergeable), "unknown"), "updated": updated,
	}
	if observation.State == "MERGED" {
		view["merged_into"] = observation.MergedInto
	}
	return view, observation.State, nil
}

func parseDurationOr(value string, fallback time.Duration) time.Duration {
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}
