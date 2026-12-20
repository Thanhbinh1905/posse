package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	"github.com/thanhbinh1905/posse/internal/store"
)

// The PR watch reads every open delivery of a Project with one GraphQL request
// per repository (one API call per merge request on GitLab), stores one row
// per delivery and raises Notices once per PR and head. For `pr` delivery the
// first failed-checks Notice of a head also queues one message to the Worker.

type ghBranchProtectionRule struct {
	Pattern                     string   `json:"pattern"`
	RequiredStatusCheckContexts []string `json:"requiredStatusCheckContexts"`
	RequiredStatusChecks        []struct {
		Context string `json:"context"`
	} `json:"requiredStatusChecks"`
}

type ghRepository struct {
	PullRequests                  map[string]*ghPullRequest
	BranchProtectionRulesReported bool
	BranchRulesTruncated          bool
	BranchProtectionRules         struct {
		Nodes []ghBranchProtectionRule `json:"nodes"`
	}
}

func (r *ghRepository) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if raw, ok := fields["branchProtectionRules"]; ok && string(raw) != "null" {
		r.BranchProtectionRulesReported = true
		if err := json.Unmarshal(raw, &r.BranchProtectionRules); err != nil {
			return err
		}
		var connection struct {
			PageInfo struct {
				HasNextPage bool `json:"hasNextPage"`
			} `json:"pageInfo"`
		}
		if err := json.Unmarshal(raw, &connection); err != nil {
			return err
		}
		r.BranchRulesTruncated = connection.PageInfo.HasNextPage
	}
	r.PullRequests = make(map[string]*ghPullRequest)
	for key, raw := range fields {
		if strings.HasPrefix(key, "pr") {
			var pull ghPullRequest
			if err := json.Unmarshal(raw, &pull); err != nil {
				return err
			}
			r.PullRequests[key] = &pull
		}
	}
	return nil
}

type ghPullRequest struct {
	URL               string                `json:"url"`
	State             string                `json:"state"`
	HeadRefOID        string                `json:"headRefOid"`
	BaseRefName       string                `json:"baseRefName"`
	Mergeable         string                `json:"mergeable"`
	MergeStateStatus  string                `json:"mergeStateStatus"`
	ReviewDecision    string                `json:"reviewDecision"`
	MergeCommit       *struct{ OID string } `json:"mergeCommit"`
	StatusCheckRollup *struct {
		State    string `json:"state"`
		Contexts struct {
			Nodes []map[string]any `json:"nodes"`
		} `json:"contexts"`
	} `json:"statusCheckRollup"`
}

type failedCheck struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type checkSnapshot struct {
	State    string        `json:"state"`
	Running  bool          `json:"running,omitempty"`
	NoChecks bool          `json:"no_checks,omitempty"`
	NoCI     bool          `json:"no_ci,omitempty"`
	Failures []failedCheck `json:"failures"`
}

const noCISettleWindow = 10 * time.Second

// watchedPR is one open delivery: a repository Project's Task, or one member
// of a workspace Task seen as its own Task.
type watchedPR struct {
	task    store.Task
	project store.Project
	repo    string
	members []memberMerge
}

func (s *Service) pollProjectPullRequests(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool) error {
	return s.pollPullRequests(ctx, db, project, cfg, force, nil)
}

func (s *Service) refreshProjectPullRequests(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	return s.pollPullRequests(ctx, db, project, cfg, true, nil)
}

func (s *Service) pollPullRequests(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, force bool, onMemberMerged func(repo string)) error {
	now := time.Now()
	if !force && !s.prPollDue(fmt.Sprintf("pr:%d", project.ID), parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute)) {
		return nil
	}
	watched, err := watchedPullRequests(ctx, db, project)
	if err != nil {
		return err
	}
	var failures []string
	mergedAny := false
	for _, group := range groupPullRequests(watched) {
		merged, groupFailures := s.pollPullRequestGroup(ctx, db, project, cfg, group, now, onMemberMerged)
		failures = append(failures, groupFailures...)
		mergedAny = mergedAny || merged
	}
	if mergedAny {
		if _, err := s.syncProjectRoot(ctx, db, project, cfg, true); err != nil {
			failures = append(failures, err.Error())
		}
	}
	if err := s.raiseMergeReady(ctx, db, project); err != nil {
		failures = append(failures, err.Error())
	}
	_, err = db.RecordPRPoll(ctx, project.ID, now.UnixMilli(), truncate(strings.Join(failures, "; "), 300))
	return err
}

func groupPullRequests(watched []watchedPR) [][]watchedPR {
	index := map[string]int{}
	var groups [][]watchedPR
	for _, pr := range watched {
		key := pr.repo + "\x00" + pr.project.Root
		if ref, err := pullRequestReferenceFromURL(pr.task.PRURL); err == nil {
			key += "\x00" + strings.ToLower(ref.Host+"/"+ref.Owner+"/"+ref.Repo)
		}
		position, found := index[key]
		if !found {
			position = len(groups)
			index[key] = position
			groups = append(groups, nil)
		}
		groups[position] = append(groups[position], pr)
	}
	return groups
}

// pollPullRequestGroup reads and records one repository's deliveries. It
// reports whether one merged without onMemberMerged, and what failed.
func (s *Service) pollPullRequestGroup(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, group []watchedPR, now time.Time, onMemberMerged func(repo string)) (bool, []string) {
	observations, failures := s.observePullRequests(ctx, db, project, cfg, group, now)
	mergedAny := false
	for index, observation := range observations {
		if observation == nil {
			continue
		}
		merged, err := s.applyPRObservation(ctx, db, project, group[index], *observation, onMemberMerged)
		if err != nil {
			failures = append(failures, group[index].task.PRURL+": "+err.Error())
		}
		mergedAny = mergedAny || merged
	}
	return mergedAny, failures
}

func watchedPullRequests(ctx context.Context, db *store.DB, project store.Project) ([]watchedPR, error) {
	tasks, err := db.Tasks(ctx, project.ID, false)
	if err != nil {
		return nil, err
	}
	var watched []watchedPR
	for _, task := range tasks {
		if task.Merged() {
			continue
		}
		if project.Kind == store.ProjectKindRepo {
			if task.PRURL != "" {
				watched = append(watched, watchedPR{task: task, project: project})
			}
			continue
		}
		members, err := workspaceMembers(ctx, db, project, task)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			if member.repo.PRURL != "" && member.repo.State != store.TaskRepoMerged {
				watched = append(watched, watchedPR{task: member.task, project: member.project, repo: member.repo.Repo, members: members})
			}
		}
	}
	return watched, nil
}

// observePullRequests reads one repository's deliveries. A nil observation
// means that delivery was not read; its failure is in the returned list.
func (s *Service) observePullRequests(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, group []watchedPR, now time.Time) ([]*store.PRObservation, []string) {
	observations := make([]*store.PRObservation, len(group))
	forge, err := forgeForRepository(ctx, group[0].project.Root, cfg, group[0].repo)
	if err != nil {
		return observations, []string{err.Error()}
	}
	var failures []string
	if forge.Kind == "gitlab" {
		for index, pr := range group {
			observation, err := gitlabObservationWithChecks(ctx, forge, pr.task, taskTargetBranch(pr.project, pr.task), now.UnixMilli())
			if err != nil {
				failures = append(failures, pr.task.PRURL+": "+err.Error())
				continue
			}
			observations[index] = &observation
		}
		return observations, failures
	}
	ref, err := pullRequestReferenceFromURL(group[0].task.PRURL)
	if err != nil {
		return observations, []string{err.Error()}
	}
	fields := make([]string, 0, len(group))
	for _, pr := range group {
		number, err := forgeReference(pr.task.PRURL, forge)
		if err != nil {
			failures = append(failures, err.Error())
			continue
		}
		fields = append(fields, fmt.Sprintf(`pr%d: pullRequest(number: %d) { url state headRefOid baseRefName mergeable mergeStateStatus reviewDecision mergeCommit { oid }
    statusCheckRollup { state contexts(first: 100) { nodes { __typename ... on CheckRun { name status conclusion detailsUrl } ... on StatusContext { context state targetUrl } } } } }`, pr.task.Seq, number))
	}
	if len(fields) == 0 {
		return observations, failures
	}
	query := fmt.Sprintf("query {\n  repo1: repository(owner: %s, name: %s) {\n    %s\n    branchProtectionRules(first: 100) { nodes { pattern requiredStatusCheckContexts requiredStatusChecks { context } } pageInfo { hasNextPage } }\n  }\n}", strconv.Quote(ref.Owner), strconv.Quote(ref.Repo), strings.Join(fields, "\n    "))
	output, stderr, commandErr := graphQLCommandOutput(ctx, group[0].project.Root, ref.Host, query)
	var response struct {
		Data struct {
			Repository ghRepository `json:"repo1"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
			Path    []any  `json:"path"`
		} `json:"errors"`
	}
	if err := json.Unmarshal([]byte(output), &response); err != nil || response.Data.Repository.PullRequests == nil && len(response.Errors) == 0 {
		failure := "invalid GraphQL response"
		if commandErr != nil {
			failure = strings.TrimSpace(stderr + " " + commandErr.Error())
		}
		return observations, append(failures, failure)
	}
	if commandErr != nil && len(response.Errors) == 0 {
		failures = append(failures, strings.TrimSpace(stderr+" "+commandErr.Error()))
	}
	for _, failure := range response.Errors {
		index := -1
		if len(failure.Path) > 1 {
			alias, _ := failure.Path[1].(string)
			for candidate, pr := range group {
				if alias == "pr"+strconv.Itoa(pr.task.Seq) {
					index = candidate
				}
			}
		}
		if index >= 0 && strings.Contains(failure.Message, "Could not resolve to a PullRequest") {
			task := group[index].task
			if _, err := db.RaiseNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "pr_closed", Summary: task.Title + ": the recorded URL " + task.PRURL + " is not a pull request", DataJSON: `{}`, CreatedAt: currentTime()}, "invalid:"+task.PRURL); err != nil {
				failures = append(failures, err.Error())
			}
			continue
		}
		failures = append(failures, failure.Message)
	}
	for index, pr := range group {
		pull := response.Data.Repository.PullRequests["pr"+strconv.Itoa(pr.task.Seq)]
		if pull == nil {
			continue
		}
		target := taskTargetBranch(pr.project, pr.task)
		noRequiredChecks := response.Data.Repository.BranchProtectionRulesReported && !response.Data.Repository.BranchRulesTruncated && !requiredChecksForBranch(response.Data.Repository.BranchProtectionRules.Nodes, pull.BaseRefName)
		observation, err := makePRObservation(pr.task, pull, now, target)
		if err == nil && noRequiredChecks {
			var previous store.PRObservation
			var previousErr error
			if pr.repo == "" {
				previous, previousErr = db.LatestPRObservation(ctx, pr.task.ID)
			} else {
				previous, previousErr = db.LatestMemberPRObservation(ctx, pr.task.ID, pr.repo)
			}
			if previousErr == nil && previous.HeadSHA == observation.HeadSHA {
				previousChecks := decodeChecks(previous.Checks)
				checks := decodeChecks(observation.Checks)
				if previousChecks.NoChecks && checks.NoChecks && now.Sub(time.UnixMilli(previous.ObservedAt)) >= noCISettleWindow {
					checks.State, checks.NoCI = "SUCCESS", true
					observation.Checks = marshalJSON(checks)
				}
			}
		}
		if err != nil {
			failures = append(failures, pr.task.PRURL+": "+err.Error())
			continue
		}
		observations[index] = &observation
	}
	return observations, failures
}

// gh may exit nonzero for a single GraphQL error while still printing usable
// data for the other aliases. Keep stderr separate so it cannot corrupt JSON.
func graphQLCommandOutput(ctx context.Context, root, host, query string) (string, string, error) {
	timeout := externalCommandTimeoutValue()
	commandCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := execgroup.CommandContext(commandCtx, externalCommandPath("gh"), "api", "graphql", "--hostname", host, "-f", "query="+query)
	command.Dir = root
	command.Env = externalCommandEnvironment("gh")
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	if errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("gh timed out after %s: %w", timeout, context.DeadlineExceeded)
	}
	return stdout.String(), stderr.String(), err
}

func requiredChecksForBranch(rules []ghBranchProtectionRule, branch string) bool {
	for _, rule := range rules {
		matched, err := path.Match(rule.Pattern, branch)
		if err != nil || matched && (len(rule.RequiredStatusCheckContexts) > 0 || len(rule.RequiredStatusChecks) > 0) {
			return true
		}
	}
	return false
}

func makePRObservation(task store.Task, pull *ghPullRequest, now time.Time, expectedTarget string) (store.PRObservation, error) {
	if pull.URL == "" || pull.HeadRefOID == "" || pull.State == "" {
		return store.PRObservation{}, errors.New("GitHub response omitted pull request state or head SHA")
	}
	if pull.URL != task.PRURL {
		return store.PRObservation{}, errors.New("GitHub response URL does not match the watched pull request")
	}
	state := strings.ToUpper(pull.State)
	if state == "MERGED" && pull.BaseRefName != expectedTarget {
		return store.PRObservation{}, fmt.Errorf("GitHub pull request targets %q, expected %q", pull.BaseRefName, expectedTarget)
	}
	checks := checkSnapshot{State: "PENDING"}
	cancelled := false
	if pull.StatusCheckRollup == nil || len(pull.StatusCheckRollup.Contexts.Nodes) == 0 && !oneOfString(strings.ToUpper(pull.StatusCheckRollup.State), "FAILURE", "ERROR") {
		checks.NoChecks = true
	}
	if pull.StatusCheckRollup != nil {
		switch strings.ToUpper(pull.StatusCheckRollup.State) {
		case "SUCCESS":
			checks.State = "SUCCESS"
		case "FAILURE", "ERROR":
			checks.State = "FAILURE"
		}
		for _, node := range pull.StatusCheckRollup.Contexts.Nodes {
			name, _ := node["name"].(string)
			url, _ := node["detailsUrl"].(string)
			status, _ := node["status"].(string)
			conclusion, _ := node["conclusion"].(string)
			if node["__typename"] != "CheckRun" {
				name, _ = node["context"].(string)
				url, _ = node["targetUrl"].(string)
				conclusion, _ = node["state"].(string)
				status = "COMPLETED"
				if oneOfString(strings.ToUpper(conclusion), "PENDING", "EXPECTED") {
					status = "PENDING"
				}
			}
			conclusion = strings.ToUpper(conclusion)
			checks.Running = checks.Running || !strings.EqualFold(status, "COMPLETED")
			cancelled = cancelled || conclusion == "CANCELLED"
			if oneOfString(conclusion, "FAILURE", "ERROR", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE") {
				checks.Failures = append(checks.Failures, failedCheck{Name: name, URL: url})
			}
		}
	}
	if checks.State == "FAILURE" && len(checks.Failures) == 0 {
		if cancelled {
			checks.State = "PENDING"
		} else {
			checks.Failures = []failedCheck{{Name: "required check rollup"}}
		}
	}
	sort.Slice(checks.Failures, func(i, j int) bool { return checks.Failures[i].Name < checks.Failures[j].Name })
	mergeCommit := ""
	if pull.MergeCommit != nil {
		mergeCommit = pull.MergeCommit.OID
	}
	if state == "MERGED" && mergeCommit == "" {
		return store.PRObservation{}, errors.New("GitHub response omitted the pull request merge commit")
	}
	mergeable := strings.ToUpper(pull.Mergeable)
	if strings.EqualFold(pull.MergeStateStatus, "BEHIND") {
		mergeable = "BEHIND"
	}
	return store.PRObservation{
		ProjectID: task.ProjectID, TaskID: task.ID, PRURL: task.PRURL,
		HeadSHA: pull.HeadRefOID, State: state, Checks: marshalJSON(checks),
		Review: strings.ToUpper(pull.ReviewDecision), Mergeable: mergeable,
		MergeCommit: mergeCommit, ObservedAt: now.UnixMilli(),
	}, nil
}

// prObservationEffect derives the Notices and transition of one observation
// from it alone; the store keeps each Notice to once per PR and head.
func prObservationEffect(project store.Project, task store.Task, current store.PRObservation) store.PRObservationEffect {
	effect := store.PRObservationEffect{}
	checks := decodeChecks(current.Checks)
	addNotice := func(kind, summary string, extra map[string]any) {
		data := map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA}
		for key, value := range extra {
			data[key] = value
		}
		effect.Notices = append(effect.Notices, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: kind, Summary: summary, DataJSON: marshalJSON(data), CreatedAt: current.ObservedAt})
	}
	switch current.State {
	case "MERGED":
		extra := map[string]any{"merge_commit": current.MergeCommit}
		if task.GatedSHA != "" && task.GatedSHA != current.HeadSHA {
			extra["merged_head_differs"] = true
			extra["declared_head"] = task.GatedSHA
		}
		addNotice("pr_merged", task.Title+": pull request merged", extra)
		effect.MergedRef = current.MergeCommit
	case "CLOSED":
		addNotice("pr_closed", task.Title+": pull request closed without merging", nil)
	case "OPEN":
		if len(checks.Failures) > 0 && !checks.Running {
			names := failedCheckNames(checks.Failures)
			addNotice("pr_checks_failed", task.Title+": required checks failed on "+shortSHA(current.HeadSHA)+": "+names, map[string]any{"checks": checks.Failures})
			if task.MergeMode == "pr" {
				effect.WorkerMessage = "Required checks failed on `" + current.HeadSHA + "`: " + names + ". Fix them, run `posse publish`, then `posse signal done`."
			}
		}
		if current.Review == "CHANGES_REQUESTED" {
			addNotice("pr_changes_requested", task.Title+": review requests changes", map[string]any{"review": current.Review})
		}
		if current.Mergeable == "CONFLICTING" {
			addNotice("pr_conflict", task.Title+": pull request conflicts with the Task's target branch", nil)
		} else if current.Mergeable == "BEHIND" {
			addNotice("pr_conflict", task.Title+": pull request is behind its target under strict branch protection", nil)
		}
	}
	return effect
}

// applyPRObservation records one observation and reports whether it newly
// merged a delivery.
func (s *Service) applyPRObservation(ctx context.Context, db *store.DB, project store.Project, pr watchedPR, observation store.PRObservation, onMemberMerged func(repo string)) (bool, error) {
	effect := prObservationEffect(project, pr.task, observation)
	var recorded bool
	var err error
	if pr.repo == "" {
		recorded, err = db.RecordPRObservation(ctx, observation, effect, pr.task)
	} else {
		memberEffect := store.MemberPREffect{Notices: effect.Notices, MergedRef: effect.MergedRef, WorkerMessage: effect.WorkerMessage}
		for index := range memberEffect.Notices {
			memberEffect.Notices[index].DataJSON = withRepo(memberEffect.Notices[index].DataJSON, pr.repo)
		}
		if observation.State == "MERGED" {
			if err := settleUnchangedWorkspaceMembers(ctx, db, pr.members); err != nil {
				return false, err
			}
			memberEffect.RepoState = store.TaskRepoMerged
		}
		recorded, err = db.RecordMemberPRObservation(ctx, pr.repo, observation, memberEffect)
	}
	if err != nil {
		return false, err
	}
	if !recorded || observation.State != "MERGED" {
		return false, nil
	}
	if onMemberMerged != nil {
		onMemberMerged(pr.repo)
		return false, nil
	}
	if _, err := s.syncTaskTarget(ctx, db, pr.project, pr.task); err != nil {
		return true, err
	}
	return true, nil
}

func decodeChecks(value string) checkSnapshot {
	var checks checkSnapshot
	_ = json.Unmarshal([]byte(value), &checks)
	return checks
}

func failedCheckNames(failures []failedCheck) string {
	names := make([]string, 0, len(failures))
	for _, failure := range failures {
		name := "`" + failure.Name + "`"
		if failure.URL != "" {
			name += " (" + failure.URL + ")"
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}
