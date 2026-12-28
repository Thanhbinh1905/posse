package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

// repositoryForge is resolved for each repository, never once for a workspace.
type repositoryForge struct{ Kind, Host, Path, Root string }

func forgeForRepository(ctx context.Context, root string, cfg config.Config, member string) (repositoryForge, error) {
	remote, err := originURL(ctx, root)
	if err != nil {
		return repositoryForge{}, err
	}
	host, path, err := remoteRepository(remote)
	if err != nil {
		return repositoryForge{}, cli.Fail("git_failed", err.Error())
	}
	forge := repositoryForge{Host: host, Path: path, Root: root}
	mode := repositoryForgeMode(cfg, member, host)
	if mode == "auto" {
		key := repositoryForgeKey(cfg, member)
		return forge, cli.Fail("gh_failed", "cannot determine forge for origin host "+host, "Set `"+key+"` to github or gitlab in the Project config.")
	}
	forge.Kind = mode
	return forge, nil
}

// originURL expands an insteadOf alias, but keeps a public forge URL that git rewrites to a mirror.
func originURL(ctx context.Context, root string) (string, error) {
	public := func(host string) bool { return repositoryForgeMode(config.Config{}, "", host) != "auto" }
	remote, err := gitOutput(ctx, root, "config", "--get", "remote.origin.url")
	if host, _, _ := remoteRepository(remote); !public(host) && public(originHost(ctx, root)) {
		return gitOutput(ctx, root, "remote", "get-url", "origin")
	}
	return remote, err
}

func forgeLoginFix(forge repositoryForge) string {
	cliName := "gh"
	if forge.Kind == "gitlab" {
		cliName = "glab"
	}
	fix := "Run `" + cliName + " auth login --hostname " + forge.Host + "` if logged out, then retry the command."
	if forge.Kind == "github" {
		fix += " If logged in, run `gh auth refresh --hostname " + forge.Host + " -s repo`."
	} else {
		fix += " If logged in, grant the token API access, then retry."
	}
	return fix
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

func gitlabPaginatedAPI(ctx context.Context, forge repositoryForge, endpoint string) (string, error) {
	return commandOutputArgs(ctx, forge.Root, "glab", "api", "--hostname", forge.Host, "--paginate", "--output", "ndjson", "projects/"+url.PathEscape(forge.Path)+"/"+endpoint)
}

func gitlabBotUsername(username string) bool {
	parts := strings.Split(username, "_")
	if len(parts) != 3 && len(parts) != 4 || parts[0] != "project" && parts[0] != "group" || parts[2] != "bot" {
		return false
	}
	if _, err := strconv.Atoi(parts[1]); err != nil {
		return false
	}
	return len(parts) == 3 || parts[3] != ""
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
	WebURL string `json:"web_url"`
	Author struct {
		Username string `json:"username"`
	} `json:"author"`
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

func (s *Service) findOrCreateGitLabMR(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Action, forge repositoryForge, member string, description publishDescription) (string, bool, string, error) {
	endpoint := "projects/" + url.PathEscape(forge.Path) + "/merge_requests?state=opened&source_branch=" + url.QueryEscape(task.Branch) + "&per_page=100"
	output, err := runOutputStep(ctx, db, intent, "pr.lookup", forge.Root, "glab", "api", "--hostname", forge.Host, endpoint)
	if err != nil {
		return "", false, "", cli.Fail("gh_failed", "glab api "+endpoint+": "+err.Error(), forgeLoginFix(forge)).WithRetry(true)
	}
	var existing []gitlabMergeRequest
	if err := json.Unmarshal([]byte(output), &existing); err != nil {
		return "", false, "", cli.Fail("gh_failed", "glab api returned invalid data: "+err.Error()).WithRetry(true)
	}
	for _, mr := range existing {
		if mr.SourceBranch != task.Branch || mr.SourceProjectID == 0 || mr.SourceProjectID != mr.TargetProjectID {
			continue
		}
		if mr.TargetBranch != taskTargetBranch(project, task) {
			continue
		}
		return updateExistingPullRequest(ctx, db, intent, forge, s.homePath, mr.WebURL, mr.Title, mr.Description, task, project, member, description, "gitlab")
	}
	title, body, err := prDetails(ctx, db, project, task, s.homePath, member, description)
	if err != nil {
		return "", false, "", err
	}
	created, err := runOutputStep(ctx, db, intent, "pr.create", forge.Root, "glab", "mr", "create", "--repo", "https://"+forge.Host+"/"+forge.Path, "--source-branch", task.Branch, "--target-branch", taskTargetBranch(project, task), "--title", title, "--description", body, "--yes")
	if err != nil {
		return "", false, "", cli.Fail("gh_failed", "glab mr create failed: "+err.Error(), forgeLoginFix(forge)).WithRetry(true)
	}
	for _, line := range strings.Fields(created) {
		if _, err := forgeReference(line, forge); err == nil {
			return line, true, "", nil
		}
	}
	return "", false, "", cli.Fail("gh_failed", "glab returned no merge request URL", created).WithRetry(true)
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

func gitlabObservationWithChecks(ctx context.Context, forge repositoryForge, task store.Task, now int64) (store.PRObservation, error) {
	number, err := forgeReference(task.PRURL, forge)
	if err != nil {
		return store.PRObservation{}, err
	}
	mr, err := gitlabMR(ctx, forge, number)
	if err != nil {
		return store.PRObservation{}, err
	}
	if mr.WebURL != task.PRURL || mr.SHA == "" {
		return store.PRObservation{}, errors.New("GitLab MR URL or head SHA mismatch")
	}
	if mr.TargetBranch == "" && mr.State != "merged" {
		return store.PRObservation{}, errors.New("GitLab response omitted the merge request target branch")
	}
	state := map[string]string{"opened": "OPEN", "merged": "MERGED", "closed": "CLOSED"}[mr.State]
	if mr.MergeStatus == "" {
		mr.MergeStatus = mr.LegacyMergeStatus
	}
	if state == "" {
		return store.PRObservation{}, fmt.Errorf("unknown GitLab MR state %q", mr.State)
	}
	checks := checkSnapshot{State: "SUCCESS"}
	if state == "OPEN" && mr.MergeStatus != "mergeable" {
		checks.State = "PENDING"
	}
	if mr.HeadPipeline != nil {
		switch mr.HeadPipeline.Status {
		case "success":
			// Mergeability still controls merge_ready below.
		case "running", "pending", "created", "waiting_for_resource", "preparing", "manual", "scheduled":
			checks.State = "PENDING"
		case "failed", "skipped":
			checks.State = "FAILURE"
			checks.Failures = []failedCheck{{Name: "pipeline", URL: mr.HeadPipeline.WebURL}}
		default:
			checks.State = "PENDING"
		}
	}
	output := ""
	if state == "OPEN" {
		output, err = gitlabAPI(ctx, forge, "merge_requests/"+strconv.Itoa(number)+"/approvals")
	}
	if err != nil {
		return store.PRObservation{}, err
	}
	var approvals struct {
		Approved      bool  `json:"approved"`
		ApprovedBy    []any `json:"approved_by"`
		ApprovalsLeft int   `json:"approvals_left"`
	}
	if state == "OPEN" {
		if err := json.Unmarshal([]byte(output), &approvals); err != nil {
			return store.PRObservation{}, err
		}
	}
	review := "APPROVED"
	if !approvals.Approved && (approvals.ApprovalsLeft > 0 || mr.MergeStatus == "not_approved") {
		review = "REVIEW_REQUIRED"
	}
	if mr.MergeStatus == "discussions_not_resolved" {
		review = "CHANGES_REQUESTED"
	}
	mergeable := "UNKNOWN"
	if mr.HasConflicts {
		mergeable = "CONFLICTING"
	} else if mr.MergeStatus == "mergeable" {
		mergeable = "MERGEABLE"
	}
	commentsOutput, commentsErr := gitlabPaginatedAPI(ctx, forge, "merge_requests/"+strconv.Itoa(number)+"/discussions?per_page=100")
	type gitlabDiscussion struct {
		Notes []struct {
			ID        int64  `json:"id"`
			Body      string `json:"body"`
			CreatedAt string `json:"created_at"`
			System    bool   `json:"system"`
			Author    struct {
				Username string `json:"username"`
			} `json:"author"`
		} `json:"notes"`
	}
	var discussions []gitlabDiscussion
	if commentsErr == nil {
		checks.LastComment.At = noCommentsYet
		decoder := json.NewDecoder(strings.NewReader(commentsOutput))
		for {
			var discussion gitlabDiscussion
			err := decoder.Decode(&discussion)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return store.PRObservation{}, fmt.Errorf("GitLab review discussions response: %w", err)
			}
			discussions = append(discussions, discussion)
		}
	}
	for _, discussion := range discussions {
		for _, note := range discussion.Notes {
			if note.System || note.ID == 0 {
				continue
			}
			comment := reviewComment{ID: strconv.FormatInt(note.ID, 10), Body: note.Body, CreatedAt: note.CreatedAt, URL: mr.WebURL + "#note_" + strconv.FormatInt(note.ID, 10)}
			comment.Author.Login, comment.Author.Type = note.Author.Username, "User"
			if gitlabBotUsername(note.Author.Username) {
				comment.Author.Type = "Bot"
			}
			checks.Comments = append(checks.Comments, comment)
			advanceReviewCommentCursor(&checks.LastComment, comment)
		}
	}
	checks.PRAuthor = mr.Author.Username
	encoded := marshalJSON(checks)
	commit := gitlabMergedCommit(mr)
	return store.PRObservation{ProjectID: task.ProjectID, TaskID: task.ID, PRURL: task.PRURL, HeadSHA: mr.SHA, State: state, Checks: encoded, Review: review, Mergeable: mergeable, MergeCommit: commit, MergedInto: mr.TargetBranch, ObservedAt: now}, nil
}
