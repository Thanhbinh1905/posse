package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

type pullRequestReference struct {
	Host   string
	Owner  string
	Repo   string
	Number int
}

const (
	openPullRequestHeadTimeout     = 30 * time.Second
	openPullRequestHeadInitialWait = 250 * time.Millisecond
	openPullRequestHeadMaxWait     = 2 * time.Second
)

func createPROpenedNotice(ctx context.Context, db *store.DB, project store.Project, task store.Task, prURL, head, summary string) error {
	_, err := db.CreatePROpenedNoticeOnce(ctx, project.ID, task.ID, summary, prURL, head)
	return err
}

func (s *Service) findOrCreatePullRequest(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Action, forge repositoryForge, member string, description publishDescription, previousRemoteHead string) (string, bool, error) {
	if forge.Kind == "gitlab" {
		return s.findOrCreateGitLabMR(ctx, db, project, task, intent, forge, member, description, previousRemoteHead)
	}
	return s.findOrCreateGitHubPullRequest(ctx, db, project, task, intent, forge, member, description, previousRemoteHead)
}

func (s *Service) findOrCreateGitHubPullRequest(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Action, forge repositoryForge, member string, description publishDescription, previousRemoteHead string) (prURL string, opened bool, resultErr error) {
	args := []string{"pr", "list", "--state", "open", "--head", task.Branch, "--json", "url,headRefName,headRefOid,baseRefName,headRepository", "--limit", "100"}
	pollCtx, cancel := context.WithTimeout(ctx, openPullRequestHeadTimeout)
	defer cancel()
	var urlValue, lastHead string
	foundOpenPR, lastHeadLagging := false, false
	defer func() {
		resultErr = mapPullRequestHeadPollError(resultErr, ctx, pollCtx, foundOpenPR, lastHeadLagging, lastHead, task.GatedSHA)
	}()
	delay := openPullRequestHeadInitialWait
	for {
		output, err := runOutputStep(pollCtx, db, intent, "pr.lookup", project.Root, "gh", args...)
		if err != nil {
			if pollCtx.Err() != nil {
				if ctx.Err() != nil {
					return "", false, ctx.Err()
				}
				if foundOpenPR && lastHeadLagging {
					return "", false, pullRequestHeadLagTimeout(lastHead, task.GatedSHA)
				}
				if foundOpenPR {
					return "", false, pullRequestHeadMismatch(lastHead, task.GatedSHA)
				}
			}
			return "", false, axi.Failure("pr_list_failed", "could not find an existing open pull request for the Task branch", true, truncate(err.Error(), 1200))
		}
		candidateURL, candidateHead, found, mismatch, err := openPullRequestForBranchTarget(output, task.Branch, taskTargetBranch(project, task), forge.Path)
		if err != nil {
			return "", false, axi.Failure("pr_list_failed", "gh pr list returned invalid pull request data", true, err.Error())
		}
		if mismatch != nil {
			return "", false, pullRequestTargetMismatch(mismatch.URL, mismatch.BaseRefName, taskTargetBranch(project, task))
		}
		if !found {
			if !foundOpenPR {
				break
			}
			lastHeadLagging = false
		} else {
			foundOpenPR = true
			urlValue, lastHead = candidateURL, candidateHead
			if candidateHead == task.GatedSHA {
				if err := validatePullRequestOrigin(ctx, project.Root, urlValue); err != nil {
					return "", false, err
				}
				if err := validateWorkerPullRequest(ctx, project, task, forge, urlValue, task.GatedSHA); err != nil {
					return "", false, err
				}
				// Merge may adopt an existing PR but has no new Worker metadata to publish.
				if description.summary != "" {
					if err := s.refreshExistingPullRequest(ctx, db, intent, project, task, forge, urlValue, member, description); err != nil {
						return "", false, err
					}
				}
				return urlValue, false, nil
			}
			lastHeadLagging = previousRemoteHead != "" && candidateHead == previousRemoteHead
			if lastHeadLagging {
				if _, err := db.WasPublishPrePushHead(pollCtx, task.ID, member, candidateURL, candidateHead); err != nil {
					return "", false, err
				}
			}
			if !lastHeadLagging && previousRemoteHead != "" {
				lastHeadLagging, err = db.WasVerifiedPRHead(pollCtx, task.ID, candidateURL, candidateHead)
				if err != nil {
					return "", false, err
				}
			}
			if !lastHeadLagging {
				lastHeadLagging, err = db.WasPublishPrePushHead(pollCtx, task.ID, member, candidateURL, candidateHead)
				if err != nil {
					return "", false, err
				}
			}
			if !lastHeadLagging {
				return "", false, pullRequestHeadMismatch(candidateHead, task.GatedSHA)
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-pollCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			if foundOpenPR && lastHeadLagging {
				return "", false, pullRequestHeadLagTimeout(lastHead, task.GatedSHA)
			}
			if foundOpenPR {
				return "", false, pullRequestHeadMismatch(lastHead, task.GatedSHA)
			}
			return "", false, axi.Failure("pr_list_failed", "timed out while looking for an existing open pull request", true)
		}
		if delay < openPullRequestHeadMaxWait {
			delay *= 2
			if delay > openPullRequestHeadMaxWait {
				delay = openPullRequestHeadMaxWait
			}
		}
	}
	token, err := db.EnsurePRBodyMarker(ctx, task.ID, member, "")
	if err != nil {
		return "", false, err
	}
	title, body, err := prDetails(ctx, db, project, task, s.homePath, member, description.summary, description.verification, description.proof, description.risk)
	if err != nil {
		return "", false, err
	}
	created, err := runOutputStep(ctx, db, intent, "pr.create", project.Root, "gh", "pr", "create", "--base", taskTargetBranch(project, task), "--head", task.Branch, "--title", title, "--body", managedPublishBody(body, token))
	if err != nil {
		return "", false, axi.Failure("pr_create_failed", "could not open the pull request", true, truncate(err.Error(), 1200))
	}
	urlValue, err = pullRequestURLFromOutput(created)
	if err != nil {
		return "", false, axi.Failure("pr_create_failed", "gh pr create did not return a pull request URL", true, strings.TrimSpace(created))
	}
	if err := validatePullRequestOrigin(ctx, project.Root, urlValue); err != nil {
		return "", false, err
	}
	if err := db.BindPRBodyMarker(ctx, task.ID, member, urlValue, token); err != nil {
		return "", false, err
	}
	return urlValue, true, nil
}

func (s *Service) refreshExistingPullRequest(ctx context.Context, db *store.DB, intent store.Action, project store.Project, task store.Task, forge repositoryForge, prURL, member string, description publishDescription) error {
	title, nextBody, err := prDetails(ctx, db, project, task, s.homePath, member, description.summary, description.verification, description.proof, description.risk)
	if err != nil {
		return err
	}
	var existingTitle, existingBody string
	if forge.Kind == "gitlab" {
		number, err := forgeReference(prURL, forge)
		if err != nil {
			return err
		}
		endpoint := "projects/" + url.PathEscape(forge.Path) + "/merge_requests/" + strconv.Itoa(number)
		output, err := runOutputStep(ctx, db, intent, "pr.refresh.read", forge.Root, "glab", "api", "--hostname", forge.Host, endpoint)
		if err != nil {
			return axi.Failure("pr_refresh_failed", "could not read the existing merge request metadata", true, err.Error())
		}
		var mr gitlabMergeRequest
		if err := json.Unmarshal([]byte(output), &mr); err != nil || mr.WebURL != prURL {
			return axi.Failure("pr_refresh_failed", "GitLab returned invalid merge request metadata", true, output)
		}
		existingTitle, existingBody = mr.Title, mr.Description
	} else {
		output, err := runOutputStep(ctx, db, intent, "pr.refresh.read", forge.Root, "gh", "pr", "view", prURL, "--json", "title,body")
		if err != nil {
			return axi.Failure("pr_refresh_failed", "could not read the existing pull request metadata", true, err.Error())
		}
		var pull struct {
			Title string `json:"title"`
			Body  string `json:"body"`
		}
		if err := json.Unmarshal([]byte(output), &pull); err != nil {
			return axi.Failure("pr_refresh_failed", "gh returned invalid pull request metadata", true, err.Error())
		}
		existingTitle, existingBody = pull.Title, pull.Body
	}
	marker, markerErr := db.GetPRBodyMarker(ctx, task.ID, member)
	if markerErr != nil && !store.IsNotFound(markerErr) {
		return markerErr
	}
	if err := requirePullRequestOwnedByTask(ctx, db, task, prURL, existingBody, marker, markerErr == nil); err != nil {
		return err
	}
	if store.IsNotFound(markerErr) && hasUnownedTokenizedPublishMarkerPair(existingBody) {
		return missingPRBodyMarkerError()
	}
	token, err := db.EnsurePRBodyMarker(ctx, task.ID, member, prURL)
	if err != nil {
		return err
	}

	if description.refreshLegacy {
		nextBody = preserveOmittedPublishBodyFields(existingBody, nextBody, token)
	}
	nextBody, err = refreshPublishBody(existingBody, nextBody, token, description.refreshLegacy)
	if err != nil {
		return err
	}
	if existingTitle == title && existingBody == nextBody {
		return nil
	}
	if forge.Kind == "gitlab" {
		number, _ := forgeReference(prURL, forge)
		endpoint := "projects/" + url.PathEscape(forge.Path) + "/merge_requests/" + strconv.Itoa(number)
		_, err = runOutputStep(ctx, db, intent, "pr.refresh.write", forge.Root, "glab", "api", "--hostname", forge.Host, "--method", "PUT", "--raw-field", "title="+title, "--raw-field", "description="+nextBody, endpoint)
	} else {
		_, err = runOutputStep(ctx, db, intent, "pr.refresh.write", forge.Root, "gh", "pr", "edit", prURL, "--title", title, "--body", nextBody)
	}
	if err != nil {
		return axi.Failure("pr_refresh_failed", "could not refresh Posse-owned pull request metadata", true, err.Error())
	}
	return nil
}

// requirePullRequestOwnedByTask accepts a stored marker or this Task's token. Unmarked bodies
// fall through to the legacy-template rules.
func requirePullRequestOwnedByTask(ctx context.Context, db *store.DB, task store.Task, prURL, body string, marker store.PRBodyMarker, hasMarker bool) error {
	tokens := tokenizedPublishMarkerPairs(body)
	if hasMarker && (marker.PRURL == prURL || slices.Contains(tokens, marker.Token)) {
		return nil
	}
	for _, token := range tokens {
		owner, err := db.PRBodyMarkerOwnerByToken(ctx, token)
		if store.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		return axi.Failure("pr_owner_mismatch",
			fmt.Sprintf("open PR/MR %s on the Task branch belongs to %s %s (%s), not to %s", prURL, owner.Project, taskIDString(owner.Seq), owner.State, taskIDString(task.Seq)),
			false, "Publish never adopts another Task's PR/MR; close it, then retry `posse publish`")
	}
	if len(tokens) > 0 && hasMarker {
		return axi.Failure("pr_owner_mismatch",
			fmt.Sprintf("open PR/MR %s on the Task branch carries a Posse marker that belongs to no known Task", prURL),
			false, "Publish never adopts another Task's PR/MR; close it, then retry `posse publish`")
	}
	return nil
}

type openGitHubPullRequest struct {
	URL            string `json:"url"`
	HeadRefName    string `json:"headRefName"`
	HeadRefOID     string `json:"headRefOid"`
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

func openPullRequestForBranchTarget(output, branch, target, repository string) (string, string, bool, *openGitHubPullRequest, error) {
	pullRequests, err := openPullRequestsForBranch(output, branch)
	if err != nil {
		return "", "", false, nil, err
	}
	var targetMatch, targetMismatch *openGitHubPullRequest
	for i := range pullRequests {
		pull := &pullRequests[i]
		if pull.HeadRepository.NameWithOwner != "" && !strings.EqualFold(pull.HeadRepository.NameWithOwner, repository) {
			continue
		}
		if pull.BaseRefName == "" || pull.BaseRefName == target {
			if targetMatch == nil {
				targetMatch = pull
			}
		} else if targetMismatch == nil {
			targetMismatch = pull
		}
	}
	if targetMatch != nil {
		return targetMatch.URL, targetMatch.HeadRefOID, true, nil, nil
	}
	if targetMismatch != nil {
		return "", "", false, targetMismatch, nil
	}
	return "", "", false, nil, nil
}

func pullRequestTargetMismatch(prURL, actual, expected string) error {
	return axi.Failure(
		"pr_target_mismatch",
		fmt.Sprintf("open PR/MR %s for the Task branch targets %q, but the Task's frozen target is %q", prURL, actual, expected),
		false,
		"Retarget the existing PR/MR to "+expected+" or close it before retrying `posse publish`",
	)
}

func pullRequestHeadMismatch(actual, expected string) error {
	return axi.Failure("branch_moved", fmt.Sprintf("open request for the Task branch has head %s; expected %s", actual, expected), false, "Push the local Task head to the Task branch and re-run `posse publish`, or signal needs-decision if the request head keeps differing")
}

func mapPullRequestHeadPollError(err error, ctx, pollCtx context.Context, foundOpenPR, lastHeadLagging bool, lastHead, expectedHead string) error {
	if err == nil || ctx.Err() != nil || (!errors.Is(err, context.DeadlineExceeded) && pollCtx.Err() == nil) {
		return err
	}
	if foundOpenPR && lastHeadLagging {
		return pullRequestHeadLagTimeout(lastHead, expectedHead)
	}
	return err
}

func pullRequestHeadLagTimeout(actual, expected string) error {
	return axi.Failure("pr_head_lag_timeout", fmt.Sprintf("forge has not caught up to pushed Task head %s; the request still reports previous head %s", expected, actual), true, "Re-run `posse publish` after the forge updates its request head")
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

func prDetails(ctx context.Context, db *store.DB, project store.Project, task store.Task, homeFor func() (string, error), member, summary, verification, proof, risk string) (string, string, error) {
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
		return "", "", axi.Failure("pr_summary_missing", "Worker completion summary is missing", false)
	}
	home, err := homeFor()
	if err != nil {
		return "", "", err
	}
	brief, err := readTaskBrief(home, project, task)
	if err != nil {
		var failure *axi.Error
		if errors.As(err, &failure) {
			return "", "", failure
		}
		return "", "", axi.Failure("brief_missing", "could not read the Task Brief for the pull request body", false, err.Error())
	}
	changesBase := task.BaseRef
	if changesBase == project.DefaultBranch {
		changesBase, err = defaultBranchBase(ctx, project)
		if err != nil {
			return "", "", err
		}
	}
	changes, err := gitOutput(ctx, task.WorktreePath, "log", "--reverse", "--format=- %s", changesBase+"..HEAD")
	if err != nil {
		return "", "", axi.Failure("pr_changes_failed", "could not read Task commit subjects for the pull request body", false, err.Error())
	}
	changes = strings.TrimSpace(changes)
	if changes == "" {
		return "", "", axi.Failure("pr_changes_failed", "Task branch has no commit subjects for the pull request body", false)
	}
	changedFiles, err := gitOutput(ctx, task.WorktreePath, "diff", "--name-only", "-z", changesBase+"...HEAD")
	if err != nil {
		return "", "", axi.Failure("pr_changes_failed", "could not inspect Task files for the pull request body", false, err.Error())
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
	body := strings.Join(sections, "\n\n") + "\n"
	title := task.PRTitle
	if title == "" {
		title = brief.Title
	}
	return title, body, nil
}

func verificationChecklist(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "- [ ] Not run; reason: not supplied"
	}
	items := make([]string, 0)
	for _, line := range strings.Split(value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "- [ ] ") || strings.HasPrefix(line, "- [x] ") || strings.HasPrefix(line, "- [X] ") {
			items = append(items, line)
		} else {
			items = append(items, "- [x] "+line)
		}
	}
	if len(items) == 0 {
		return "- [ ] Not run; reason: not supplied"
	}
	return strings.Join(items, "\n")
}

const documentationChecklist = `- [ ] Documentation updated for this change
- [ ] CLAUDE.md/AGENTS.md updated if needed`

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
		return axi.Failure("pr_url_invalid", "pull request URL is invalid", false, err.Error())
	}
	remote, err := gitOutput(ctx, root, "config", "--get", "remote.origin.url")
	if err != nil {
		return axi.Failure("pr_origin_unavailable", "could not read the Project origin URL", true, err.Error())
	}
	host, path, err := remoteRepository(remote)
	if err != nil {
		return axi.Failure("pr_origin_invalid", "Project origin is not a forge repository URL", false, err.Error())
	}
	parts := strings.Split(path, "/")
	origin := pullRequestReference{Host: host, Owner: strings.Join(parts[:len(parts)-1], "/"), Repo: parts[len(parts)-1]}
	if !strings.EqualFold(pull.Host, origin.Host) || !strings.EqualFold(pull.Owner, origin.Owner) || !strings.EqualFold(pull.Repo, origin.Repo) {
		return axi.Failure("pr_repository_mismatch", "pull request does not belong to the Project origin repository", false, fmt.Sprintf("Use a pull request for %s/%s on %s", origin.Owner, origin.Repo, origin.Host))
	}
	return nil
}

func (s *Service) retrySpecReadyChecks(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	active, err := db.TasksInState(ctx, project.ID, store.StateActive)
	if err != nil {
		return err
	}
	merged := slices.DeleteFunc(active, func(task store.Task) bool { return !task.Merged() })
	var forge repositoryForge
	var forgeErr error
	var failures []error
	resolved := false
	for _, task := range merged {
		checked, err := db.SpecReadyChecked(ctx, task.ID)
		if err != nil {
			return err
		}
		if checked || task.PRURL == "" {
			continue
		}
		if !resolved {
			forge, forgeErr = forgeForRepository(ctx, project.Root, cfg, "")
			resolved = true
		}
		err = forgeErr
		if err == nil {
			err = s.raiseSpecReadyToDeliver(ctx, db, project, task, forge)
		}
		if err != nil {
			failures = append(failures, err)
		} else if err := db.MarkSpecReadyChecked(ctx, task.ID); err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}

func pullRequestDisplay(ctx context.Context, db *store.DB, task store.Task) (map[string]any, string, error) {
	if task.PRURL == "" {
		return nil, "", nil
	}
	reviewStatus := func(observed string) string {
		if observed != "" {
			return strings.ToLower(observed)
		}
		plan, err := task.AdmittedPlan()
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
	return map[string]any{
		"url": observation.PRURL, "state": observation.State, "checks": checkLabel,
		"review":    reviewStatus(observation.Review),
		"mergeable": defaultValue(strings.ToLower(observation.Mergeable), "unknown"), "updated": updated,
	}, observation.State, nil
}

func parseDurationOr(value string, fallback time.Duration) time.Duration {
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}
