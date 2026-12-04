package dispatch

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/config"
)

type Brief struct {
	Type           string
	Title          string
	DoneWhen       string
	Delivery       string
	MergeMode      string
	Execution      string
	Paths          []string
	Review         string
	ReviewRounds   int
	BudgetTokens   int64
	Base           string
	BaseByRepo     map[string]string
	Target         string
	TargetByRepo   map[string]string
	ReviewOf       string
	Supersedes     string
	Adopt          string
	ReportKind     string
	AutonomyReview string
	AutonomyMerge  string
	// Repos names the workspace members the Task works on; empty for a repo Project.
	Repos       []string
	Inputs      []InputSelection
	RootContext string
	Ticket      *IssueRef
	// Issues preserves the legacy `issues:` field, including historical multi-issue Briefs.
	Issues    []IssueRef
	Refs      []IssueRef
	After     []Dependency
	Followups []Followup
	Body      string
}

var taskIDPattern = regexp.MustCompile(`^t[1-9][0-9]*$`)

type InputSelection struct {
	Path string
	Use  string
}

type IssueRef struct {
	Repository string
	Number     int
}

type Dependency struct {
	TaskID    string
	Milestone string
}

type Followup struct {
	TaskID  string
	Finding int
}

func (ref IssueRef) String() string {
	issue := "#" + strconv.Itoa(ref.Number)
	if ref.Repository != "" {
		return ref.Repository + issue
	}
	return issue
}

type BriefError struct {
	Field  string
	Reason string
}

func (e *BriefError) Error() string { return fmt.Sprintf("%s: %s", e.Field, e.Reason) }

func ParseBrief(path string) (Brief, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return Brief{}, err
	}
	return ParseBriefText(string(contents))
}

func ParseBriefText(contents string) (Brief, error) {
	return parseBriefText(contents, false, false)
}

// ParseStoredBriefText reads frozen Briefs that used retired delivery keys.
func ParseStoredBriefText(contents string) (Brief, error) {
	return parseBriefText(contents, false, true)
}

// ParseHistoricalBriefText reads stored Briefs without applying the new Change ticket
// cardinality rule, so existing Tasks retain their original issue references.
func ParseHistoricalBriefText(contents string) (Brief, error) {
	return parseBriefText(contents, true, true)
}

func parseBriefText(contents string, allowHistoricalMultiIssue, stored bool) (Brief, error) {
	lines := strings.Split(strings.ReplaceAll(contents, "\r\n", "\n"), "\n")
	if len(lines) < 3 || strings.TrimSpace(lines[0]) != "---" {
		return Brief{}, &BriefError{Field: "frontmatter", Reason: "must start with --- and include a closing ---"}
	}
	closing := -1
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			closing = i
			break
		}
	}
	if closing < 0 {
		return Brief{}, &BriefError{Field: "frontmatter", Reason: "missing closing ---"}
	}
	values := map[string]string{}
	for i := 1; i < closing; i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if isListItem(line) {
			return Brief{}, &BriefError{Field: "frontmatter", Reason: fmt.Sprintf("line %d starts a YAML list; YAML lists are unsupported in Brief frontmatter except under done_when", i+1)}
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			return Brief{}, &BriefError{Field: "frontmatter", Reason: fmt.Sprintf("line %d must be key: value", i+1)}
		}
		key = strings.TrimSpace(key)
		value, comment := splitTrailingComment(value)
		if key == "done_when" && !stored {
			if err := validateDoneWhenComment(value, comment, i+1); err != nil {
				return Brief{}, err
			}
		}
		if key == "done_when" && value == "" {
			items, next, err := parseDoneWhenList(lines, i+1, closing, stored)
			if err != nil {
				return Brief{}, err
			}
			if len(items) > 0 {
				value = strconv.Quote(strings.Join(items, "; "))
				i = next - 1
			}
		}
		if key == "landing_mode" {
			if !allowHistoricalMultiIssue {
				return Brief{}, &BriefError{Field: key, Reason: "was removed; use delivery"}
			}
			key = "merge_mode"
		}
		if key == "type" {
			replacement := ""
			switch unquote(value) {
			case "ship":
				replacement = "change"
			case "scout":
				replacement = "research"
			}
			if replacement != "" {
				if !allowHistoricalMultiIssue {
					return Brief{}, &BriefError{Field: "type", Reason: unquote(value) + " was removed; use " + replacement}
				}
				value = replacement
			}
		}
		if key == "execution" && unquote(value) == "mount" {
			if !allowHistoricalMultiIssue {
				return Brief{}, &BriefError{Field: key, Reason: "mount was removed; use sandbox"}
			}
			value = "sandbox"
		}
		if key == "execution" && unquote(value) == "in-place" && !allowHistoricalMultiIssue {
			return Brief{}, &BriefError{Field: key, Reason: "in-place execution was removed; use sandbox"}
		}
		if key == "paths" && !allowHistoricalMultiIssue {
			return Brief{}, &BriefError{Field: key, Reason: "paths was removed; use a Git repository or Workspace Task"}
		}
		if key == "autonomy" && allowHistoricalMultiIssue {
			value = regexp.MustCompile(`\bland\s*:`).ReplaceAllString(value, "merge:")
		}
		if oneOf(key, "workflow", "workflow_run", "stage") {
			if !allowHistoricalMultiIssue {
				return Brief{}, &BriefError{Field: key, Reason: "was removed; staged workflows are no longer supported"}
			}
			continue
		}
		if !oneOf(key, "type", "title", "done_when", "delivery", "merge_mode", "execution", "paths", "review", "review_provider", "review_rounds", "budget_tokens", "base", "target", "review_of", "supersedes", "adopt", "report_kind", "autonomy", "repos", "inputs", "root_context", "ticket", "issues", "refs", "after", "followups") {
			return Brief{}, &BriefError{Field: key, Reason: "unknown Brief field"}
		}
		if _, exists := values[key]; exists {
			return Brief{}, &BriefError{Field: key, Reason: "field is repeated"}
		}
		values[key] = value
	}
	delivery := values["delivery"]
	if delivery == "" {
		delivery = values["merge_mode"]
		legacyReview := unquote(values["review"])
		switch legacyReview {
		case "none":
			if values["merge_mode"] == "" {
				delivery = "pr"
			}
		case "quick", "local", "full-pipeline":
			delivery = "greenhouse"
		default:
			if unquote(values["review_provider"]) == "greenhouse" && legacyReview != "" {
				delivery = "greenhouse"
			}
		}
	}
	brief := Brief{
		Type:        unquote(values["type"]),
		Title:       unquote(values["title"]),
		DoneWhen:    unquote(values["done_when"]),
		Delivery:    unquote(delivery),
		MergeMode:   unquote(delivery),
		Execution:   unquote(values["execution"]),
		Review:      unquote(values["review"]),
		ReviewOf:    unquote(values["review_of"]),
		Supersedes:  unquote(values["supersedes"]),
		Adopt:       unquote(values["adopt"]),
		ReportKind:  unquote(values["report_kind"]),
		RootContext: unquote(values["root_context"]),
		Body:        strings.TrimSpace(strings.Join(lines[closing+1:], "\n")),
	}
	if raw, found := values["inputs"]; found {
		inputs, err := parseInputs(raw)
		if err != nil {
			return Brief{}, err
		}
		brief.Inputs = inputs
	}
	if raw, found := values["after"]; found {
		dependencies, err := parseDependencies(raw)
		if err != nil {
			return Brief{}, err
		}
		brief.After = dependencies
	}
	if raw, found := values["followups"]; found {
		if brief.Type != "research" {
			return Brief{}, &BriefError{Field: "followups", Reason: "is valid only for a Research Task"}
		}
		followups, err := parseFollowups(raw)
		if err != nil {
			return Brief{}, err
		}
		brief.Followups = followups
	}
	if raw, found := values["budget_tokens"]; found {
		limit, err := strconv.ParseInt(unquote(raw), 10, 64)
		if err != nil || limit < 1 {
			return Brief{}, &BriefError{Field: "budget_tokens", Reason: "must be a positive integer"}
		}
		brief.BudgetTokens = limit
	}
	if raw, found := values["review_rounds"]; found {
		rounds, err := strconv.Atoi(unquote(raw))
		if err != nil {
			return Brief{}, &BriefError{Field: "review_rounds", Reason: "must be an integer from 1 to 3"}
		}
		if rounds < 1 || rounds > 3 {
			return Brief{}, &BriefError{Field: "review_rounds", Reason: "must be between 1 and 3"}
		}
		brief.ReviewRounds = rounds
	}
	if raw, found := values["paths"]; found {
		paths, err := parsePaths(raw)
		if err != nil {
			return Brief{}, err
		}
		brief.Paths = paths
	}
	if raw, found := values["base"]; found {
		branch, byRepo, err := parseBranchSelection(raw, "base")
		if err != nil {
			return Brief{}, err
		}
		brief.Base, brief.BaseByRepo = branch, byRepo
	}
	if raw, found := values["target"]; found {
		branch, byRepo, err := parseBranchSelection(raw, "target")
		if err != nil {
			return Brief{}, err
		}
		brief.Target, brief.TargetByRepo = branch, byRepo
	}
	if raw, found := values["repos"]; found {
		repos, err := parseRepos(raw)
		if err != nil {
			return Brief{}, err
		}
		brief.Repos = repos
	}
	if brief.RootContext != "" && brief.RootContext != "read-only" {
		return Brief{}, &BriefError{Field: "root_context", Reason: "must be read-only when selected"}
	}
	if raw, found := values["issues"]; found {
		issues, err := parseIssueRefs(raw, "issues")
		if err != nil {
			return Brief{}, err
		}
		brief.Issues = issues
	}
	if raw, found := values["ticket"]; found {
		ticket, err := parseTicket(raw)
		if err != nil {
			return Brief{}, err
		}
		brief.Ticket = ticket
	}
	if raw, found := values["refs"]; found {
		refs, err := parseIssueRefs(raw, "refs")
		if err != nil {
			return Brief{}, err
		}
		brief.Refs = refs
	}
	if brief.Ticket != nil && brief.Type != "change" {
		return Brief{}, &BriefError{Field: "ticket", Reason: "is valid only for a Change Task"}
	}
	if brief.Type == "change" && len(brief.Issues) > 1 && !allowHistoricalMultiIssue {
		return Brief{}, &BriefError{Field: "issues", Reason: "a Change Brief may identify only one closing issue; use ticket: <issue>"}
	}
	if brief.Ticket != nil && len(brief.Issues) > 0 {
		if len(brief.Issues) != 1 || brief.Issues[0] != *brief.Ticket {
			return Brief{}, &BriefError{Field: "issues", Reason: "must contain only the same single issue as ticket:"}
		}
	} else if brief.Type == "change" && brief.Ticket == nil && len(brief.Issues) == 1 {
		ticket := brief.Issues[0]
		brief.Ticket = &ticket
	}
	seenIssueRefs := make(map[IssueRef]string, len(brief.Issues)+len(brief.Refs))
	if brief.Ticket != nil {
		seenIssueRefs[*brief.Ticket] = "ticket"
	} else {
		for _, ref := range brief.Issues {
			seenIssueRefs[ref] = "issues"
		}
	}
	for _, ref := range brief.Refs {
		if previous := seenIssueRefs[ref]; previous != "" {
			return Brief{}, &BriefError{Field: "refs", Reason: ref.String() + " is already listed in " + previous}
		}
	}
	if raw, found := values["autonomy"]; found {
		autonomy, err := parseAutonomy(raw)
		if err != nil {
			return Brief{}, err
		}
		brief.AutonomyMerge = autonomy.Merge
		brief.AutonomyReview = autonomy.Review
	}
	if brief.Type == "" {
		return Brief{}, &BriefError{Field: "type", Reason: "is required"}
	}
	if !oneOf(brief.Type, "change", "research", "review") {
		return Brief{}, &BriefError{Field: "type", Reason: "must be change, research or review"}
	}
	if brief.Type != "change" && (brief.Base != "" || len(brief.BaseByRepo) > 0) {
		return Brief{}, &BriefError{Field: "base", Reason: "is valid only for a Change Task"}
	}
	if brief.Type != "change" && (brief.Target != "" || len(brief.TargetByRepo) > 0) {
		return Brief{}, &BriefError{Field: "target", Reason: "is valid only for a Change Task"}
	}
	if brief.ReviewRounds > 0 && brief.Type != "change" {
		return Brief{}, &BriefError{Field: "review_rounds", Reason: "is valid only for a Change Task"}
	}
	if brief.Supersedes != "" {
		if brief.Type != "change" || !taskIDPattern.MatchString(brief.Supersedes) {
			return Brief{}, &BriefError{Field: "supersedes", Reason: "must name a Change Task such as t12"}
		}
	}
	if _, found := values["adopt"]; found && (brief.Type != "change" || !taskIDPattern.MatchString(brief.Adopt)) {
		return Brief{}, &BriefError{Field: "adopt", Reason: "must name an existing Change Task such as t12"}
	}
	if brief.Title == "" {
		return Brief{}, &BriefError{Field: "title", Reason: "is required"}
	}
	if brief.DoneWhen == "" {
		return Brief{}, &BriefError{Field: "done_when", Reason: "is required"}
	}
	if brief.Execution != "" && !oneOf(brief.Execution, "sandbox", "in-place") {
		return Brief{}, &BriefError{Field: "execution", Reason: "must be sandbox or in-place"}
	}
	if len(brief.Paths) > 0 && brief.Execution != "in-place" {
		return Brief{}, &BriefError{Field: "paths", Reason: "is valid only with execution: in-place"}
	}
	if brief.Execution == "in-place" && len(brief.Paths) == 0 {
		return Brief{}, &BriefError{Field: "paths", Reason: "must list at least one directory-relative path for in-place execution"}
	}
	if brief.MergeMode != "" && !(stored && brief.MergeMode == config.NoMistakes) {
		if err := config.ValidateMergeMode(brief.MergeMode); err != nil {
			return Brief{}, &BriefError{Field: "delivery", Reason: err.Error()}
		}
	}
	if brief.ReportKind != "" {
		if brief.Type != "research" {
			return Brief{}, &BriefError{Field: "report_kind", Reason: "is valid only for a Research Task"}
		}
		if !oneOf(brief.ReportKind, "spec", "tickets") {
			return Brief{}, &BriefError{Field: "report_kind", Reason: "must be spec or tickets"}
		}
	}
	if brief.Review != "" && !(allowHistoricalMultiIssue && config.LegacyReview(brief.Review)) && !(stored && brief.Review == config.NoMistakes) {
		if err := config.ValidateReview(brief.Review); err != nil {
			return Brief{}, &BriefError{Field: "review", Reason: err.Error()}
		}
	}
	if brief.Type == "review" {
		if !regexp.MustCompile(`^t[1-9][0-9]*$`).MatchString(brief.ReviewOf) {
			return Brief{}, &BriefError{Field: "review_of", Reason: "is required for a Review Task and must be a Task id such as t12"}
		}
	} else if brief.ReviewOf != "" {
		return Brief{}, &BriefError{Field: "review_of", Reason: "is valid only for a Review Task"}
	}
	return brief, nil
}

func isListItem(line string) bool {
	return line == "-" || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "-\t")
}

// parseDoneWhenList reads the block list under `done_when:` starting at line index start.
// It returns the items and the index of the first line after the list.
func parseDoneWhenList(lines []string, start, closing int, stored bool) ([]string, int, error) {
	var items []string
	next := start
	for ; next < closing; next++ {
		line := strings.TrimSpace(lines[next])
		if line == "" || strings.HasPrefix(line, "#") {
			if len(items) == 0 {
				continue
			}
			break
		}
		if !isListItem(line) {
			break
		}
		value, comment := splitTrailingComment(strings.TrimPrefix(line, "-"))
		if !stored {
			if err := validateDoneWhenComment(value, comment, next+1); err != nil {
				return nil, 0, err
			}
		}
		item := unquote(value)
		if item == "" {
			return nil, 0, &BriefError{Field: "done_when", Reason: fmt.Sprintf("line %d is an empty list item", next+1)}
		}
		items = append(items, item)
	}
	if len(items) == 0 {
		return nil, start, nil
	}
	return items, next, nil
}

var commentTicket = regexp.MustCompile(`^#[0-9]+\b`)

func validateDoneWhenComment(value, comment string, line int) error {
	if ticket := commentTicket.FindString(comment); ticket != "" && value == unquote(value) {
		return &BriefError{Field: "done_when", Reason: fmt.Sprintf("line %d treats %s as a comment; quote the entire criterion to keep %s", line, ticket, ticket)}
	}
	return nil
}

func parseDependencies(raw string) ([]Dependency, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "[") {
		if !strings.HasSuffix(text, "]") {
			return nil, &BriefError{Field: "after", Reason: "must be a comma-separated list such as [t12:landed, t14:accepted]"}
		}
		text = strings.TrimSpace(text[1 : len(text)-1])
	}
	seen := map[string]bool{}
	dependencies := make([]Dependency, 0)
	for _, item := range strings.Split(text, ",") {
		value := unquote(strings.TrimSpace(item))
		if value == "" {
			continue
		}
		taskID, milestone, found := strings.Cut(value, ":")
		if !found || !taskIDPattern.MatchString(taskID) || !oneOf(milestone, "reported", "accepted", "landed") {
			return nil, &BriefError{Field: "after", Reason: fmt.Sprintf("%q must be a Task ID followed by reported, accepted or landed", value)}
		}
		if seen[taskID] {
			return nil, &BriefError{Field: "after", Reason: taskID + " is listed more than once"}
		}
		seen[taskID] = true
		dependencies = append(dependencies, Dependency{TaskID: taskID, Milestone: milestone})
	}
	if len(dependencies) == 0 {
		return nil, &BriefError{Field: "after", Reason: "must list at least one typed Task prerequisite"}
	}
	return dependencies, nil
}

func parseFollowups(raw string) ([]Followup, error) {
	if !strings.HasPrefix(raw, "[") || !strings.HasSuffix(raw, "]") {
		return nil, &BriefError{Field: "followups", Reason: "must be a list such as [t12/F-3, t14/F-1]"}
	}
	var followups []Followup
	seen := map[Followup]bool{}
	for _, item := range strings.Split(raw[1:len(raw)-1], ",") {
		value := unquote(strings.TrimSpace(item))
		task, finding, found := strings.Cut(value, "/F-")
		seq, err := strconv.Atoi(finding)
		if !found || !taskIDPattern.MatchString(task) || !issueNumber.MatchString(finding) || err != nil {
			return nil, &BriefError{Field: "followups", Reason: fmt.Sprintf("%q must name one finding as t12/F-3", value)}
		}
		ref := Followup{TaskID: task, Finding: seq}
		if seen[ref] {
			return nil, &BriefError{Field: "followups", Reason: value + " is listed more than once"}
		}
		seen[ref] = true
		followups = append(followups, ref)
	}
	return followups, nil
}

var repoName = regexp.MustCompile(`^[a-z0-9_-]+$`)
var issueNumber = regexp.MustCompile(`^[1-9][0-9]*$`)

func parseTicket(raw string) (*IssueRef, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "[") || strings.Contains(text, ",") {
		return nil, &BriefError{Field: "ticket", Reason: "must be one issue number, #number or member#number, such as 121"}
	}
	refs, err := parseIssueRefs(text, "ticket")
	if err != nil {
		return nil, err
	}
	return &refs[0], nil
}

func parseIssueRefs(raw, field string) ([]IssueRef, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "[") {
		if !strings.HasSuffix(text, "]") {
			return nil, &BriefError{Field: field, Reason: "must be a list such as [12, member#16]"}
		}
		text = strings.TrimSuffix(strings.TrimPrefix(text, "["), "]")
	}
	refs := []IssueRef{}
	seen := map[IssueRef]bool{}
	for _, item := range strings.Split(text, ",") {
		value := unquote(strings.TrimSpace(item))
		if value == "" {
			continue
		}
		repository, numberText, found := strings.Cut(value, "#")
		if found && ((repository != "" && !repoName.MatchString(repository)) || strings.Contains(numberText, "#")) {
			return nil, &BriefError{Field: field, Reason: fmt.Sprintf("%q must be an issue number, #number or member#number", value)}
		}
		if !found {
			numberText = repository
			repository = ""
		}
		if !issueNumber.MatchString(numberText) {
			return nil, &BriefError{Field: field, Reason: fmt.Sprintf("%q must use a positive issue number", value)}
		}
		number, err := strconv.Atoi(numberText)
		if err != nil {
			return nil, &BriefError{Field: field, Reason: fmt.Sprintf("%q is too large", value)}
		}
		ref := IssueRef{Repository: repository, Number: number}
		if seen[ref] {
			return nil, &BriefError{Field: field, Reason: ref.String() + " is listed twice"}
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	if len(refs) == 0 {
		return nil, &BriefError{Field: field, Reason: "must list at least one issue"}
	}
	return refs, nil
}

// parseBranchSelection reads `base: branch` or `base: {member: branch}`.
func parseBranchSelection(raw, field string) (string, map[string]string, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "{") {
		if !strings.HasSuffix(text, "}") {
			return "", nil, &BriefError{Field: field, Reason: "must be a branch or an inline member map such as {backend: staging}"}
		}
		selection := make(map[string]string)
		for _, item := range strings.Split(strings.TrimSpace(text[1:len(text)-1]), ",") {
			key, value, found := strings.Cut(item, ":")
			if !found {
				return "", nil, &BriefError{Field: field, Reason: "member map entries must be member: branch"}
			}
			member := unquote(strings.TrimSpace(key))
			branch := unquote(strings.TrimSpace(value))
			if !repoName.MatchString(member) {
				return "", nil, &BriefError{Field: field, Reason: fmt.Sprintf("%q is not a member name", member)}
			}
			if branch == "" {
				return "", nil, &BriefError{Field: field, Reason: "member branches cannot be empty"}
			}
			if _, exists := selection[member]; exists {
				return "", nil, &BriefError{Field: field, Reason: member + " is listed twice"}
			}
			selection[member] = branch
		}
		if len(selection) == 0 {
			return "", nil, &BriefError{Field: field, Reason: "member map must list at least one branch"}
		}
		return "", selection, nil
	}
	if text == "" || strings.HasPrefix(text, "[") || strings.Contains(text, ",") {
		return "", nil, &BriefError{Field: field, Reason: "must be a branch or an inline member map such as {backend: staging}"}
	}
	return unquote(text), nil, nil
}

// parseInputs reads exact path=purpose entries from a Brief.
func parseInputs(raw string) ([]InputSelection, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "[") {
		if !strings.HasSuffix(text, "]") {
			return nil, &BriefError{Field: "inputs", Reason: "must be a list of path=use entries such as [spec/API.md=API contract]"}
		}
		text = strings.TrimSuffix(strings.TrimPrefix(text, "["), "]")
	}
	inputs := []InputSelection{}
	seen := map[string]bool{}
	for _, item := range strings.Split(text, ",") {
		path, use, found := strings.Cut(strings.TrimSpace(item), "=")
		path, use = unquote(strings.TrimSpace(path)), unquote(strings.TrimSpace(use))
		if !found || path == "" || use == "" || seen[path] {
			return nil, &BriefError{Field: "inputs", Reason: "must list unique exact paths with an intended use, as path=use"}
		}
		seen[path] = true
		inputs = append(inputs, InputSelection{Path: path, Use: use})
		if len(inputs) > 64 {
			return nil, &BriefError{Field: "inputs", Reason: "cannot select more than 64 files"}
		}
	}
	if len(inputs) == 0 {
		return nil, &BriefError{Field: "inputs", Reason: "must list at least one exact path"}
	}
	return inputs, nil
}

// parsePaths reads the legacy in-place execution path list.
func parsePaths(raw string) ([]string, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "[") {
		if !strings.HasSuffix(text, "]") {
			return nil, &BriefError{Field: "paths", Reason: "must be a list such as [src, docs]"}
		}
		text = strings.TrimSuffix(strings.TrimPrefix(text, "["), "]")
	}
	paths := []string{}
	seen := map[string]bool{}
	for _, item := range strings.Split(text, ",") {
		path := unquote(strings.TrimSpace(item))
		if path == "" {
			continue
		}
		if seen[path] {
			return nil, &BriefError{Field: "paths", Reason: path + " is listed twice"}
		}
		seen[path] = true
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil, &BriefError{Field: "paths", Reason: "must list at least one path"}
	}
	return paths, nil
}

func parseRepos(raw string) ([]string, error) {
	text := strings.TrimSpace(raw)
	if strings.HasPrefix(text, "[") {
		if !strings.HasSuffix(text, "]") {
			return nil, &BriefError{Field: "repos", Reason: "must be a list such as [backend, worker]"}
		}
		text = strings.TrimSuffix(strings.TrimPrefix(text, "["), "]")
	}
	repos := []string{}
	seen := map[string]bool{}
	for _, item := range strings.Split(text, ",") {
		name := unquote(strings.TrimSpace(item))
		if name == "" {
			continue
		}
		if !repoName.MatchString(name) {
			return nil, &BriefError{Field: "repos", Reason: fmt.Sprintf("%q is not a member name", name)}
		}
		if seen[name] {
			return nil, &BriefError{Field: "repos", Reason: name + " is listed twice"}
		}
		seen[name] = true
		repos = append(repos, name)
	}
	if len(repos) == 0 {
		return nil, &BriefError{Field: "repos", Reason: "must name at least one member"}
	}
	return repos, nil
}

func splitTrailingComment(value string) (string, string) {
	doubleQuoted, singleQuoted, escaped := false, false, false
	for index := 0; index < len(value); index++ {
		character := value[index]
		if doubleQuoted {
			if escaped {
				escaped = false
				continue
			}
			if character == '\\' {
				escaped = true
				continue
			}
			if character == '"' {
				doubleQuoted = false
			}
			continue
		}
		if singleQuoted {
			if character == '\'' {
				if index+1 < len(value) && value[index+1] == '\'' {
					index++
					continue
				}
				singleQuoted = false
			}
			continue
		}
		switch character {
		case '"':
			doubleQuoted = true
		case '\'':
			singleQuoted = true
		case '#':
			if index == 0 || value[index-1] == ' ' || value[index-1] == '\t' {
				return strings.TrimSpace(value[:index]), value[index:]
			}
		}
	}
	return strings.TrimSpace(value), ""
}

type briefAutonomy struct{ Review, Merge string }

func parseAutonomy(raw string) (briefAutonomy, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "{}" {
		return briefAutonomy{}, nil
	}
	if strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
		raw = strings.TrimSpace(raw[1 : len(raw)-1])
		result := briefAutonomy{}
		for _, part := range strings.Split(raw, ",") {
			key, value, found := strings.Cut(part, ":")
			if !found {
				return briefAutonomy{}, &BriefError{Field: "autonomy", Reason: "must contain key: value entries"}
			}
			if err := setAutonomy(&result, strings.TrimSpace(key), unquote(strings.TrimSpace(value))); err != nil {
				return briefAutonomy{}, err
			}
		}
		return result, nil
	}
	return briefAutonomy{}, &BriefError{Field: "autonomy", Reason: "must be an inline map such as { merge: ask }"}
}

func setAutonomy(result *briefAutonomy, key, value string) error {
	switch key {
	case "review":
		if result.Review != "" {
			return &BriefError{Field: "autonomy.review", Reason: "field is repeated"}
		}
		if !oneOf(value, "ask", "lead") {
			return &BriefError{Field: "autonomy.review", Reason: "must be ask or lead"}
		}
		result.Review = value
	case "land":
		return &BriefError{Field: "autonomy.land", Reason: "was removed; use autonomy.merge"}
	case "merge":
		if result.Merge != "" {
			return &BriefError{Field: "autonomy.merge", Reason: "field is repeated"}
		}
		if !oneOf(value, "ask", "auto") {
			return &BriefError{Field: "autonomy.merge", Reason: "must be ask or auto"}
		}
		result.Merge = value
	default:
		return &BriefError{Field: "autonomy." + key, Reason: "unknown Autonomy field"}
	}
	return nil
}

func ValidateTightening(brief Brief, mode string, autonomy config.Autonomy) (string, config.Autonomy, error) {
	return ResolveDelivery(brief, mode, autonomy, false)
}

// ResolveDelivery separates workflow preferences from grants. Consent permits
// lighter delivery, never additional review-decision or merge authority.
func ResolveDelivery(brief Brief, mode string, autonomy config.Autonomy, userChoice bool) (string, config.Autonomy, error) {
	resultMode := mode
	selected := brief.Delivery
	if selected == "" {
		selected = brief.MergeMode
	}
	if selected != "" {
		if !userChoice && mergeRank(selected) < mergeRank(mode) {
			return "", config.Autonomy{}, &BriefError{Field: "delivery", Reason: "cannot loosen the Project delivery"}
		}
		resultMode = selected
	}
	if autonomy.Review == "" {
		autonomy.Review = "ask"
	}
	if autonomy.Merge == "" {
		autonomy.Merge = "ask"
	}
	if brief.AutonomyReview != "" {
		if reviewRank(brief.AutonomyReview) > reviewRank(autonomy.Review) {
			return "", config.Autonomy{}, &BriefError{Field: "autonomy.review", Reason: "cannot grant more Autonomy than the Project"}
		}
		autonomy.Review = brief.AutonomyReview
	}
	if brief.AutonomyMerge != "" {
		if autonomyMergeRank(brief.AutonomyMerge) > autonomyMergeRank(autonomy.Merge) {
			return "", config.Autonomy{}, &BriefError{Field: "autonomy.merge", Reason: "cannot grant more Autonomy than the Project"}
		}
		autonomy.Merge = brief.AutonomyMerge
	}
	return resultMode, autonomy, nil
}

func ResolveReview(requested, current string, userChoice bool) (string, error) {
	if err := config.ValidateReview(current); err != nil {
		return "", &BriefError{Field: "review", Reason: err.Error()}
	}
	if requested == "" {
		return current, nil
	}
	if err := config.ValidateReview(requested); err != nil {
		return "", &BriefError{Field: "review", Reason: err.Error()}
	}
	rank := map[string]int{"none": 0, "quick": 1, "full-pipeline": 2}
	if !userChoice && rank[requested] < rank[current] {
		return "", &BriefError{Field: "review", Reason: "cannot loosen the Project review policy without a scoped User choice"}
	}
	return requested, nil
}

func mergeRank(value string) int {
	switch value {
	case "local":
		return 0
	case "pr":
		return 1
	case "greenhouse":
		return 2
	default:
		return -1
	}
}

func reviewRank(value string) int {
	if value == "lead" {
		return 1
	}
	return 0
}

func autonomyMergeRank(value string) int {
	if value == "auto" {
		return 1
	}
	return 0
}

func unquote(value string) string {
	value = strings.TrimSpace(value)
	if len(value) >= 2 && ((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
		if value[0] == '"' {
			if decoded, err := strconv.Unquote(value); err == nil {
				return decoded
			}
		}
		return value[1 : len(value)-1]
	}
	return value
}

func oneOf(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if value == candidate {
			return true
		}
	}
	return false
}
