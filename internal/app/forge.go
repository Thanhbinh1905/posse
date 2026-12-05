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
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

// repositoryForge is resolved for each repository, never once for a workspace.
type repositoryForge struct{ Kind, Host, Path, Root string }

func forgeForRepository(ctx context.Context, root string, cfg config.Config, member string) (repositoryForge, error) {
	forge, _, err := resolveForgeForRepository(ctx, root, cfg, member)
	return forge, err
}

func resolveForgeForRepository(ctx context.Context, root string, cfg config.Config, member string) (repositoryForge, *forgeProbeOutcome, error) {
	return resolveForgeForRepositoryWithCache(ctx, root, cfg, member, true)
}

func resolveForgeForRepositoryFresh(ctx context.Context, root string, cfg config.Config, member string) (repositoryForge, *forgeProbeOutcome, error) {
	return resolveForgeForRepositoryWithCache(ctx, root, cfg, member, false)
}

func resolveForgeForRepositoryWithCache(ctx context.Context, root string, cfg config.Config, member string, useCache bool) (repositoryForge, *forgeProbeOutcome, error) {
	remote, err := gitOutput(ctx, root, "config", "--get", "remote.origin.url")
	if err != nil {
		return repositoryForge{}, nil, err
	}
	host, path, err := remoteRepository(remote)
	if err != nil {
		return repositoryForge{}, nil, axi.Failure("pr_origin_invalid", err.Error(), false)
	}
	forge := repositoryForge{Host: host, Path: path, Root: root}
	mode := repositoryForgeMode(cfg, member, host)
	if mode != "auto" {
		forge.Kind = mode
		return forge, nil, nil
	}
	var probe forgeProbeOutcome
	if useCache {
		probe, err = cachedForgeProbe(ctx, root, host, cfg, mode)
	} else {
		probe, err = runForgeProbe(ctx, root, host, mode)
	}
	if err != nil {
		return forge, &probe, err
	}
	forge.Kind, err = detectRepositoryForge(probe, cfg, member, host)
	return forge, &probe, err
}

func repositoryForgeName(cfg config.Config, member string) string {
	if member != "" {
		return member
	}
	return cfg.ProjectName
}

func repositoryForgeKey(cfg config.Config, member string) string {
	name := repositoryForgeName(cfg, member)
	if name == "" {
		name = "<repository>"
	}
	return "repositories." + name + ".forge"
}

func repositoryForgeMode(cfg config.Config, member, host string) string {
	kind := cfg.Defaults.LegacyForge
	if override := cfg.Repositories[repositoryForgeName(cfg, member)].Forge; override != "" {
		kind = override
	}
	if kind == "github" || kind == "gitlab" {
		return kind
	}
	switch host {
	case "github.com":
		return "github"
	case "gitlab.com":
		return "gitlab"
	default:
		return "auto"
	}
}

func detectRepositoryForge(probe forgeProbeOutcome, cfg config.Config, member, host string) (string, error) {
	key := repositoryForgeKey(cfg, member)
	scope := "the Project config"
	if cfg.ProjectName != "" {
		scope = "the " + cfg.ProjectName + " Project config"
	}
	override := "Set `" + key + "` to github or gitlab in " + scope + "."
	switch {
	case probe.GitLabAuthenticated && probe.GitHubAuthenticated:
		return "", axi.Failure("pr_forge_ambiguous", "origin host is authenticated with both gh and glab: "+host+"; choose a forge with "+key, false, override)
	case probe.GitLabAuthenticated:
		return "gitlab", nil
	case probe.GitHubAuthenticated:
		return "github", nil
	case probe.anyTimedOut():
		return "", axi.Failure("pr_forge_probe_timeout", "forge CLI timed out for host "+host+"; override detection with "+key, true, "Check forge CLI connectivity and authentication for this host.", override)
	default:
		return "", axi.Failure("pr_forge_unknown", "origin host has no configured forge: "+host+"; set "+key+" or authenticate gh or glab for this host", false, "Authenticate gh or glab for "+host+", or select the forge explicitly.", override)
	}
}

func forgeProbeTimeoutError(host string) error {
	return axi.Failure("pr_forge_probe_timeout", "forge CLI timed out for host "+host, true, "Check forge CLI connectivity and authentication for this host")
}

func validateForgeMergeMethod(forge repositoryForge, cfg config.Config) error {
	if forge.Kind == "gitlab" && cfg.Defaults.MergeMethod == "rebase" {
		return axi.Failure("pr_merge_method_unsupported", "GitLab cannot use defaults.merge_method = rebase for pushed Task branches", false, "Set defaults.merge_method to squash or merge for this Project")
	}
	return nil
}

func remoteRepository(value string) (string, string, error) {
	remote := strings.TrimSpace(value)
	var host, path string
	if strings.Contains(remote, "://") {
		parsed, err := url.Parse(remote)
		if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "https" && parsed.Scheme != "ssh") {
			return "", "", errors.New("origin must use HTTPS or SSH")
		}
		host, path = parsed.Hostname(), parsed.Path
	} else {
		if at := strings.LastIndex(remote, "@"); at >= 0 {
			remote = remote[at+1:]
		}
		parts := strings.SplitN(remote, ":", 2)
		if len(parts) != 2 {
			return "", "", errors.New("origin must use HTTPS, SSH or SCP syntax")
		}
		host, path = parts[0], parts[1]
	}
	path = strings.Trim(strings.TrimSuffix(path, ".git"), "/")
	if host == "" || path == "" || strings.Contains(path, "..") || strings.ContainsAny(path, "?#") {
		return "", "", errors.New("invalid origin repository")
	}
	return strings.ToLower(host), path, nil
}

func forgeReference(value string, forge repositoryForge) (int, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "https" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || !strings.EqualFold(parsed.Host, forge.Host) {
		return 0, errors.New("pull request URL has a different host or is not HTTPS")
	}
	prefix := "/" + forge.Path
	suffix := strings.TrimPrefix(parsed.EscapedPath(), prefix)
	if !strings.HasPrefix(parsed.EscapedPath(), prefix+"/") {
		return 0, errors.New("pull request repository differs from origin")
	}
	marker := "/pull/"
	if forge.Kind == "gitlab" {
		marker = "/-/merge_requests/"
	}
	if !strings.HasPrefix(suffix, marker) {
		return 0, errors.New("invalid pull request URL path")
	}
	n, err := strconv.Atoi(strings.TrimPrefix(suffix, marker))
	if err != nil || n < 1 {
		return 0, errors.New("invalid pull request number")
	}
	return n, nil
}

func gitlabAPI(ctx context.Context, forge repositoryForge, endpoint string) (string, error) {
	return commandOutputArgs(ctx, forge.Root, "glab", "api", "--hostname", forge.Host, "projects/"+url.PathEscape(forge.Path)+"/"+endpoint)
}

func gitlabMR(ctx context.Context, forge repositoryForge, number int) (gitlabMergeRequest, error) {
	output, err := gitlabAPI(ctx, forge, "merge_requests/"+strconv.Itoa(number))
	if err != nil {
		return gitlabMergeRequest{}, fmt.Errorf("glab MR view: %w: %s", err, output)
	}
	var mr gitlabMergeRequest
	if err := json.Unmarshal([]byte(output), &mr); err != nil {
		return mr, err
	}
	return mr, nil
}

// Keeps GitLab REST shape at the forge boundary.
type gitlabMergeRequest struct {
	WebURL            string `json:"web_url"`
	Title             string `json:"title"`
	Description       string `json:"description"`
	State             string `json:"state"`
	SHA               string `json:"sha"`
	SourceBranch      string `json:"source_branch"`
	TargetBranch      string `json:"target_branch"`
	SourceProjectID   int64  `json:"source_project_id"`
	TargetProjectID   int64  `json:"target_project_id"`
	MergeStatus       string `json:"detailed_merge_status"`
	LegacyMergeStatus string `json:"merge_status"`
	MergeCommitSHA    string `json:"merge_commit_sha"`
	SquashCommitSHA   string `json:"squash_commit_sha"`
	HasConflicts      bool   `json:"has_conflicts"`
	HeadPipeline      *struct {
		ID     int64  `json:"id"`
		Status string `json:"status"`
		WebURL string `json:"web_url"`
	} `json:"head_pipeline"`
}

func (s *Service) findOrCreateGitLabMR(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Intent, forge repositoryForge, member string, description publishDescription, previousRemoteHead string) (string, bool, error) {
	endpoint := "projects/" + url.PathEscape(forge.Path) + "/merge_requests?state=opened&source_branch=" + url.QueryEscape(task.Branch) + "&per_page=100"
	pollCtx, cancel := context.WithTimeout(ctx, openPullRequestHeadTimeout)
	defer cancel()
	foundOpenMR, lastHeadLagging := false, false
	var lastHead string
	delay := openPullRequestHeadInitialWait
	for {
		output, err := runOutputStep(pollCtx, db, intent, "pr.lookup", forge.Root, "glab", "api", "--hostname", forge.Host, endpoint)
		if err != nil {
			if pollCtx.Err() != nil {
				if ctx.Err() != nil {
					return "", false, ctx.Err()
				}
				if foundOpenMR && lastHeadLagging {
					return "", false, pullRequestHeadLagTimeout(lastHead, task.GatedSHA)
				}
				if foundOpenMR {
					return "", false, pullRequestHeadMismatch(intent, lastHead, task.GatedSHA)
				}
			}
			return "", false, axi.Failure("pr_list_failed", "could not list GitLab merge requests", true, err.Error())
		}
		var existing []gitlabMergeRequest
		if err := json.Unmarshal([]byte(output), &existing); err != nil {
			return "", false, err
		}
		matched := false
		for _, mr := range existing {
			if mr.SourceBranch != task.Branch || mr.SourceProjectID == 0 || mr.SourceProjectID != mr.TargetProjectID {
				continue // A fork's branch (or an unidentified source) is not this Project's Worker branch.
			}
			if mr.TargetBranch != taskTargetBranch(project, task) {
				return "", false, pullRequestTargetMismatch(mr.WebURL, mr.TargetBranch, taskTargetBranch(project, task))
			}
			if description.expectedURL != "" && mr.WebURL != description.expectedURL {
				continue
			}
			matched = true
			foundOpenMR = true
			lastHead = mr.SHA
			if mr.SHA == task.GatedSHA {
				if _, err := forgeReference(mr.WebURL, forge); err != nil {
					return "", false, err
				}
				if err := validateWorkerPullRequest(ctx, project, task, forge, mr.WebURL, task.GatedSHA); err != nil {
					return "", false, err
				}
				if description.summary != "" {
					if err := s.refreshExistingPullRequest(ctx, db, intent, project, task, forge, mr.WebURL, member, description); err != nil {
						return "", false, err
					}
				}
				return mr.WebURL, false, nil
			}
			lastHeadLagging = previousRemoteHead != "" && mr.SHA == previousRemoteHead
			if lastHeadLagging && intent.Command == "publish" {
				if _, err := db.WasPublishPrePushHead(pollCtx, task.ID, member, mr.WebURL, mr.SHA); err != nil {
					return "", false, err
				}
			}
			if !lastHeadLagging && previousRemoteHead != "" {
				lastHeadLagging, err = db.WasVerifiedPRHead(pollCtx, task.ID, mr.WebURL, mr.SHA)
				if err != nil {
					return "", false, err
				}
			}
			if !lastHeadLagging && intent.Command == "publish" {
				lastHeadLagging, err = db.WasPublishPrePushHead(pollCtx, task.ID, member, mr.WebURL, mr.SHA)
				if err != nil {
					return "", false, err
				}
			}
			if !lastHeadLagging {
				return "", false, pullRequestHeadMismatch(intent, mr.SHA, task.GatedSHA)
			}
			break
		}
		if !matched {
			if description.expectedURL != "" {
				return "", false, axi.Failure("scope_pr_mismatch", "the amended Task must update its original open MR", false)
			}
			if !foundOpenMR {
				break
			}
			lastHeadLagging = false
		}
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-pollCtx.Done():
			timer.Stop()
			if ctx.Err() != nil {
				return "", false, ctx.Err()
			}
			if foundOpenMR && lastHeadLagging {
				return "", false, pullRequestHeadLagTimeout(lastHead, task.GatedSHA)
			}
			if foundOpenMR {
				return "", false, pullRequestHeadMismatch(intent, lastHead, task.GatedSHA)
			}
			return "", false, axi.Failure("pr_list_failed", "timed out while looking for an existing GitLab merge request", true)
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
	created, err := runOutputStep(ctx, db, intent, "pr.create", forge.Root, "glab", "mr", "create", "--repo", "https://"+forge.Host+"/"+forge.Path, "--source-branch", task.Branch, "--target-branch", taskTargetBranch(project, task), "--title", title, "--description", managedPublishBody(body, token), "--yes")
	if err != nil {
		return "", false, axi.Failure("pr_create_failed", "could not create GitLab merge request", true, err.Error())
	}
	for _, line := range strings.Fields(created) {
		if _, err := forgeReference(line, forge); err == nil {
			if err := db.BindPRBodyMarker(ctx, task.ID, member, line, token); err != nil {
				return "", false, err
			}
			return line, true, nil
		}
	}
	return "", false, axi.Failure("pr_create_failed", "glab returned no merge request URL", true, created)
}

func gitlabMergedCommit(mr gitlabMergeRequest) string {
	if mr.MergeCommitSHA != "" {
		return mr.MergeCommitSHA
	}
	if mr.SquashCommitSHA != "" {
		return mr.SquashCommitSHA
	}
	if strings.EqualFold(mr.State, "merged") {
		return mr.SHA
	}
	return ""
}

func gitlabObservation(ctx context.Context, forge repositoryForge, task store.Task, expectedTarget string, now int64) (store.PRObservation, []failedCheck, error) {
	return gitlabObservationWithChecks(ctx, forge, task, expectedTarget, now, true)
}

func gitlabObservationWithChecks(ctx context.Context, forge repositoryForge, task store.Task, expectedTarget string, now int64, includeChecks bool) (store.PRObservation, []failedCheck, error) {
	number, err := forgeReference(task.PRURL, forge)
	if err != nil {
		return store.PRObservation{}, nil, err
	}
	mr, err := gitlabMR(ctx, forge, number)
	if err != nil {
		return store.PRObservation{}, nil, err
	}
	if mr.WebURL != task.PRURL || mr.SHA == "" {
		return store.PRObservation{}, nil, errors.New("GitLab MR URL or head SHA mismatch")
	}
	state := map[string]string{"opened": "OPEN", "merged": "MERGED", "closed": "CLOSED"}[mr.State]
	if mr.MergeStatus == "" {
		mr.MergeStatus = mr.LegacyMergeStatus
	}
	if state == "" {
		return store.PRObservation{}, nil, fmt.Errorf("unknown GitLab MR state %q", mr.State)
	}
	if state == "MERGED" && mr.TargetBranch != expectedTarget {
		return store.PRObservation{}, nil, fmt.Errorf("GitLab MR targets %q, expected %q", mr.TargetBranch, expectedTarget)
	}
	checks := checkSnapshot{State: "PENDING"}
	if includeChecks {
		checks.State = "SUCCESS"
		if state == "OPEN" && mr.MergeStatus != "mergeable" {
			checks.State = "PENDING"
		}
	}
	if includeChecks && mr.HeadPipeline != nil {
		switch mr.HeadPipeline.Status {
		case "success":
			// Mergeability still controls merge_ready below.
		case "running", "pending", "created", "waiting_for_resource", "preparing", "manual", "scheduled":
			checks.State = "PENDING"
		case "failed", "canceled", "cancelled", "skipped":
			checks.State = "FAILURE"
			pipelineID := strconv.FormatInt(mr.HeadPipeline.ID, 10)
			if mr.HeadPipeline.ID == 0 {
				pipelineID = gitlabPipelineID(mr.HeadPipeline.WebURL)
			}
			checks.Failures = []failedCheck{{Name: "pipeline", URL: mr.HeadPipeline.WebURL, Cancelled: oneOfString(mr.HeadPipeline.Status, "canceled", "cancelled"), RunID: pipelineID}}
		default:
			checks.State = "PENDING"
		}
	}
	output := ""
	if state == "OPEN" {
		output, err = gitlabAPI(ctx, forge, "merge_requests/"+strconv.Itoa(number)+"/approvals")
	}
	if err != nil {
		return store.PRObservation{}, nil, err
	}
	var approvals struct {
		Approved      bool  `json:"approved"`
		ApprovedBy    []any `json:"approved_by"`
		ApprovalsLeft int   `json:"approvals_left"`
	}
	if state == "OPEN" {
		if err := json.Unmarshal([]byte(output), &approvals); err != nil {
			return store.PRObservation{}, nil, err
		}
	}
	review := "APPROVED"
	if !approvals.Approved && (approvals.ApprovalsLeft > 0 || mr.MergeStatus == "not_approved") {
		review = "REVIEW_REQUIRED"
	}
	if mr.MergeStatus == "discussions_not_resolved" {
		review = "CHANGES_REQUESTED"
	}
	if checks.State == "FAILURE" && allChecksCancelled(checks.Failures) {
		checks.State = "PENDING"
	}
	mergeable := "UNKNOWN"
	if mr.HasConflicts || mr.MergeStatus == "conflict" {
		mergeable = "CONFLICTING"
	} else if mr.MergeStatus == "mergeable" {
		mergeable = "MERGEABLE"
	}
	encoded := marshalJSON(checks)
	commit := gitlabMergedCommit(mr)
	return store.PRObservation{ProjectID: task.ProjectID, TaskID: task.ID, PRURL: task.PRURL, HeadSHA: mr.SHA, State: state, Checks: encoded, Review: review, Mergeable: mergeable, MergeCommit: commit, ObservedAt: now}, checks.Failures, nil
}
