package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/runtime"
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

func (s *Service) preparePullRequestMerge(out *axi.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, merge bool, userQuote string, mergeIntent *store.Action) (returnErr error) {
	ctx := out.Context
	if task.PRURL != "" {
		previous, err := db.LatestPRObservation(ctx, task.ID)
		if err != nil && !store.IsNotFound(err) {
			return err
		}
		if err == nil && previous.PRURL == task.PRURL && previous.State == "CLOSED" {
			return axi.Failure("pr_closed", "pull request closed without merging; resolve its Decision before retrying Merge", false)
		}
	}
	var openIntent store.Action
	openIntentActive := false
	defer func() {
		if openIntentActive {
			if finishErr := db.FinishAction(ctx, openIntent.ID, openIntent.ProcessID); returnErr == nil && finishErr != nil {
				returnErr = finishErr
			}
		}
	}()
	if merge {
		if task.State != store.StateDone && task.State != store.StateMerging {
			return axi.Failure("merge_refused", "Task must be done or merging before Merge", false)
		}
		plan, err := task.AdmittedPlan()
		if err != nil {
			return admittedPlanFailure(err)
		}
		liveConfig, err := config.LoadReadOnly(s.Home, project.Name)
		if err != nil {
			return configFailure(err)
		}
		if !mergeAuthorityAtAction(task, plan, liveConfig) && userQuote == "" {
			return axi.Failure("merge_approval_required", "pull request merge needs User approval", false, "Pass `--user-approved \"<User's words>\"` after the User approves")
		}
	}
	if task.State == store.StateDone {
		// Legacy completions without a Worker-reported PR may reopen a
		// closed PR at Merge. Worker-reported URLs must never be silently
		// replaced by a PR that the Worker did not validate.
		if deliveredByPullRequest(task.MergeMode) && task.PRURL != "" {
			previous, previousErr := db.LatestPRObservation(ctx, task.ID)
			if previousErr != nil && !store.IsNotFound(previousErr) {
				return previousErr
			}
			if previousErr == nil && previous.PRURL == task.PRURL && previous.State == "CLOSED" {
				signals, err := db.TaskSignals(ctx, task.ID, 20)
				if err != nil {
					return err
				}
				for _, signal := range signals {
					if signal.Verb != "done" {
						continue
					}
					var data map[string]string
					_ = json.Unmarshal([]byte(signal.DataJSON), &data)
					if data["pr_url"] == "" {
						if err := db.UpdateTaskMerge(ctx, task.ID, "", ""); err != nil {
							return err
						}
						task.PRURL = ""
					}
					break
				}
			}
		}
		sandboxAvailable, err := taskSandboxAvailable(ctx, db, task)
		if err != nil {
			return err
		}
		if task.Branch == "" || sandboxAvailable && task.WorktreePath == "" {
			return axi.Failure("merge_refused", "Task has no branch or Sandbox", false)
		}
		gatedSHA := task.GatedSHA
		if sandboxAvailable {
			status, err := gitStatusOutput(ctx, task.WorktreePath, "--porcelain")
			if err != nil {
				return err
			}
			if status != "" {
				return axi.Failure("merge_refused", "Task worktree is not clean", false, "Commit or discard the remaining changes, then signal done again")
			}
			gatedSHA, err = gitOutput(ctx, task.WorktreePath, "rev-parse", "refs/heads/"+task.Branch)
			if err != nil {
				return err
			}
		} else if gatedSHA == "" {
			return axi.Failure("merge_refused", "released Task has no recorded gated commit", false)
		}
		workerPR := task.PRURL != ""
		if task.MergeMode == "greenhouse" && !workerPR {
			return axi.Failure("merge_refused", "a Greenhouse delivery Task merges only the PR its Worker reported at done", false)
		}
		if workerPR {
			forge, err := forgeForRepository(ctx, project.Root, cfg, "")
			if err != nil {
				return err
			}
			if err := validateWorkerPullRequest(ctx, project, task, forge, task.PRURL, gatedSHA); err != nil {
				return err
			}
		}
		if err := db.SetTaskGatedSHA(ctx, task.ID, gatedSHA); err != nil {
			return err
		}
		task.GatedSHA = gatedSHA
		if sandboxAvailable {
			currentSHA, err := gitOutput(ctx, task.WorktreePath, "rev-parse", "refs/heads/"+task.Branch)
			if err != nil {
				return err
			}
			if currentSHA != gatedSHA {
				if err := db.ClearTaskGatedSHA(ctx, task.ID); err != nil {
					return err
				}
				return axi.Failure("branch_moved", "Task branch moved after its merge head was recorded", false, "Run `posse merge "+taskIDString(task.Seq)+"` again")
			}
		}
		if err := requireNoChangesRequested(ctx, db, task); err != nil {
			return err
		}
		forge, err := forgeForRepository(ctx, project.Root, cfg, "")
		if err != nil {
			return err
		}
		if err := validateForgeMergeMethod(forge, cfg); err != nil {
			return err
		}
		if workerPR {
			if err := validateWorkerPullRequest(ctx, project, task, forge, task.PRURL, gatedSHA); err != nil {
				return err
			}
		} else {
			// Compatibility with Change Tasks completed before Worker publishing existed.
			branchRef := "refs/heads/" + task.Branch
			if err := refuseAgentAttribution(ctx, taskRepositoryRoot(project, task), branchRef, task); err != nil {
				return err
			}
			if _, err := gitOutput(ctx, taskRepositoryRoot(project, task), "push", "origin", branchRef+":"+branchRef); err != nil {
				return axi.Failure("pr_push_failed", "could not push the gated Task branch", true, err.Error())
			}
		}
		openedURL := ""
		if task.PRURL == "" {
			openIntent, err = s.startTaskAction(ctx, db, project.ID, task.ID, "merge --open-pr")
			if err != nil {
				return axi.Failure("intent_active", "Task already has an unfinished command", true, err.Error())
			}
			openIntentActive = true
			prURL, _, openErr := s.findOrCreatePullRequest(ctx, db, project, task, openIntent, forge, "", publishDescription{}, "")
			if openErr != nil {
				return openErr
			}
			task.PRURL = prURL
			openedURL = prURL
			if _, err := forgeReference(prURL, forge); err != nil {
				return axi.Failure("pr_create_failed", "forge returned an invalid pull request URL", false, err.Error())
			}
		}
		if err := db.UpdateTaskMerge(ctx, task.ID, task.PRURL, ""); err != nil {
			return err
		}
		if err := db.Transition(ctx, task.ID, store.StateDone, store.StateMerging, "cli", "Pull request is open for review"); err != nil {
			return err
		}
		if openedURL != "" {
			if err := createPROpenedNotice(ctx, db, project, task, openedURL, task.GatedSHA, task.Title+": pull request opened"); err != nil {
				return err
			}
		}
		if openIntentActive {
			if err := db.FinishAction(ctx, openIntent.ID, openIntent.ProcessID); err != nil {
				return err
			}
			openIntentActive = false
		}
		task.State = store.StateMerging
	}
	if task.State != store.StateMerging {
		return axi.Failure("merge_refused", "Task must be done or merging before Merge", false, "Run `posse show "+taskIDString(task.Seq)+"` to inspect its state")
	}
	if !merge {
		return ctxPrintMerge(out, task, "Posse watches this pull request and raises a Notice when it changes")
	}
	if mergeIntent == nil {
		return axi.Failure("intent_active", "pull request merge intent was not reserved", true)
	}
	return s.mergePullRequest(out, db, project, cfg, task, userQuote, *mergeIntent)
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
					return "", false, pullRequestHeadMismatch(intent, lastHead, task.GatedSHA)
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
			if lastHeadLagging && intent.Command == "publish" {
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
			if !lastHeadLagging && intent.Command == "publish" {
				lastHeadLagging, err = db.WasPublishPrePushHead(pollCtx, task.ID, member, candidateURL, candidateHead)
				if err != nil {
					return "", false, err
				}
			}
			if !lastHeadLagging {
				return "", false, pullRequestHeadMismatch(intent, candidateHead, task.GatedSHA)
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
				return "", false, pullRequestHeadMismatch(intent, lastHead, task.GatedSHA)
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

func openPullRequestForBranch(output, branch string) (string, string, bool, error) {
	pullRequests, err := openPullRequestsForBranch(output, branch)
	if err != nil {
		return "", "", false, err
	}
	if len(pullRequests) == 0 {
		return "", "", false, nil
	}
	return pullRequests[0].URL, pullRequests[0].HeadRefOID, true, nil
}

func pullRequestTargetMismatch(prURL, actual, expected string) error {
	return axi.Failure(
		"pr_target_mismatch",
		fmt.Sprintf("open PR/MR %s for the Task branch targets %q, but the Task's frozen target is %q", prURL, actual, expected),
		false,
		"Retarget the existing PR/MR to "+expected+" or close it before retrying `posse publish`",
	)
}

func pullRequestHeadMismatch(intent store.Action, actual, expected string) error {
	hint := "Re-run `posse merge` to verify the Task branch tip"
	if intent.Command == "publish" {
		hint = "Push the local Task head to the Task branch and re-run `posse publish`, or signal needs-decision if the request head keeps differing"
	}
	return axi.Failure("branch_moved", fmt.Sprintf("open request for the Task branch has head %s; expected %s", actual, expected), false, hint)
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

func (s *Service) mergePullRequest(out *axi.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, userQuote string, intent store.Action) error {
	ctx := out.Context
	if task.GatedSHA == "" || task.PRURL == "" {
		task, _ = db.TaskByID(ctx, project.ID, task.ID)
	}
	if task.GatedSHA == "" || task.PRURL == "" {
		if task.State != store.StateMerging {
			return taskStateChangedFailure(task)
		}
		return axi.Failure("merge_refused", "Task has no recorded pull request or gated commit", false)
	}
	forge, err := forgeForRepository(ctx, project.Root, cfg, "")
	if err != nil {
		return err
	}
	if err := validateForgeMergeMethod(forge, cfg); err != nil {
		return err
	}
	number, err := forgeReference(task.PRURL, forge)
	if err != nil {
		return axi.Failure("pr_url_invalid", err.Error(), false)
	}
	output := ""
	var prTitle string
	var mrState string
	if forge.Kind == "gitlab" {
		mr, viewErr := gitlabMR(ctx, forge, number)
		err = viewErr
		prTitle = mr.Title
		mrState = strings.ToUpper(mr.State)
		output = marshalJSON(struct {
			HeadRefOID string `json:"headRefOid"`
		}{mr.SHA})
	} else {
		output, err = commandOutputArgs(ctx, project.Root, "gh", "pr", "view", task.PRURL, "--json", "state,headRefOid,title")
	}
	if err != nil {
		return axi.Failure("pr_view_failed", "could not verify the pull request head", true, strings.TrimSpace(output))
	}
	var head struct {
		State      string `json:"state"`
		HeadRefOID string `json:"headRefOid"`
		Title      string `json:"title"`
	}
	if err := json.Unmarshal([]byte(output), &head); err != nil || head.HeadRefOID == "" {
		return axi.Failure("pr_view_failed", "could not verify the pull request head", true, strings.TrimSpace(output))
	}
	if forge.Kind == "gitlab" {
		head.Title = prTitle
	} else {
		mrState = strings.ToUpper(head.State)
	}
	if mrState == "CLOSED" {
		return axi.Failure("pr_closed", "the pull request was closed without merging", false)
	}
	if mrState == "OPEN" || mrState == "OPENED" {
		observation, observationErr := db.LatestPRObservation(ctx, task.ID)
		if observationErr != nil && !errors.Is(observationErr, sql.ErrNoRows) {
			return observationErr
		}
		if observationErr == nil && head.HeadRefOID == task.GatedSHA && observation.PRURL == task.PRURL && observation.HeadSHA == task.GatedSHA && decodeChecks(observation.Checks).MergeRequested {
			return ctxPrintMerge(out, task, "The forge accepted the merge request; wait for Posse to observe the merge instead of retrying")
		}
	}
	if mrState == "MERGED" {
		if head.HeadRefOID != task.GatedSHA {
			return axi.Failure("pr_merged_ungated", "the pull request merged a head other than the gated commit", false)
		}
		if err := requireGreenObservation(ctx, db, task); err != nil {
			return err
		}
		if err := requireNoChangesRequested(ctx, db, task); err != nil {
			return err
		}
		plan, err := task.AdmittedPlan()
		if err != nil {
			return admittedPlanFailure(err)
		}
		liveConfig, err := config.LoadReadOnly(s.Home, project.Name)
		if err != nil {
			return configFailure(err)
		}
		if !mergeAuthorityAtAction(task, plan, liveConfig) && userQuote == "" {
			return axi.Failure("merge_approval_required", "pull request merge needs User approval", false, "Pass `--user-approved \"<User's words>\"` after the User approves")
		}
		if err := s.recordMergeAuthority(ctx, db, project, task, plan, liveConfig, userQuote); err != nil {
			return err
		}
		confirmed, confirmErr := s.reconcileMergedPullRequest(ctx, db, project, task, forge, number)
		if confirmErr != nil {
			return confirmErr
		}
		if confirmed {
			return ctxPrintMerge(out, task, "The pull request was already merged and Posse recorded the verified merge")
		}
	}
	if head.HeadRefOID != task.GatedSHA {
		if err := db.Transition(ctx, task.ID, store.StateMerging, store.StateDone, "cli", "Pull request head moved after its merge head was recorded"); err != nil {
			return err
		}
		if err := db.ClearTaskGatedSHA(ctx, task.ID); err != nil {
			return err
		}
		return axi.Failure("branch_moved", "pull request head moved after its merge head was recorded", false, "Run `posse merge "+taskIDString(task.Seq)+"` again")
	}
	mergeLock, err := acquirePRMergeLock(ctx, project.Root)
	if err != nil {
		return err
	}
	defer mergeLock.Close()
	if err := requireNoChangesRequested(ctx, db, task); err != nil {
		return err
	}
	if err := requireGreenObservation(ctx, db, task); err != nil {
		return err
	}
	plan, err := task.AdmittedPlan()
	if err != nil {
		return admittedPlanFailure(err)
	}
	liveConfig, err := config.LoadReadOnly(s.Home, project.Name)
	if err != nil {
		return configFailure(err)
	}
	if !mergeAuthorityAtAction(task, plan, liveConfig) && userQuote == "" {
		return axi.Failure("merge_approval_required", "pull request merge needs User approval", false, "Pass `--user-approved \"<User's words>\"` after the User approves")
	}
	if err := s.recordMergeAuthority(ctx, db, project, task, plan, liveConfig, userQuote); err != nil {
		return err
	}
	method := defaultValue(cfg.Defaults.MergeMethod, "squash")
	if forge.Kind == "gitlab" {
		args := []string{"mr", "merge", strconv.Itoa(number), "--repo", "https://" + forge.Host + "/" + forge.Path, "--sha", task.GatedSHA, "--yes", "--auto-merge=false"}
		if method == "squash" {
			args = append(args, "--squash", "--squash-message", mergeCommitSubject(head.Title, number))
		}
		_, mergeErr := runOutputStep(ctx, db, intent, "pr.merge", forge.Root, "glab", args...)
		if mergeErr != nil && !strings.Contains(strings.ToLower(mergeErr.Error()), "already been merged") {
			return axi.Failure("pr_merge_failed", "GitLab did not merge the merge request", true, mergeErr.Error())
		}
		confirmed, confirmErr := s.reconcileMergedPullRequest(ctx, db, project, task, forge, number)
		if confirmErr != nil {
			return confirmErr
		}
		if confirmed {
			return ctxPrintMerge(out, task, "GitLab confirmed the gated merge")
		}
		if mergeErr != nil {
			pending, pendingErr := pullRequestMergeRequested(ctx, db, task)
			if pendingErr != nil {
				return pendingErr
			}
			if pending {
				return ctxPrintMerge(out, task, "GitLab reports the merge request as merged; wait for Posse to observe a fresh confirmation")
			}
			return axi.Failure("pr_merge_failed", "GitLab reported an already-merged request that does not match the gated head", false, mergeErr.Error())
		}
	} else {
		args := []string{"pr", "merge", task.PRURL, "--" + method, "--match-head-commit", task.GatedSHA}
		if method == "squash" {
			args = append(args, "--subject", mergeCommitSubject(head.Title, number))
		}
		_, mergeErr := runOutputStep(ctx, db, intent, "pr.merge", project.Root, "gh", args...)
		if mergeErr != nil && !strings.Contains(strings.ToLower(mergeErr.Error()), "already merged") {
			return axi.Failure("pr_merge_failed", "GitHub did not merge the pull request", true, mergeErr.Error())
		}
		confirmed, confirmErr := s.reconcileMergedPullRequest(ctx, db, project, task, forge, number)
		if confirmErr != nil {
			return confirmErr
		}
		if confirmed {
			return ctxPrintMerge(out, task, "The forge confirmed the gated merge")
		}
		if mergeErr != nil {
			pending, pendingErr := pullRequestMergeRequested(ctx, db, task)
			if pendingErr != nil {
				return pendingErr
			}
			if pending {
				return ctxPrintMerge(out, task, "The forge reports the pull request as merged; wait for Posse to observe a fresh confirmation")
			}
			return axi.Failure("pr_merge_failed", "the forge reported an already-merged request that does not match the gated head", false, mergeErr.Error())
		}
	}
	return ctxPrintMerge(out, task, "Posse raises a Notice when the merge lands")
}

func pullRequestMergeRequested(ctx context.Context, db *store.DB, task store.Task) (bool, error) {
	observation, err := db.LatestPRObservation(ctx, task.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return observation.PRURL == task.PRURL && observation.HeadSHA == task.GatedSHA && decodeChecks(observation.Checks).MergeRequested, nil
}

func (s *Service) reconcileMergedPullRequest(ctx context.Context, db *store.DB, project store.Project, task store.Task, forge repositoryForge, number int) (bool, error) {
	var state, head, target, mergeCommit string
	if forge.Kind == "gitlab" {
		mr, err := gitlabMR(ctx, forge, number)
		if err != nil {
			return false, axi.Failure("pr_view_failed", "could not verify the merge request after the merge command", true, err.Error())
		}
		state, head, target, mergeCommit = mr.State, mr.SHA, mr.TargetBranch, gitlabMergedCommit(mr)
	} else {
		output, err := commandOutputArgs(ctx, project.Root, "gh", "pr", "view", task.PRURL, "--json", "state,headRefOid,baseRefName,mergeCommit")
		if err != nil {
			return false, axi.Failure("pr_view_failed", "could not verify the pull request after the merge command", true, strings.TrimSpace(output))
		}
		var view struct {
			State       string `json:"state"`
			HeadRefOID  string `json:"headRefOid"`
			BaseRefName string `json:"baseRefName"`
			MergeCommit *struct {
				OID string `json:"oid"`
			} `json:"mergeCommit"`
		}
		if err := json.Unmarshal([]byte(output), &view); err != nil {
			return false, axi.Failure("pr_view_failed", "gh pr view returned an invalid merge response", true, strings.TrimSpace(output))
		}
		state, head, target = view.State, view.HeadRefOID, view.BaseRefName
		if view.MergeCommit != nil {
			mergeCommit = view.MergeCommit.OID
		}
	}
	if !strings.EqualFold(state, "merged") {
		if strings.EqualFold(state, "closed") {
			return false, axi.Failure("pr_closed", "the pull request was closed without merging", false)
		}
		if (strings.EqualFold(state, "opened") || strings.EqualFold(state, "open")) && head == task.GatedSHA && target == taskTargetBranch(project, task) {
			observation, err := db.LatestPRObservation(ctx, task.ID)
			if err != nil {
				return false, err
			}
			if observation.PRURL == task.PRURL && observation.HeadSHA == task.GatedSHA {
				checks := decodeChecks(observation.Checks)
				checks.MergeRequested = true
				observation.Checks = marshalJSON(checks)
				observation.ObservedAt = time.Now().UnixMilli()
				_, err = db.RecordPRObservation(ctx, observation, store.PRObservationEffect{}, task)
				return false, err
			}
		}
		return false, nil
	}
	if head != task.GatedSHA || target != taskTargetBranch(project, task) || mergeCommit == "" {
		return false, axi.Failure("pr_merged_ungated", "the forge reports a merged request, but its head, target, or merge commit does not match the gated request", false)
	}
	if err := requireNoChangesRequested(ctx, db, task); err != nil {
		return false, err
	}
	observation, err := db.LatestPRObservation(ctx, task.ID)
	if err != nil {
		return false, err
	}
	observation.State, observation.MergeCommit = "MERGED", mergeCommit
	observation.ObservedAt = time.Now().UnixMilli()
	effect := prObservationEffect(project, task, observation)
	_, err = db.RecordPRObservation(ctx, observation, effect, task)
	return err == nil, err
}

func mergeCommitSubject(title string, number int) string {
	return fmt.Sprintf("%s (#%d)", strings.TrimSpace(title), number)
}

// requireGreenObservation accepts only the newest observation of the recorded
// pull request, taken at the gated head. Green checks for any other head,
// including an older one, never qualify.
func requireGreenObservation(ctx context.Context, db *store.DB, task store.Task) error {
	observation, err := db.LatestPRObservation(ctx, task.ID)
	return checkGreenObservation(task, observation, err)
}

func checkGreenObservation(task store.Task, observation store.PRObservation, err error) error {
	if err != nil && !store.IsNotFound(err) {
		return err
	}
	var checks checkSnapshot
	checksErr := json.Unmarshal([]byte(observation.Checks), &checks)
	if err != nil || checksErr != nil || observation.PRURL != task.PRURL || observation.HeadSHA != task.GatedSHA || checks.State != "SUCCESS" || observation.Review == "CHANGES_REQUESTED" || observation.Review == "REVIEW_REQUIRED" || observation.Mergeable != "MERGEABLE" {
		return axi.Failure("checks_not_green", "pull request does not have a green observation for the gated head", false, "Wait for `merge_ready` before retrying `posse merge "+taskIDString(task.Seq)+" --execute`")
	}
	return nil
}

func acquirePRMergeLock(ctx context.Context, root string) (*os.File, error) {
	lock, err := acquireRepositorySyncLock(ctx, root)
	if err != nil && store.IsBusy(err) {
		return nil, axi.Failure("pr_merge_busy", "another repository sync or pull request merge is in progress", true, err.Error())
	}
	return lock, err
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

func ctxPrintMerge(ctx *axi.Context, task store.Task, help string) error {
	return ctx.Print(axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: "merging"}, {Key: "pr_url", Value: task.PRURL}, {Key: "gated_sha", Value: task.GatedSHA}, {Key: "help", Value: []any{help}}})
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
	merged, err := db.TasksInState(ctx, project.ID, store.StateMerged)
	if err != nil {
		return err
	}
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

// reviewGateRefusal tells the gate's policy answer, such as missing evidence,
// from an operational failure to evaluate it.
func reviewGateRefusal(err error) bool {
	var failure *axi.Error
	return errors.As(err, &failure) && !failure.Retryable
}

// refreshFailedObservedPRChecks re-polls the forge when the stored observation
// of this head shows failed checks. A rerun replaces the failed check runs with
// pending ones, and the stored observation lags the poll interval. Poll errors
// fall back to the stored observation.
func (s *Service) refreshFailedObservedPRChecks(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, taskID int64, repo, prURL, headSHA string) {
	if rejectFailedObservedPRChecks(ctx, db, taskID, repo, prURL, headSHA) == nil {
		return
	}
	pollCtx, cancel := context.WithTimeout(ctx, runtime.ReconcileBudget)
	defer cancel()
	_ = s.pollProjectPullRequests(pollCtx, db, project, cfg, true)
}

func rejectFailedObservedPRChecks(ctx context.Context, db *store.DB, taskID int64, repo, prURL, headSHA string) error {
	var observation store.PRObservation
	var err error
	if repo == "" {
		observation, err = db.LatestPRObservation(ctx, taskID)
	} else {
		observation, err = db.LatestMemberPRObservation(ctx, taskID, repo)
	}
	if err != nil {
		if store.IsNotFound(err) {
			return nil
		}
		return err
	}
	if observation.PRURL != prURL || observation.HeadSHA != headSHA {
		return nil
	}
	checks := decodeChecks(observation.Checks)
	if checks.State == "FAILURE" || len(checks.Failures) > 0 {
		return axi.Failure("checks_failed", "current pull request head has failed required checks", false, "Fix the failed checks and publish the current head before signalling done")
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
