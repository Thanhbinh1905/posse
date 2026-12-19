package app

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/store"
)

func issueNotFound(output string, err error) bool {
	message := strings.ToLower(output + " " + err.Error())
	return strings.Contains(message, "not found") || strings.Contains(message, "could not resolve to an issue") || strings.Contains(message, "404")
}

func taskIssueReferences(home string, project store.Project, task store.Task) ([]string, []string, error) {
	brief, err := readTaskBrief(home, project, task)
	if os.IsNotExist(err) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	closingIssues := brief.Issues
	if brief.Ticket != nil {
		closingIssues = []dispatch.IssueRef{*brief.Ticket}
	}
	issues := make([]string, 0, len(closingIssues))
	for _, ref := range closingIssues {
		issues = append(issues, ref.String())
	}
	refs := make([]string, 0, len(brief.Refs))
	for _, ref := range brief.Refs {
		refs = append(refs, ref.String())
	}
	return issues, refs, nil
}

func readTaskBrief(home string, project store.Project, task store.Task) (dispatch.Brief, error) {
	path := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "brief.md")
	plan, err := task.AdmittedPlan()
	if err != nil {
		return dispatch.Brief{}, admittedPlanFailure(err)
	}
	var contents []byte
	if plan != nil {
		contents = plan.Inputs[0].Bytes
	} else {
		contents, err = os.ReadFile(path)
		if err != nil {
			return dispatch.Brief{}, err
		}
	}
	brief, err := dispatch.ParseHistoricalBriefText(string(contents))
	if err != nil {
		return dispatch.Brief{}, axi.Failure("brief_invalid", "could not parse the Task Brief", false, err.Error())
	}
	return brief, nil
}

func issueReferences(brief dispatch.Brief) []dispatch.IssueRef {
	if brief.Ticket != nil {
		return []dispatch.IssueRef{*brief.Ticket}
	}
	return brief.Issues
}

func issueLinkLines(brief dispatch.Brief, member string) []string {
	closingIssues := issueReferences(brief)
	lines := make([]string, 0, len(closingIssues)+len(brief.Refs))
	for _, ref := range closingIssues {
		if ref.Repository == member {
			lines = append(lines, "Closes #"+strconv.Itoa(ref.Number))
		}
	}
	for _, ref := range brief.Refs {
		if ref.Repository == member {
			lines = append(lines, "Refs #"+strconv.Itoa(ref.Number))
		}
	}
	return lines
}
