package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type ghPullRequest struct {
	URL         string `json:"url"`
	State       string `json:"state"`
	HeadRefOID  string `json:"headRefOid"`
	BaseRefName string `json:"baseRefName"`
	BaseRef     *struct {
		RefUpdateRule *struct {
			RequiredStatusCheckContexts []string `json:"requiredStatusCheckContexts"`
		} `json:"refUpdateRule"`
	} `json:"baseRef"`
	Mergeable        string                 `json:"mergeable"`
	MergeStateStatus string                 `json:"mergeStateStatus"`
	ReviewDecision   string                 `json:"reviewDecision"`
	Author           struct{ Login string } `json:"author"`
	Comments         struct {
		Nodes []reviewComment `json:"nodes"`
	} `json:"comments"`
	Reviews struct {
		Nodes []reviewComment `json:"nodes"`
	} `json:"reviews"`
	ReviewThreads struct {
		Nodes []struct {
			Comments struct {
				Nodes []reviewComment `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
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

type reviewComment struct {
	ID        string `json:"id"`
	Body      string `json:"body"`
	CreatedAt string `json:"createdAt"`
	URL       string `json:"url"`
	Author    struct {
		Login string `json:"login"`
		Type  string `json:"__typename"`
	} `json:"author"`
	PullRequestReview *struct {
		SubmittedAt string `json:"submittedAt"`
	} `json:"pullRequestReview"`
}

type reviewCommentCursor struct {
	ID  string   `json:"id,omitempty"`
	At  string   `json:"at,omitempty"`
	IDs []string `json:"ids,omitempty"`
}

func reviewCommentTimestamp(comment reviewComment) string {
	if comment.PullRequestReview != nil && comment.PullRequestReview.SubmittedAt != "" {
		return comment.PullRequestReview.SubmittedAt
	}
	return comment.CreatedAt
}

func advanceReviewCommentCursor(cursor *reviewCommentCursor, comment reviewComment) {
	if comment.ID == "" {
		return
	}
	at, err := time.Parse(time.RFC3339Nano, reviewCommentTimestamp(comment))
	if err != nil {
		return
	}
	previous, err := time.Parse(time.RFC3339Nano, cursor.At)
	if err != nil || at.After(previous) {
		*cursor = reviewCommentCursor{ID: comment.ID, At: reviewCommentTimestamp(comment), IDs: []string{comment.ID}}
	} else if at.Equal(previous) {
		cursor.ID = comment.ID
		cursor.IDs = append(cursor.IDs, comment.ID)
	}
}

func reviewCursorAt(cursor reviewCommentCursor) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, cursor.At)
	return at
}

func reviewCommentAfter(comment reviewComment, cursor reviewCommentCursor, seen map[string]bool) bool {
	at, err := time.Parse(time.RFC3339Nano, reviewCommentTimestamp(comment))
	if err != nil {
		return false
	}
	previous, err := time.Parse(time.RFC3339Nano, cursor.At)
	if err != nil {
		return false
	}
	return at.After(previous) || at.Equal(previous) && !seen[comment.ID]
}

type checkSnapshot struct {
	State       string              `json:"state"`
	LastComment reviewCommentCursor `json:"last_comment,omitempty"`
	Comments    []reviewComment     `json:"comments,omitempty"`
	PRAuthor    string              `json:"pr_author,omitempty"`
	Running     bool                `json:"running,omitempty"`
	NoCI        bool                `json:"no_ci,omitempty"`
	Failures    []failedCheck       `json:"failures"`
}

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
			observation, err := gitlabObservationWithChecks(ctx, forge, pr.task, now.UnixMilli())
			if err != nil {
				failures = append(failures, pr.task.PRURL+": "+err.Error()+"; "+forgeLoginFix(forge))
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
		fields = append(fields, fmt.Sprintf(`pr%d: pullRequest(number: %d) { url state headRefOid baseRefName author { login } comments(last: 100) { nodes { id body createdAt url author { login __typename } } } reviews(last: 100) { nodes { id body createdAt: submittedAt url author { login __typename } } } reviewThreads(last: 100) { nodes { comments(last: 100) { nodes { id body createdAt url author { login __typename } pullRequestReview { submittedAt } } } } } baseRef { refUpdateRule { requiredStatusCheckContexts } } mergeable mergeStateStatus reviewDecision mergeCommit { oid }
    statusCheckRollup { state contexts(first: 100) { nodes { __typename ... on CheckRun { name status conclusion detailsUrl } ... on StatusContext { context state targetUrl } } } } }`, pr.task.Seq, number))
	}
	if len(fields) == 0 {
		return observations, failures
	}
	query := fmt.Sprintf("query {\n  repo1: repository(owner: %s, name: %s) { %s }\n}", strconv.Quote(ref.Owner), strconv.Quote(ref.Repo), strings.Join(fields, "\n    "))
	output, stderr, commandErr := graphQLCommandOutput(ctx, group[0].project.Root, ref.Host, query)
	var response struct {
		Data struct {
			Repository map[string]*ghPullRequest `json:"repo1"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
			Path    []any  `json:"path"`
		} `json:"errors"`
	}
	if err := json.Unmarshal([]byte(output), &response); err != nil || response.Data.Repository == nil && len(response.Errors) == 0 {
		failure := "invalid GraphQL response"
		if commandErr != nil {
			failure = strings.TrimSpace(stderr+" "+commandErr.Error()) + "; " + forgeLoginFix(forge)
		}
		return observations, append(failures, failure)
	}
	if commandErr != nil && len(response.Errors) == 0 {
		failures = append(failures, strings.TrimSpace(stderr+" "+commandErr.Error())+"; "+forgeLoginFix(forge))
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
		failures = append(failures, failure.Message+"; "+forgeLoginFix(forge))
	}
	for index, pr := range group {
		pull := response.Data.Repository["pr"+strconv.Itoa(pr.task.Seq)]
		if pull == nil {
			continue
		}
		noRequiredChecks := len(response.Errors) == 0 && pull.BaseRef != nil && (pull.BaseRef.RefUpdateRule == nil || len(pull.BaseRef.RefUpdateRule.RequiredStatusCheckContexts) == 0)
		observation, err := makePRObservation(pr.task, pull, now)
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
				if previousChecks.State == "NO_CHECKS" && checks.State == "NO_CHECKS" && now.Sub(time.UnixMilli(previous.ObservedAt)) >= 10*time.Second {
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

func makePRObservation(task store.Task, pull *ghPullRequest, now time.Time) (store.PRObservation, error) {
	if pull.URL == "" || pull.HeadRefOID == "" || pull.State == "" {
		return store.PRObservation{}, errors.New("GitHub response omitted pull request state or head SHA")
	}
	if pull.URL != task.PRURL {
		return store.PRObservation{}, errors.New("GitHub response URL does not match the watched pull request")
	}
	if pull.BaseRefName == "" && strings.ToUpper(pull.State) != "MERGED" {
		return store.PRObservation{}, errors.New("GitHub response omitted the pull request target branch")
	}
	state := strings.ToUpper(pull.State)
	checks := checkSnapshot{State: "PENDING"}
	cancelled := false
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
	if checks.State != "FAILURE" && (pull.StatusCheckRollup == nil || len(pull.StatusCheckRollup.Contexts.Nodes) == 0) {
		checks.State = "NO_CHECKS"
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
	checks.Comments = append(checks.Comments, pull.Comments.Nodes...)
	checks.Comments = append(checks.Comments, pull.Reviews.Nodes...)
	for _, thread := range pull.ReviewThreads.Nodes {
		checks.Comments = append(checks.Comments, thread.Comments.Nodes...)
	}
	checks.PRAuthor = pull.Author.Login
	for _, comment := range checks.Comments {
		advanceReviewCommentCursor(&checks.LastComment, comment)
	}
	if checks.LastComment.At == "" {
		checks.LastComment.At = now.UTC().Truncate(time.Second).Format(time.RFC3339Nano)
	}
	return store.PRObservation{
		ProjectID: task.ProjectID, TaskID: task.ID, PRURL: task.PRURL,
		HeadSHA: pull.HeadRefOID, State: state, Checks: marshalJSON(checks),
		Review: strings.ToUpper(pull.ReviewDecision), Mergeable: mergeable,
		MergeCommit: mergeCommit, MergedInto: pull.BaseRefName, ObservedAt: now.UnixMilli(),
	}, nil
}

// prObservationEffect derives the Notices and transition of one observation
// from it alone; the store keeps each Notice to once per PR and head.
func taskHeadInTarget(ctx context.Context, project store.Project, task store.Task, head string) (bool, error) {
	root := taskRepositoryRoot(project, task)
	branch := taskTargetBranch(project, task)
	remoteRef := "refs/remotes/origin/" + branch
	if _, err := gitOutput(ctx, root, "remote", "get-url", "origin"); err == nil {
		if _, err := gitFetch(ctx, root, "origin", branch+":"+remoteRef); err != nil {
			return false, err
		}
	} else {
		remoteRef = "refs/heads/" + branch
	}
	if _, err := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", remoteRef+"^{commit}"); err != nil {
		return false, nil
	}
	return gitAncestor(ctx, root, head, remoteRef), nil
}

func prObservationEffect(project store.Project, task store.Task, current store.PRObservation) store.PRObservationEffect {
	return prObservationEffectSince(project, task, current, store.PRObservation{})
}

func prObservationEffectSince(project store.Project, task store.Task, current, previous store.PRObservation) store.PRObservationEffect {
	effect := store.PRObservationEffect{}
	checks := decodeChecks(current.Checks)
	previousCursor := decodeChecks(previous.Checks).LastComment
	seenAtCursor := map[string]bool{previousCursor.ID: true}
	for _, id := range previousCursor.IDs {
		seenAtCursor[id] = true
	}
	var newComments []reviewComment
	if previous.ID != 0 && previousCursor.At != "" {
		for _, comment := range checks.Comments {
			if comment.ID != "" && strings.TrimSpace(comment.Body) != "" && reviewCommentAfter(comment, previousCursor, seenAtCursor) && comment.Author.Login != "" && !strings.EqualFold(comment.Author.Login, checks.PRAuthor) && comment.Author.Type == "User" {
				newComments = append(newComments, comment)
			}
		}
	}
	addNotice := func(kind, summary string, extra map[string]any) {
		data := map[string]any{"url": current.PRURL, "head_sha": current.HeadSHA}
		for key, value := range extra {
			data[key] = value
		}
		effect.Notices = append(effect.Notices, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: kind, Summary: summary, DataJSON: marshalJSON(data), CreatedAt: current.ObservedAt})
	}
	switch current.State {
	case "MERGED":
		extra := map[string]any{"merge_commit": current.MergeCommit, "merged_into": current.MergedInto}
		if task.GatedSHA != "" && task.GatedSHA != current.HeadSHA {
			extra["merged_head_differs"] = true
			extra["declared_head"] = task.GatedSHA
		}
		addNotice("pr_merged", task.Title+": pull request merged", extra)
		effect.MergedRef = current.MergeCommit
	case "CLOSED":
		addNotice("pr_closed", task.Title+": pull request closed without merging", nil)
	case "OPEN":
		if len(newComments) > 0 {
			parts := make([]string, 0, len(newComments))
			for _, comment := range newComments {
				parts = append(parts, comment.Author.Login+" commented: "+truncate(strings.Join(strings.Fields(comment.Body), " "), 160))
			}
			last := newComments[len(newComments)-1]
			addNotice("pr_review_comments", task.Title+": "+strings.Join(parts, "; "), map[string]any{"comment_id": last.ID, "comment_url": last.URL})
		}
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
	landed := false
	if observation.State == "MERGED" {
		landed = observation.MergedInto == taskTargetBranch(pr.project, pr.task)
		if !landed {
			var err error
			landed, err = taskHeadInTarget(ctx, pr.project, pr.task, observation.HeadSHA)
			if err != nil {
				return false, err
			}
		}
	}
	var previous store.PRObservation
	if pr.repo == "" {
		previous, _ = db.LatestPRObservation(ctx, pr.task.ID)
	} else {
		previous, _ = db.LatestMemberPRObservation(ctx, pr.task.ID, pr.repo)
	}
	currentChecks, previousChecks := decodeChecks(observation.Checks), decodeChecks(previous.Checks)
	if currentChecks.LastComment.At == "" {
		if previousChecks.LastComment.At != "" {
			currentChecks.LastComment = previousChecks.LastComment
		} else {
			currentChecks.LastComment.At = time.UnixMilli(observation.ObservedAt).UTC().Truncate(time.Second).Format(time.RFC3339Nano)
		}
	}
	if reviewCursorAt(previousChecks.LastComment).After(reviewCursorAt(currentChecks.LastComment)) {
		currentChecks.LastComment = previousChecks.LastComment
	} else if previousChecks.LastComment.At == currentChecks.LastComment.At {
		seen := make(map[string]bool, len(currentChecks.LastComment.IDs))
		for _, id := range currentChecks.LastComment.IDs {
			seen[id] = true
		}
		for _, id := range append(previousChecks.LastComment.IDs, previousChecks.LastComment.ID) {
			if id != "" && !seen[id] {
				currentChecks.LastComment.IDs = append(currentChecks.LastComment.IDs, id)
				seen[id] = true
			}
		}
	}
	observation.Checks = marshalJSON(currentChecks)
	effect := prObservationEffectSince(project, pr.task, observation, previous)
	currentChecks.Comments = nil
	observation.Checks = marshalJSON(currentChecks)
	if observation.State == "MERGED" && !landed {
		effect = store.PRObservationEffect{}
	}
	var recorded bool
	var err error
	if pr.repo == "" {
		recorded, err = db.RecordPRObservation(ctx, observation, effect, pr.task)
	} else {
		memberEffect := store.MemberPREffect{Notices: effect.Notices, MergedRef: effect.MergedRef, WorkerMessage: effect.WorkerMessage}
		for index := range memberEffect.Notices {
			memberEffect.Notices[index].DataJSON = withRepo(memberEffect.Notices[index].DataJSON, pr.repo)
		}
		if observation.State == "MERGED" && landed {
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
	if observation.State != "MERGED" || !landed {
		return false, nil
	}
	if !recorded {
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
