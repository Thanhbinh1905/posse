package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

type pullRequestReference struct {
	Host   string
	Owner  string
	Repo   string
	Number int
}

type ghPullRequest struct {
	URL              string `json:"url"`
	State            string `json:"state"`
	HeadRefOID       string `json:"headRefOid"`
	HeadRefName      string `json:"headRefName"`
	BaseRefName      string `json:"baseRefName"`
	Mergeable        string `json:"mergeable"`
	MergeStateStatus string `json:"mergeStateStatus"`
	ReviewDecision   string `json:"reviewDecision"`
	MergeCommit      *struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
	StatusCheckRollup *ghStatusCheckRollup `json:"statusCheckRollup"`
}

type ghStatusCheckRollup struct {
	State    string `json:"state"`
	Contexts struct {
		Nodes []map[string]any `json:"nodes"`
	} `json:"contexts"`
}

type ghQueryResponse struct {
	Data struct {
		Repositories map[string]json.RawMessage `json:"-"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
		Path    []any  `json:"path"`
	} `json:"errors"`
}

func (response *ghQueryResponse) UnmarshalJSON(data []byte) error {
	var decoded struct {
		Data   map[string]json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
			Path    []any  `json:"path"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	response.Data.Repositories = decoded.Data
	response.Errors = decoded.Errors
	return nil
}

type prWatchTarget struct {
	Task       store.Task
	Repository string
	Pull       string
	SkipChecks bool
}

type failedCheck struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Cancelled bool   `json:"cancelled,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	JobID     string `json:"job_id,omitempty"`
}

type checkSnapshot struct {
	State          string        `json:"state"`
	Running        bool          `json:"running,omitempty"`
	MergeRequested bool          `json:"merge_requested,omitempty"`
	Failures       []failedCheck `json:"failures"`
	// Noticed is the failure list the last pr_checks_failed Notice for this head named.
	Noticed []failedCheck `json:"noticed,omitempty"`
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

func (s *Service) preparePullRequestMerge(out *axi.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, merge bool, userQuote string, mergeIntent *store.Intent) (returnErr error) {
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
	var openIntent store.Intent
	openIntentActive := false
	defer func() {
		if openIntentActive {
			if finishErr := db.FinishIntent(ctx, openIntent.ID, openIntent.ProcessID); returnErr == nil && finishErr != nil {
				returnErr = finishErr
			}
		}
	}()
	if merge {
		if task.State != store.StateDone && task.State != store.StateMerging {
			if err := workingPRBehindFailure(ctx, db, project, cfg, task); err != nil {
				return err
			}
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
	if task.State == store.StateMerging && task.GatedSHA != "" {
		if err := s.requirePRTargetFresh(ctx, db, project, cfg, task, "", task.MergeMode, task.GatedSHA); err != nil {
			return err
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
		if fullPipelineSelected(task, "") && !workerPR {
			if greenhouseFullPipelineTaskWithConfig(task, cfg, "") {
				return axi.Failure("publish_required", "the Worker must publish this Greenhouse full-pipeline head before Merge", false)
			}
			return axi.Failure("candidate_promotion_required", "full-pipeline Tasks must publish through the validated private candidate promotion path", false, "Complete local validation and run `posse publish` from the private candidate checkout")
		}
		if workerPR {
			forge, err := forgeForRepository(ctx, project.Root, cfg, "")
			if err != nil {
				return err
			}
			if err := validateTaskPullRequest(ctx, db, project, task, forge, task.PRURL, gatedSHA); err != nil {
				return err
			}
		}
		if err := s.requirePRTargetFresh(ctx, db, project, cfg, task, "", task.MergeMode, gatedSHA); err != nil {
			return err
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
		if err := s.requirePRTargetFresh(ctx, db, project, cfg, task, "", task.MergeMode, gatedSHA); err != nil {
			if clearErr := db.ClearTaskGatedSHA(ctx, task.ID); clearErr != nil {
				return errors.Join(err, clearErr)
			}
			return err
		}
		home, err := s.homePath()
		if err != nil {
			return err
		}
		if started, err := s.maybeAutoStartReviewRound(out, db, home, project, task); err != nil {
			return err
		} else if started {
			return nil
		}
		if err := requireSelectedReviewAt(ctx, db, project, cfg, task, gatedSHA); err != nil {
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
			if err := validateTaskPullRequest(ctx, db, project, task, forge, task.PRURL, gatedSHA); err != nil {
				return err
			}
		} else {
			// Compatibility with Change Tasks completed before Worker publishing existed.
			branchRef := "refs/heads/" + task.Branch
			if err := refuseAgentAttribution(ctx, project.Root, branchRef, task); err != nil {
				return err
			}
			if _, err := gitOutput(ctx, project.Root, "push", "origin", branchRef+":"+branchRef); err != nil {
				return axi.Failure("pr_push_failed", "could not push the gated Task branch", true, err.Error())
			}
		}
		openedURL := ""
		if task.PRURL == "" {
			openIntent, err = s.startTaskIntent(ctx, db, project.ID, task.ID, "merge --open-pr")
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
			if err := db.FinishIntent(ctx, openIntent.ID, openIntent.ProcessID); err != nil {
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
		if err := s.deliverNotices(ctx, db, project); err != nil && !isHerdrUnavailable(err) {
			return err
		}
		return ctxPrintMerge(out, task, "Run `posse watch` to watch this pull request")
	}
	if mergeIntent == nil {
		return axi.Failure("intent_active", "pull request merge intent was not reserved", true)
	}
	return s.mergePullRequest(out, db, project, cfg, task, userQuote, *mergeIntent)
}

// findOrCreatePullRequest opens or reuses the Task's PR/MR and records it as
// a delivery stewarded by the Lead.
func (s *Service) findOrCreatePullRequest(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Intent, forge repositoryForge, member string, description publishDescription, previousRemoteHead string) (string, bool, error) {
	var prURL string
	var opened bool
	var err error
	if forge.Kind == "gitlab" {
		prURL, opened, err = s.findOrCreateGitLabMR(ctx, db, project, task, intent, forge, member, description, previousRemoteHead)
	} else {
		prURL, opened, err = s.findOrCreateGitHubPullRequest(ctx, db, project, task, intent, forge, member, description, previousRemoteHead)
	}
	if err != nil {
		return prURL, opened, err
	}
	if _, err := db.EnsureDelivery(ctx, task.ID, member, prURL, "publish"); err != nil {
		return prURL, opened, err
	}
	return prURL, opened, nil
}

func (s *Service) findOrCreateGitHubPullRequest(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Intent, forge repositoryForge, member string, description publishDescription, previousRemoteHead string) (prURL string, opened bool, resultErr error) {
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
		if description.expectedURL != "" && (!found || candidateURL != description.expectedURL) {
			return "", false, axi.Failure("scope_pr_mismatch", "the amended Task must update its original open PR", false)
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

func (s *Service) refreshExistingPullRequest(ctx context.Context, db *store.DB, intent store.Intent, project store.Project, task store.Task, forge repositoryForge, prURL, member string, description publishDescription) error {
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
	oldToken, err := adoptedPullRequestBodyToken(ctx, db, task, prURL, existingBody)
	if err != nil {
		return err
	}
	if store.IsNotFound(markerErr) && hasUnownedTokenizedPublishMarkerPair(existingBody) && oldToken == "" {
		return missingPRBodyMarkerError()
	}
	token, err := db.EnsurePRBodyMarker(ctx, task.ID, member, prURL)
	if err != nil {
		return err
	}
	if oldToken != "" {
		existingBody = strings.ReplaceAll(existingBody, publishBodyMarker("start", oldToken), publishBodyMarker("start", token))
		existingBody = strings.ReplaceAll(existingBody, publishBodyMarker("end", oldToken), publishBodyMarker("end", token))
	}
	if description.retainEvidence != nil || description.refreshLegacy {
		nextBody = preserveOmittedPublishBodyFields(existingBody, nextBody, token, description.retainEvidence)
	}
	nextBody, err = refreshPublishBody(existingBody, nextBody, token, description.refreshLegacy)
	if err != nil {
		return err
	}
	if oldToken == "" && existingTitle == title && existingBody == nextBody {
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

// requirePullRequestOwnedByTask accepts a stored marker, this Task's token,
// or a prior token authorized by explicit custody transfer. Unmarked bodies
// fall through to the legacy-template rules.
func requirePullRequestOwnedByTask(ctx context.Context, db *store.DB, task store.Task, prURL, body string, marker store.PRBodyMarker, hasMarker bool) error {
	oldToken, err := adoptedPullRequestBodyToken(ctx, db, task, prURL, body)
	if err != nil {
		return err
	}
	if oldToken != "" {
		return nil
	}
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

func pullRequestHeadMismatch(intent store.Intent, actual, expected string) error {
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

func (s *Service) mergePullRequest(out *axi.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, userQuote string, intent store.Intent) error {
	ctx := out.Context
	if task.GatedSHA == "" || task.PRURL == "" {
		task, _ = db.TaskByID(ctx, project.ID, task.ID)
	}
	if task.GatedSHA == "" || task.PRURL == "" {
		if err := pendingTargetSyncFailure(ctx, db, project, task); err != nil {
			return err
		}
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
		if err := requireSelectedReviewAt(ctx, db, project, cfg, task, task.GatedSHA); err != nil {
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
		confirmed, confirmErr := s.reconcileMergedPullRequest(ctx, db, project, cfg, task, forge, number)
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
	if err := s.requirePRTargetFresh(ctx, db, project, cfg, task, "", task.MergeMode, task.GatedSHA); err != nil {
		return err
	}
	if err := requireGreenObservation(ctx, db, task); err != nil {
		return err
	}
	// Recheck under the merge lock: the forge head is pinned by the merge
	// command, so the newest observation and the selected evidence must name
	// that same gated head immediately before the effect.
	if err := requireGreenObservation(ctx, db, task); err != nil {
		return err
	}
	if err := requireSelectedReviewAt(ctx, db, project, cfg, task, task.GatedSHA); err != nil {
		return err
	}
	if err := s.requirePRTargetFresh(ctx, db, project, cfg, task, "", task.MergeMode, task.GatedSHA); err != nil {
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
			if refreshErr := s.refreshAfterPRMergeRefusal(ctx, db, project, cfg, task, "", mergeErr); refreshErr != nil {
				return refreshErr
			}
			return axi.Failure("pr_merge_failed", "GitLab did not merge the merge request", true, mergeErr.Error())
		}
		confirmed, confirmErr := s.reconcileMergedPullRequest(ctx, db, project, cfg, task, forge, number)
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
			if refreshErr := s.refreshAfterPRMergeRefusal(ctx, db, project, cfg, task, "", mergeErr); refreshErr != nil {
				return refreshErr
			}
			return axi.Failure("pr_merge_failed", "GitHub did not merge the pull request", true, mergeErr.Error())
		}
		confirmed, confirmErr := s.reconcileMergedPullRequest(ctx, db, project, cfg, task, forge, number)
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
	return ctxPrintMerge(out, task, "Run `posse` or `posse watch` to observe the merge")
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

func (s *Service) reconcileMergedPullRequest(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, forge repositoryForge, number int) (bool, error) {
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
	if err := requireSelectedReviewForMerge(ctx, db, project, cfg, task, head, mergeCommit); err != nil {
		return false, err
	}
	observation, err := db.LatestPRObservation(ctx, task.ID)
	if err != nil {
		return false, err
	}
	previous := observation
	observation.State, observation.MergeCommit = "MERGED", mergeCommit
	observation.ObservedAt = time.Now().UnixMilli()
	effect := prObservationEffect(project, task, observation, nil, previous, true)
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

func runOutputStep(ctx context.Context, db *store.DB, intent store.Intent, step, cwd, name string, args ...string) (string, error) {
	if err := db.UpdateIntentStep(ctx, intent.ID, intent.ProcessID, "in_progress:"+step); err != nil {
		return "", err
	}
	crashIntentAt(intent.Command, "before", step)
	output, err := commandOutputArgs(ctx, cwd, name, args...)
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(output))
	}
	if err := db.UpdateIntentStep(ctx, intent.ID, intent.ProcessID, "done:"+step); err != nil {
		return output, err
	}
	crashIntentAt(intent.Command, "after", step)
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
	if task.Type == "change" {
		validation, err := validationSummaryFor(ctx, db, task, member)
		if err != nil {
			return "", "", err
		}
		sections = append(sections, validation.markdown())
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

func (s *Service) pollProjectPullRequests(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool) error {
	return s.pollProjectPullRequestsWithMergedCallback(ctx, db, project, cfg, force, nil)
}

func (s *Service) pollProjectPullRequestsWithMergedCallback(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool, onWorkspaceTaskMerged func()) error {
	if project.IsWorkspace() {
		return s.pollWorkspacePullRequestsAndNotify(ctx, db, project, cfg, force, onWorkspaceTaskMerged)
	}
	targetMoved := false
	if err := s.pollProjectPullRequestsPass(ctx, db, project, cfg, force, &targetMoved, nil); err != nil || !targetMoved {
		return err
	}
	// An open PR whose target advanced during the forge query may have merged
	// or fallen behind. Query again now rather than at the next poll.
	return s.pollProjectPullRequestsPass(ctx, db, project, cfg, true, nil, nil)
}

var errProjectPollClaimHeld = errors.New("project poll claim remained held")

func waitForPRPollRetry(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(50 * time.Millisecond):
		return nil
	}
}

// refreshProjectPullRequests is a forced poll whose result a caller guards
// on. While another poller, such as the Project watch, holds the poll claim,
// its observations may predate this call, so the refresh waits for that poll
// to finish and polls again until ctx ends.
func (s *Service) refreshProjectPullRequests(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	if project.IsWorkspace() {
		return s.pollProjectPullRequests(ctx, db, project, cfg, true)
	}
	for {
		targetMoved, contended := false, false
		if err := s.pollProjectPullRequestsPass(ctx, db, project, cfg, true, &targetMoved, &contended); err != nil {
			return err
		}
		if targetMoved {
			return s.pollProjectPullRequestsPass(ctx, db, project, cfg, true, nil, nil)
		}
		if !contended {
			return nil
		}
		if err := s.waitForPRPollRetry(ctx); err != nil {
			return fmt.Errorf("%w: %w", errProjectPollClaimHeld, err)
		}
	}
}

func (s *Service) reconcileCachedMergeReadiness(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, now time.Time) error {
	if project.IsWorkspace() {
		return nil
	}
	tasks, err := db.Tasks(ctx, project.ID, false)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.PRURL == "" || task.State != store.StateDone && task.State != store.StateMerging {
			continue
		}
		observation, err := db.LatestPRObservation(ctx, task.ID)
		if store.IsNotFound(err) {
			continue
		}
		if err != nil {
			return err
		}
		checks := decodeChecks(observation.Checks)
		if observation.PRURL != task.PRURL || observation.State != "OPEN" || observation.HeadSHA != task.GatedSHA || checks.State != "SUCCESS" || observation.Review == "CHANGES_REQUESTED" || observation.Review == "REVIEW_REQUIRED" || observation.Mergeable != "MERGEABLE" {
			continue
		}
		observation.ObservedAt = now.UnixMilli()
		effect := prObservationEffect(project, task, observation, nil, observation, true)
		if !slices.ContainsFunc(effect.Notices, func(notice store.Notice) bool { return notice.Kind == "merge_ready" }) {
			continue
		}
		gateErr := requireSelectedReviewAt(ctx, db, project, cfg, task, observation.HeadSHA)
		if gateErr == nil {
			gateErr = pendingCandidateFailure(ctx, db, task)
		}
		if gateErr != nil {
			if reviewGateRefusal(gateErr) {
				continue
			}
			if err := recordPRTaskWatchFailure(ctx, db, project, task, fmt.Errorf("merge_ready review gate: %w", gateErr), now); err != nil {
				return err
			}
			continue
		}
		s.annotateMergeReadyNotices(ctx, db, project, task, effect.Notices)
		if _, err := db.RecordPRObservation(ctx, observation, effect, task); err != nil {
			return err
		}
	}
	return nil
}

// pollProjectPullRequestsPass observes every watched PR once. It sets
// targetMoved when an open PR's target advanced during the forge query, and
// contended when another poller held the claim so nothing was observed.
func (s *Service) pollProjectPullRequestsPass(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool, targetMoved, contended *bool) error {
	now := time.Now()
	interval := parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute)
	claim, err := db.ClaimPRPoll(ctx, project.ID, now, interval, force)
	if err != nil {
		return err
	}
	if claim == "" {
		if err := s.reconcileCachedMergeReadiness(ctx, db, project, cfg, now); err != nil {
			return err
		}
		if contended != nil {
			*contended = true
		}
		return nil
	}
	defer releaseProjectPRPollWithRetry(db, project.ID, claim)
	if err := s.processPendingStackedTargetChanges(ctx, db, project, cfg, ""); err != nil {
		return err
	}
	tasks, err := db.Tasks(ctx, project.ID, false)
	if err != nil {
		return err
	}
	watched := make([]store.Task, 0)
	for _, task := range tasks {
		if task.PRURL == "" {
			continue
		}
		previous, previousErr := db.LatestPRObservation(ctx, task.ID)
		if previousErr != nil && !store.IsNotFound(previousErr) {
			return previousErr
		}
		if previousErr == nil && previous.PRURL == task.PRURL && previous.State == "CLOSED" {
			if err := raiseClosedPRDecision(ctx, db, project, task, task.PRURL); err != nil {
				return err
			}
		}
		watched = append(watched, task)
	}
	if len(watched) == 0 {
		if err := s.retrySpecReadyChecks(ctx, db, project, cfg, now); err != nil {
			return err
		}
		return db.RecordPRPollAttempt(ctx, project.ID, now.UnixMilli())
	}
	targets := make([]prWatchTarget, 0, len(watched))
	failedTasks := make(map[int64]error)
	staleBeforeQuery := make(map[int64]bool)
	discardedRefTasks := make(map[int64]bool)
	// One tip per target branch, fetched before the forge query. An OPEN
	// observation is behind only if it lacks this tip: a tip fetched after
	// the query may already contain this PR's own merge.
	targetTips := make(map[string]prTargetFreshness)
	for _, task := range watched {
		var targetTip prTargetFreshness
		requireCurrentTarget := cfg.Defaults.RequireCurrentTarget || taskUsesGreenhouseReviewProvider(task, cfg, "")
		if requireCurrentTarget {
			branch := taskTargetBranch(project, task)
			fetched := false
			if targetTip, fetched = targetTips[branch]; !fetched {
				var fetchErr error
				if targetTip, fetchErr = fetchPRTargetTip(ctx, project.Root, branch); fetchErr != nil {
					failedTasks[task.ID] = fetchErr
					staleBeforeQuery[task.ID] = true
					continue
				}
				targetTips[branch] = targetTip
			}
		}
		headSHA := task.GatedSHA
		if headSHA == "" && task.WorktreePath != "" && task.Branch != "" {
			sandboxAvailable, err := taskSandboxAvailable(ctx, db, task)
			if err != nil {
				return err
			}
			if sandboxAvailable {
				var headErr error
				headSHA, headErr = gitOutput(ctx, task.WorktreePath, "rev-parse", "refs/heads/"+task.Branch)
				if headErr != nil {
					skipped, skipErr := discardedTaskRefNoLongerNeeded(ctx, db, task, headErr)
					if skipErr != nil {
						return skipErr
					}
					discardedRefTasks[task.ID] = skipped
					if !skipped {
						failedTasks[task.ID] = headErr
					}
				}
			}
		}
		if headSHA == "" {
			previous, previousErr := db.LatestPRObservation(ctx, task.ID)
			if previousErr == nil && previous.PRURL == task.PRURL {
				headSHA = previous.HeadSHA
			}
		}
		if headSHA == "" {
			staleBeforeQuery[task.ID] = true
			continue
		}
		if !requireCurrentTarget {
			continue
		}
		freshness, freshnessErr := targetTip.of(ctx, project.Root, headSHA)
		if freshnessErr != nil {
			failedTasks[task.ID] = freshnessErr
			staleBeforeQuery[task.ID] = true
			continue
		}
		if !freshness.Fresh {
			// The target may have advanced because this PR just merged. Defer
			// queuing a sync instruction until GraphQL confirms the PR is open.
			staleBeforeQuery[task.ID] = true
		}
	}
	forge, forgeErr := forgeForRepository(ctx, project.Root, cfg, "")
	globalFailure := ""
	if forgeErr != nil {
		globalFailure = truncate(forgeErr.Error(), 300)
	}
	gitlabTargets := make([]store.Task, 0)
	for _, task := range watched {
		if discardedRefTasks[task.ID] {
			continue
		}
		if forgeErr != nil {
			continue
		}
		_, refErr := forgeReference(task.PRURL, forge)
		if refErr != nil {
			failedTasks[task.ID] = refErr
			continue
		}
		if forge.Kind == "gitlab" {
			gitlabTargets = append(gitlabTargets, task)
		} else {
			targets = append(targets, prWatchTarget{Task: task, Pull: "pr" + strconv.Itoa(task.Seq), SkipChecks: staleBeforeQuery[task.ID]})
		}
	}
	query, targets := pullRequestGraphQLQuery(targets)
	pulls := make(map[int64]*ghPullRequest, len(targets))
	var response ghQueryResponse
	forgeAnswered := false
	if query != "" {
		output, stderr, commandErr := graphQLCommandOutput(ctx, project.Root, query)
		if err := json.Unmarshal([]byte(output), &response); err != nil {
			failure := "invalid GraphQL response: " + err.Error()
			if commandErr != nil {
				failure = truncate(strings.TrimSpace(stderr+" "+commandErr.Error()), 300)
			}
			if _, recordErr := db.RecordPRPoll(ctx, project.ID, now.UnixMilli(), failure); recordErr != nil {
				return recordErr
			}
			return nil
		}
		if commandErr != nil && (len(response.Errors) == 0 || errors.Is(commandErr, context.Canceled) || errors.Is(commandErr, context.DeadlineExceeded)) {
			globalFailure = truncate(strings.TrimSpace(stderr+" "+commandErr.Error()), 300)
		}
		hasRepositoryData := len(response.Data.Repositories) > 0
		forgeAnswered = hasRepositoryData
		if !hasRepositoryData {
			globalFailure = truncate(strings.TrimSpace(globalFailure+" GraphQL response omitted repository data"), 300)
		}
		for _, failure := range response.Errors {
			attributed := false
			if hasRepositoryData && len(failure.Path) > 0 {
				repository, _ := failure.Path[0].(string)
				pull := ""
				if len(failure.Path) > 1 {
					pull, _ = failure.Path[1].(string)
				}
				for _, target := range targets {
					if target.Repository == repository && (pull == "" || target.Pull == pull) {
						failedTasks[target.Task.ID] = errors.New(failure.Message)
						attributed = true
					}
				}
			}
			if !attributed {
				globalFailure = truncate(strings.TrimSpace(globalFailure+" "+failure.Message), 300)
			}
		}
		if hasRepositoryData {
			for _, target := range targets {
				if failedTasks[target.Task.ID] != nil {
					continue
				}
				repositoryData, repositoryExists := response.Data.Repositories[target.Repository]
				if !repositoryExists || len(repositoryData) == 0 || string(repositoryData) == "null" {
					globalFailure = truncate(strings.TrimSpace(globalFailure+" GraphQL response omitted repository alias "+target.Repository), 300)
					continue
				}
				pull, pullErr := response.pullRequest(target)
				if pullErr != nil {
					failedTasks[target.Task.ID] = pullErr
					continue
				}
				pulls[target.Task.ID] = pull
			}
		}
	}
	gitlabObservations := make(map[int64]store.PRObservation)
	gitlabFailures := make(map[int64][]failedCheck)
	for _, task := range gitlabTargets {
		observation, failures, pollErr := gitlabObservationWithChecks(ctx, forge, task, taskTargetBranch(project, task), now.UnixMilli(), !staleBeforeQuery[task.ID])
		if pollErr != nil {
			failedTasks[task.ID] = pollErr
			continue
		}
		gitlabObservations[task.ID] = observation
		gitlabFailures[task.ID] = failures
		forgeAnswered = true
	}
	if globalFailure != "" {
		if _, err := db.RecordPRPoll(ctx, project.ID, now.UnixMilli(), globalFailure); err != nil {
			return err
		}
	} else if len(failedTasks) > 0 && !forgeAnswered {
		if err := db.RecordPRPollAttempt(ctx, project.ID, now.UnixMilli()); err != nil {
			return err
		}
	} else if _, err := db.RecordPRPoll(ctx, project.ID, now.UnixMilli(), ""); err != nil {
		return err
	}
	if forgeErr == nil && forge.Kind != "gitlab" {
		s.recordTargetBranchCIFailures(ctx, db, project, forge, watched, now)
	}
	type pendingObservation struct {
		task       store.Task
		current    store.PRObservation
		failures   []failedCheck
		ciFailures []failedCheck
		previous   store.PRObservation
		hasBefore  bool
	}
	observations := make([]pendingObservation, 0, len(targets))
	type behindPR struct {
		task      store.Task
		freshness prTargetFreshness
		headSHA   string
	}
	behind := []behindPR{}
	moved := false
	// Without the current-target rule, conflicting non-full-pipeline PRs bypass
	// the queue; stale full-pipeline candidates use it to serialize refreshes.
	conflicts := []behindPR{}
	for _, task := range watched {
		if discardedRefTasks[task.ID] {
			continue
		}
		if taskErr := failedTasks[task.ID]; taskErr != nil {
			if strings.Contains(taskErr.Error(), "Could not resolve to a PullRequest") {
				if err := raiseInvalidPRDecision(ctx, db, project, task); err != nil {
					return err
				}
				continue
			}
			if err := recordPRTaskWatchFailure(ctx, db, project, task, taskErr, now); err != nil {
				return err
			}
			continue
		}
		pull := pulls[task.ID]
		if pull == nil && forge.Kind != "gitlab" {
			continue
		}
		previous, previousErr := db.LatestPRObservation(ctx, task.ID)
		hasPrevious := previousErr == nil && previous.PRURL == task.PRURL
		if previousErr != nil && !store.IsNotFound(previousErr) {
			return previousErr
		}
		var observation store.PRObservation
		var failures []failedCheck
		if forge.Kind == "gitlab" {
			observation, failures = gitlabObservations[task.ID], gitlabFailures[task.ID]
		} else {
			if strings.EqualFold(pull.Mergeable, "UNKNOWN") && hasPrevious {
				pull.Mergeable = previous.Mergeable
			}
			observation, failures, err = makePRObservation(project.ID, task, pull, now, taskTargetBranch(project, task))
			if strings.EqualFold(pull.MergeStateStatus, "BEHIND") {
				observation.Mergeable = "BEHIND"
			}
		}
		if observation.Mergeable == "UNKNOWN" && hasPrevious {
			observation.Mergeable = previous.Mergeable
		}
		if err != nil {
			if recordErr := recordPRTaskWatchFailure(ctx, db, project, task, err, now); recordErr != nil {
				return recordErr
			}
			continue
		}
		ciFailures := failures
		retainGreenObservation := false
		requireCurrentTarget := cfg.Defaults.RequireCurrentTarget || taskUsesGreenhouseReviewProvider(task, cfg, "")
		if observation.State == "OPEN" && (requireCurrentTarget || observation.Mergeable == "CONFLICTING" || observation.Mergeable == "BEHIND" || fullPipelineSelected(task, "")) {
			freshness, freshnessErr := inspectPRTargetFreshness(ctx, project.Root, taskTargetBranch(project, task), observation.HeadSHA)
			var beforeQuery prTargetFreshness
			if freshnessErr == nil && !freshness.Fresh && requireCurrentTarget {
				beforeQuery, freshnessErr = targetTips[freshness.Branch].of(ctx, project.Root, observation.HeadSHA)
			}
			if freshnessErr != nil {
				if recordErr := recordPRTaskWatchFailure(ctx, db, project, task, freshnessErr, now); recordErr != nil {
					return recordErr
				}
				continue
			}
			if !freshness.Fresh && !requireCurrentTarget && (observation.Mergeable == "CONFLICTING" || observation.Mergeable == "BEHIND") && !fullPipelineSelected(task, "") {
				conflicts = append(conflicts, behindPR{task: task, freshness: freshness, headSHA: observation.HeadSHA})
			} else if !freshness.Fresh {
				// A target that advanced only during the query may hold this
				// PR's own merge; a later query observes it merged or behind.
				if beforeQuery.Fresh {
					moved = true
				} else {
					// Enter every behind Task before promoting, so the head follows
					// done Signal order rather than poll order.
					if err := db.EnterMergeQueue(ctx, task.ID, "", freshness.Branch, now.UnixMilli()); err != nil {
						return err
					}
					behind = append(behind, behindPR{task: task, freshness: freshness, headSHA: observation.HeadSHA})
					if fullPipelineSelected(task, "") && hasPrevious && previous.HeadSHA == observation.HeadSHA {
						place, placeErr := db.PlaceInMergeQueue(ctx, task.ID, "", freshness.Branch, now.UnixMilli())
						if placeErr != nil {
							return placeErr
						}
						if !place.Head() {
							observation.Checks = previous.Checks
							failures = nil
							retainGreenObservation = true
						}
					}
				}
				if !retainGreenObservation {
					observation.Checks = stalePRChecks()
					failures = nil
				}
			}
		}
		if observation.State == "MERGED" {
			if err := db.DequeueMergeQueue(ctx, task.ID, "", "merged", now.UnixMilli()); err != nil {
				return err
			}
			verified, verifyErr := db.WasVerifiedPRHead(ctx, task.ID, task.PRURL, observation.HeadSHA)
			if verifyErr != nil {
				return verifyErr
			}
			if !verified && task.WorktreePath != "" && task.Branch != "" {
				sandboxAvailable, err := taskSandboxAvailable(ctx, db, task)
				if err != nil {
					return err
				}
				if sandboxAvailable {
					verified = headOnTaskBranch(ctx, task.WorktreePath, task.Branch, observation.HeadSHA)
				}
			}
			if !verified {
				worktree := ""
				sandboxAvailable, err := taskSandboxAvailable(ctx, db, task)
				if err != nil {
					return err
				}
				if sandboxAvailable {
					worktree = task.WorktreePath
				}
				if err := raiseUngatedMergedHeadNotice(ctx, db, project, task, worktree, "", task.PRURL, task.GatedSHA, observation.HeadSHA); err != nil {
					return err
				}
				continue
			}
			if (task.State != store.StateMerging || task.GatedSHA != observation.HeadSHA) && validateWorkerPullRequestWithRemote(ctx, project, task, forge, task.PRURL, observation.HeadSHA, false) != nil {
				err := fmt.Errorf("merged pull request identity could not be verified for %s", task.PRURL)
				if recordErr := recordPRTaskWatchFailure(ctx, db, project, task, err, now); recordErr != nil {
					return recordErr
				}
				continue
			}
		}
		if forge.Kind != "gitlab" && pull.checksRunning() {
			ciFailures = nil
		}
		if len(ciFailures) > 0 {
			// A red head leaves the queue so it cannot block the next entry.
			if err := db.DequeueMergeQueue(ctx, task.ID, "", "checks_failed", now.UnixMilli()); err != nil {
				return err
			}
		}
		observations = append(observations, pendingObservation{task: task, current: observation, failures: failures, ciFailures: ciFailures, previous: previous, hasBefore: hasPrevious})
	}
	if targetMoved != nil {
		*targetMoved = moved
	}
	// A pass that saw a target move cannot order its queue: a deferred PR
	// may belong ahead of the PRs it saw behind. The next pass promotes.
	if moved {
		behind = nil
	}
	for _, pending := range behind {
		if _, err := s.queuePRTargetSyncInstruction(ctx, db, pending.task, "", pending.freshness, pending.headSHA); err != nil {
			return err
		}
	}
	for _, observed := range observations {
		observed.current = preserveMergeRequest(observed.current, observed.previous, observed.hasBefore)
		effect := prObservationEffect(project, observed.task, observed.current, observed.failures, observed.previous, observed.hasBefore)
		// merge_ready tells the Lead to merge, so it waits for the review
		// gate `posse merge` applies to the same head.
		mergeReady := func(notice store.Notice) bool { return notice.Kind == "merge_ready" }
		if slices.ContainsFunc(effect.Notices, mergeReady) {
			gateErr := requireSelectedReviewAt(ctx, db, project, cfg, observed.task, observed.current.HeadSHA)
			if gateErr == nil {
				gateErr = pendingCandidateFailure(ctx, db, observed.task)
			}
			switch {
			case gateErr == nil:
			case reviewGateRefusal(gateErr):
				effect.Notices = slices.DeleteFunc(effect.Notices, mergeReady)
			default:
				// Unrecorded, the observation retries the gate on the next pass.
				if err := recordPRTaskWatchFailure(ctx, db, project, observed.task, fmt.Errorf("merge_ready review gate: %w", gateErr), now); err != nil {
					return err
				}
				continue
			}
		}
		s.annotateMergeReadyNotices(ctx, db, project, observed.task, effect.Notices)
		if observed.current.State == "MERGED" && (!observed.hasBefore || observed.previous.State != "MERGED") {
			if notice, violated := reviewPolicyViolation(ctx, db, project, cfg, observed.task, observed.current); violated {
				effect.Notices = append(effect.Notices, notice)
			}
		}
		if observed.current.State == "MERGED" && observed.hasBefore && observed.previous.PRURL == observed.current.PRURL && observed.previous.State == "MERGED" {
			var exists bool
			if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE task_id=? AND kind='pr_merged' AND data_json=?)`, observed.task.ID, marshalJSON(map[string]any{"url": observed.current.PRURL, "head_sha": observed.current.HeadSHA, "merge_commit": observed.current.MergeCommit})).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				effect.Notices = append(effect.Notices, store.Notice{ProjectID: project.ID, TaskID: observed.task.ID, Kind: "pr_merged", Summary: observed.task.Title + ": pull request merged", DataJSON: marshalJSON(map[string]any{"url": observed.current.PRURL, "head_sha": observed.current.HeadSHA, "merge_commit": observed.current.MergeCommit}), CreatedAt: observed.current.ObservedAt})
			}
		}
		observed.current.Checks = stampNoticedFailures(observed.current, observed.previous, observed.hasBefore, observed.failures, effect)
		recorded, err := db.RecordPRObservation(ctx, observed.current, effect, observed.task)
		if err != nil {
			return err
		}
		if observed.current.State == "OPEN" {
			if err := s.processCIObservation(ctx, db, project, observed.task, observed.current, observed.ciFailures, forge, ""); err != nil {
				return err
			}
			if err := s.refreshPRValidationBlock(ctx, db, project, observed.task, forge, observed.current.PRURL, ""); err != nil {
				if noticeErr := recordPRTaskWatchFailure(ctx, db, project, observed.task, err, now); noticeErr != nil {
					return noticeErr
				}
			}
		}
		if recorded && observed.current.State == "CLOSED" {
			if err := raiseClosedPRDecision(ctx, db, project, observed.task, observed.current.PRURL); err != nil {
				return err
			}
		}
		if recorded && observed.current.State == "MERGED" {
			if _, err := s.syncTaskTarget(ctx, db, project, observed.task); err != nil {
				if noticeErr := recordPRTaskWatchFailure(ctx, db, project, observed.task, err, now); noticeErr != nil {
					return noticeErr
				}
			}
			if _, err := s.syncProjectRoot(ctx, db, project, cfg, true); err != nil {
				if noticeErr := recordPRTaskWatchFailure(ctx, db, project, observed.task, err, now); noticeErr != nil {
					return noticeErr
				}
			}
		}
	}
	for _, pending := range conflicts {
		if err := s.queueConflictTargetSyncInstruction(ctx, db, pending.task, "", pending.freshness, pending.headSHA); err != nil {
			return err
		}
	}
	if err := s.retrySpecReadyChecks(ctx, db, project, cfg, now); err != nil {
		return err
	}
	for _, observed := range observations {
		if observed.current.State != "MERGED" {
			continue
		}
		if err := s.enqueueStackedTargetChanges(ctx, db, project, observed.task, "", taskTargetBranch(project, observed.task)); err != nil {
			return err
		}
	}
	if err := s.processPendingStackedTargetChanges(ctx, db, project, cfg, ""); err != nil {
		return err
	}
	return nil
}

func (s *Service) retrySpecReadyChecks(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, now time.Time) error {
	merged, err := db.TasksInState(ctx, project.ID, store.StateMerged)
	if err != nil {
		return err
	}
	var forge repositoryForge
	var forgeErr error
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
			if noticeErr := recordPRTaskWatchFailure(ctx, db, project, task, err, now); noticeErr != nil {
				return noticeErr
			}
		} else if err := db.MarkSpecReadyChecked(ctx, task.ID); err != nil {
			return err
		}
	}
	return nil
}

// reviewGateRefusal tells the gate's policy answer, such as missing evidence,
// from an operational failure to evaluate it.
func reviewGateRefusal(err error) bool {
	var failure *axi.Error
	return errors.As(err, &failure) && !failure.Retryable
}

// reviewPolicyViolation evaluates the selected evidence for the head the forge
// merged. A merge Posse did not guard still Merges (ADR 0011), but it never gains
// a fabricated pass: the missing evidence is reported as a policy violation.
func reviewPolicyViolation(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, merged store.PRObservation) (store.Notice, bool) {
	err := requireSelectedReviewForMerge(ctx, db, project, cfg, task, merged.HeadSHA, merged.MergeCommit)
	if err == nil {
		return store.Notice{}, false
	}
	code, message := "review_evidence_unverified", err.Error()
	var failure *axi.Error
	if errors.As(err, &failure) {
		code, message = failure.Code, failure.Message
	}
	return store.Notice{
		ProjectID: project.ID, TaskID: task.ID, Kind: "review_policy_violation",
		Summary:   task.Title + ": pull request merged at " + shortSHA(merged.HeadSHA) + " without the selected review evidence: " + truncate(message, 240),
		DataJSON:  marshalJSON(map[string]any{"url": merged.PRURL, "head_sha": merged.HeadSHA, "merge_commit": merged.MergeCommit, "evidence_error": code, "detail": message}),
		CreatedAt: merged.ObservedAt,
	}, true
}

// gh may exit nonzero for a single GraphQL error while still printing usable
// data for the other aliases. Keep stderr separate so it cannot corrupt JSON.
func graphQLCommandOutput(ctx context.Context, root, query string) (string, string, error) {
	timeout := externalCommandTimeoutValue()
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := execgroup.CommandContext(commandCtx, externalCommandPath("gh"), "api", "graphql", "-f", "query="+query)
	command.Dir = root
	command.Env = externalCommandEnvironment("gh")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	if commandCtx.Err() != nil {
		if errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("gh timed out after %s: %w", timeout, context.DeadlineExceeded)
		} else {
			err = commandCtx.Err()
		}
	}
	return stdout.String(), stderr.String(), err
}

func pullRequestGraphQLQuery(targets []prWatchTarget) (string, []prWatchTarget) {
	if len(targets) == 0 {
		return "", nil
	}
	groups := make([]string, 0)
	groupAliases := make(map[string]string)
	groupFields := make(map[string][]string)
	for index := range targets {
		ref, err := pullRequestReferenceFromURL(targets[index].Task.PRURL)
		if err != nil {
			continue
		}
		key := strings.ToLower(ref.Host + "/" + ref.Owner + "/" + ref.Repo)
		repository, found := groupAliases[key]
		if !found {
			repository = "repo" + strconv.Itoa(len(groupAliases)+1)
			groupAliases[key] = repository
			groups = append(groups, repository)
		}
		targets[index].Repository = repository
		checksField := ""
		if !targets[index].SkipChecks {
			checksField = `statusCheckRollup {
    state
    contexts(first: 100) {
      nodes {
        __typename
        ... on CheckRun { databaseId name status conclusion detailsUrl checkSuite { workflowRun { databaseId } } }
        ... on StatusContext { context state targetUrl }
      }
    }
  }`
		}
		groupFields[repository] = append(groupFields[repository], fmt.Sprintf(`%s: pullRequest(number: %d) {
  url state headRefOid baseRefName mergeable mergeStateStatus reviewDecision mergeCommit { oid }
  %s
	}`, targets[index].Pull, ref.Number, checksField))
	}
	rootFields := make([]string, 0, len(groups))
	for _, repository := range groups {
		first := -1
		for index := range targets {
			if targets[index].Repository == repository {
				first = index
				break
			}
		}
		ref, _ := pullRequestReferenceFromURL(targets[first].Task.PRURL)
		rootFields = append(rootFields, fmt.Sprintf(`%s: repository(owner: %s, name: %s) {
%s
}`, repository, strconv.Quote(ref.Owner), strconv.Quote(ref.Repo), strings.Join(groupFields[repository], "\n")))
	}
	return "query {\n" + strings.Join(rootFields, "\n") + "\n}", targets
}

func (response *ghQueryResponse) pullRequest(target prWatchTarget) (*ghPullRequest, error) {
	data, ok := response.Data.Repositories[target.Repository]
	if !ok || len(data) == 0 || string(data) == "null" {
		return nil, fmt.Errorf("GraphQL response omitted repository alias %s", target.Repository)
	}
	var repository map[string]*ghPullRequest
	if err := json.Unmarshal(data, &repository); err != nil {
		return nil, fmt.Errorf("invalid GraphQL repository alias %s: %w", target.Repository, err)
	}
	pull := repository[target.Pull]
	if pull == nil {
		return nil, fmt.Errorf("GraphQL response omitted pull request %s", target.Task.PRURL)
	}
	return pull, nil
}

func recordWorkspacePRTaskWatchFailure(ctx context.Context, db *store.DB, project store.Project, task store.Task, repo, prURL string, cause error, now time.Time) error {
	failure := cause.Error()
	summary := taskDisplayName(task) + " pull request watch for " + repo + " failed three times: " + truncate(failure, 240)
	_, err := db.RecordPRTaskWatchFailure(ctx, project.ID, task.ID, repo, prURL, now.UnixMilli(), failure, summary)
	return err
}

func recordPRTaskWatchFailure(ctx context.Context, db *store.DB, project store.Project, task store.Task, cause error, now time.Time) error {
	failure := cause.Error()
	summary := taskDisplayName(task) + " pull request watch failed three times: " + truncate(failure, 240)
	_, err := db.RecordPRTaskWatchFailure(ctx, project.ID, task.ID, "", task.PRURL, now.UnixMilli(), failure, summary)
	return err
}

func makePRObservation(projectID int64, task store.Task, pull *ghPullRequest, now time.Time, expectedTarget ...string) (store.PRObservation, []failedCheck, error) {
	if pull.URL == "" || pull.HeadRefOID == "" || pull.State == "" {
		return store.PRObservation{}, nil, errors.New("GitHub response omitted pull request state or head SHA")
	}
	if pull.URL != task.PRURL {
		return store.PRObservation{}, nil, errors.New("GitHub response URL does not match the watched pull request")
	}
	if len(expectedTarget) > 0 && strings.EqualFold(pull.State, "MERGED") && pull.BaseRefName != expectedTarget[0] {
		return store.PRObservation{}, nil, fmt.Errorf("GitHub pull request targets %q, expected %q", pull.BaseRefName, expectedTarget[0])
	}
	checks := checkSnapshot{State: strings.ToUpper(pull.StatusCheckRollupState())}
	if checks.State == "" || checks.State == "EXPECTED" || checks.State == "PENDING" || checks.State == "QUEUED" || checks.State == "IN_PROGRESS" || checks.State == "REQUESTED" {
		checks.State = "PENDING"
	}
	for _, node := range pull.checkNodes() {
		typename, _ := node["__typename"].(string)
		name, _ := node["name"].(string)
		if name == "" {
			name, _ = node["context"].(string)
		}
		status, _ := node["state"].(string)
		if status == "" {
			status, _ = node["conclusion"].(string)
		}
		url, _ := node["detailsUrl"].(string)
		if url == "" {
			url, _ = node["targetUrl"].(string)
		}
		failed, cancelled := false, false
		checkRunID, jobID := "", ""
		if typename == "CheckRun" {
			conclusion, _ := node["conclusion"].(string)
			cancelled = strings.EqualFold(conclusion, "CANCELLED")
			failed = oneOfString(strings.ToUpper(conclusion), "FAILURE", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE")
			jobID = forgeIDString(node["databaseId"])
			if suite, ok := node["checkSuite"].(map[string]any); ok {
				if workflow, ok := suite["workflowRun"].(map[string]any); ok {
					checkRunID = forgeIDString(workflow["databaseId"])
				}
			}
			if checkRunID == "" {
				checkRunID = githubActionsRunID(url)
			}
		} else {
			failed = oneOfString(strings.ToUpper(status), "ERROR", "FAILURE")
		}
		if failed {
			checks.Failures = append(checks.Failures, failedCheck{Name: name, URL: url, Cancelled: cancelled, RunID: checkRunID, JobID: jobID})
		}
	}
	if checks.State == "FAILURE" && len(checks.Failures) == 0 {
		checks.Failures = append(checks.Failures, failedCheck{Name: "required check rollup", URL: ""})
	}
	if checks.State == "FAILURE" && allChecksCancelled(checks.Failures) {
		checks.State = "PENDING"
	}
	checks.Running = pull.checksRunning()
	sort.Slice(checks.Failures, func(i, j int) bool {
		if checks.Failures[i].Name == checks.Failures[j].Name {
			return checks.Failures[i].URL < checks.Failures[j].URL
		}
		return checks.Failures[i].Name < checks.Failures[j].Name
	})
	encodedChecks, err := json.Marshal(checks)
	if err != nil {
		return store.PRObservation{}, nil, err
	}
	mergeCommit := ""
	if pull.MergeCommit != nil {
		mergeCommit = pull.MergeCommit.OID
	}
	if strings.EqualFold(pull.State, "MERGED") && mergeCommit == "" {
		return store.PRObservation{}, nil, errors.New("GitHub response omitted the pull request merge commit")
	}
	return store.PRObservation{
		ProjectID: projectID, TaskID: task.ID, PRURL: task.PRURL,
		HeadSHA: pull.HeadRefOID, State: strings.ToUpper(pull.State), Checks: string(encodedChecks),
		Review: strings.ToUpper(pull.ReviewDecision), Mergeable: strings.ToUpper(pull.Mergeable),
		MergeCommit: mergeCommit, ObservedAt: now.UnixMilli(),
	}, checks.Failures, nil
}

func (pull *ghPullRequest) StatusCheckRollupState() string {
	if pull.StatusCheckRollup == nil {
		return "PENDING"
	}
	return pull.StatusCheckRollup.State
}

// checksRunning reports whether any check on the head has not finished. GitHub
// rolls up to FAILURE on the first failed check, so a CI fix round waits until
// the run settles and its instruction names every failed check.
func (pull *ghPullRequest) checksRunning() bool {
	for _, node := range pull.checkNodes() {
		status, _ := node["status"].(string)
		contextState, _ := node["state"].(string)
		if status != "" && !strings.EqualFold(status, "COMPLETED") || strings.EqualFold(contextState, "PENDING") || strings.EqualFold(contextState, "EXPECTED") {
			return true
		}
	}
	return false
}

func (pull *ghPullRequest) checkNodes() []map[string]any {
	if pull.StatusCheckRollup == nil {
		return nil
	}
	return pull.StatusCheckRollup.Contexts.Nodes
}

func prObservationEffect(project store.Project, task store.Task, current store.PRObservation, failures []failedCheck, previous store.PRObservation, hasPrevious bool) store.PRObservationEffect {
	effect := store.PRObservationEffect{}
	newHead := !hasPrevious || previous.HeadSHA != current.HeadSHA
	previousChecks := decodeChecks(previous.Checks)
	checks := decodeChecks(current.Checks)
	addNotice := func(kind, summary string, data any) {
		effect.Notices = append(effect.Notices, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: kind, Summary: summary, DataJSON: marshalJSON(data), CreatedAt: current.ObservedAt})
	}
	switch current.State {
	case "MERGED":
		if !hasPrevious || previous.State != "MERGED" {
			addNotice("pr_merged", task.Title+": pull request merged", map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA, "merge_commit": current.MergeCommit})
		}
		effect.TransitionTo = store.StateMerged
		effect.TransitionNote = "Pull request merged at " + current.MergeCommit
		effect.MergedRef = current.MergeCommit
	case "CLOSED":
		if !hasPrevious || previous.State != "CLOSED" {
			addNotice("pr_closed", task.Title+": pull request closed without merging", map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA})
		}
	case "OPEN":
		// One Notice when the first check of a run fails, and one update when the
		// run settles with a failure set the last Notice did not name; failures
		// that pile up while the run is still going stay quiet.
		noticed := previousChecks.Noticed
		if newHead {
			noticed = nil
		}
		requiredFailures := requiredPRFailures(failures)
		if len(requiredFailures) > 0 && (len(noticed) == 0 || !checks.Running && !sameFailures(noticed, requiredFailures)) {
			addNotice("pr_checks_failed", task.Title+": required checks failed: "+failedCheckNames(requiredFailures)+"; Posse queues the Worker fix (ci_fix_queued), or raises ci_fix_exhausted, and the Lead sends one only after ci_fix_exhausted", map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA, "checks": requiredFailures})
		}
		if current.Review == "CHANGES_REQUESTED" && (newHead || previous.Review != "CHANGES_REQUESTED") {
			addNotice("pr_changes_requested", task.Title+": review requests changes", map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA, "review": current.Review})
		}
		if (current.Mergeable == "CONFLICTING" || current.Mergeable == "BEHIND") && (newHead || previous.Mergeable != current.Mergeable) {
			summary := task.Title + ": pull request conflicts with the Task's frozen target branch"
			if current.Mergeable == "BEHIND" {
				summary = task.Title + ": pull request is behind its target under strict branch protection"
			}
			addNotice("pr_conflict", summary, map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA})
		}
		previousWasReady := hasPrevious && task.GatedSHA != "" && previous.HeadSHA == task.GatedSHA && previousChecks.State == "SUCCESS" && previous.Review != "CHANGES_REQUESTED" && previous.Review != "REVIEW_REQUIRED" && previous.Mergeable == "MERGEABLE"
		withdrawReadiness := func(reason string) {
			if previousWasReady {
				addNotice("merge_readiness_withdrawn", task.Title+": merge readiness withdrawn because "+reason, map[string]any{"url": current.PRURL, "gated_head": task.GatedSHA, "pr_head": current.HeadSHA})
			}
		}
		// A head pushed after the gate, outside `posse publish`, is never merge-ready.
		if task.GatedSHA != "" && current.HeadSHA != task.GatedSHA {
			withdrawReadiness("the PR head moved after the gated head")
			if newHead {
				addNotice("head_discontinuity", headDiscontinuityPRSummary(project, task, current), map[string]any{"url": current.PRURL, "gated_head": task.GatedSHA, "pr_head": current.HeadSHA})
			}
			break
		}
		ready := checks.State == "SUCCESS" && current.Review != "CHANGES_REQUESTED" && current.Review != "REVIEW_REQUIRED" && current.Mergeable == "MERGEABLE"
		if !ready {
			withdrawReadiness("the PR is no longer green and mergeable")
		}
		if ready && !checks.MergeRequested && (task.State == store.StateDone || task.State == store.StateMerging) {
			addNotice("merge_ready", mergeReadySummary(task, current.HeadSHA), map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA})
		}
	}
	return effect
}

func mergeReadySummary(task store.Task, head string) string {
	if plan, err := task.AdmittedPlan(); err == nil && plan != nil && plan.Review == "none" {
		return task.Title + ": pull request checks are ready; merging without review (review: none) for head " + shortSHA(head)
	}
	return task.Title + ": pull request checks and reviews are ready to merge head " + shortSHA(head)
}

func headDiscontinuityPRSummary(project store.Project, task store.Task, current store.PRObservation) string {
	summary := fmt.Sprintf("%s: pull request head %s is not the gated head %s; Posse withholds merge_ready and `posse merge --execute` refuses. Restore %s on the request branch, or have the Worker adopt %s (reset the Task branch to it, publish and signal done) so Posse gates it. Rewrite published history only with `posse publish --rewrite --user-approved \"<User's words>\" \"<summary>\"`, which re-gates the new head", task.Title, current.HeadSHA, task.GatedSHA, task.GatedSHA, current.HeadSHA)
	if project.IsWorkspace() {
		summary += "; it supports single-repository Tasks only, so a workspace Member republishes a descendant of the gated head"
	}
	return summary + "."
}

// stampNoticedFailures records which failures the latest pr_checks_failed
// Notice of this head named, so the settle update compares against the Notice
// and not against a quiet mid-run observation.
func stampNoticedFailures(current store.PRObservation, previous store.PRObservation, hasPrevious bool, failures []failedCheck, effect store.PRObservationEffect) string {
	checks := decodeChecks(current.Checks)
	switch {
	case slices.ContainsFunc(effect.Notices, func(notice store.Notice) bool { return notice.Kind == "pr_checks_failed" }):
		checks.Noticed = requiredPRFailures(failures)
	case hasPrevious && previous.HeadSHA == current.HeadSHA:
		checks.Noticed = decodeChecks(previous.Checks).Noticed
	}
	return marshalJSON(checks)
}

func allChecksCancelled(checks []failedCheck) bool {
	return len(checks) > 0 && !slices.ContainsFunc(checks, func(check failedCheck) bool { return !check.Cancelled })
}

func requiredPRFailures(checks []failedCheck) []failedCheck {
	required := make([]failedCheck, 0, len(checks))
	for _, check := range checks {
		if !check.Cancelled {
			required = append(required, check)
		}
	}
	return required
}

func sameFailures(left, right []failedCheck) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func preserveMergeRequest(current, previous store.PRObservation, hasPrevious bool) store.PRObservation {
	if hasPrevious && current.State == "OPEN" && current.HeadSHA == previous.HeadSHA && decodeChecks(previous.Checks).MergeRequested {
		checks := decodeChecks(current.Checks)
		checks.MergeRequested = true
		current.Checks = marshalJSON(checks)
	}
	return current
}

func decodeChecks(value string) checkSnapshot {
	var checks checkSnapshot
	_ = json.Unmarshal([]byte(value), &checks)
	return checks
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

func failedCheckNames(failures []failedCheck) string {
	names := make([]string, 0, len(failures))
	for _, failure := range failures {
		name := failure.Name
		if failure.URL != "" {
			name += " (" + failure.URL + ")"
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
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
