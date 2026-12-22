package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

type greenhouseRun struct {
	ready, active bool
	state         string
	nextStep      string
	findings      string
}

func readGreenhouseRun(ctx context.Context, home, worktree, head string) (greenhouseRun, error) {
	binary, err := greenhouseBinary(home)
	if err != nil {
		return greenhouseRun{}, err
	}
	command := exec.CommandContext(ctx, binary, "axi")
	command.Dir, command.Stdin = worktree, strings.NewReader(`{"version":2,"op":"inspect"}`)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return greenhouseRun{}, fmt.Errorf("greenhouse axi inspect: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var inspected struct {
		Error    string   `json:"error"`
		Actions  []string `json:"actions"`
		Decision struct {
			Options []string `json:"options"`
		} `json:"decision"`
		Run *struct {
			Status    string `json:"status"`
			Stage     string `json:"stage"`
			Candidate string `json:"candidate"`
			Findings  []struct {
				ID          string `json:"id"`
				Priority    string `json:"priority"`
				File        string `json:"file"`
				Start       int    `json:"start"`
				Explanation string `json:"explanation"`
			} `json:"findings"`
			Pipeline struct {
				Failed string `json:"failed"`
				Reason string `json:"reason"`
				Stages []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"stages"`
				Resolutions []struct {
					Finding  string `json:"finding"`
					Reopened string `json:"reopened"`
				} `json:"resolutions"`
			} `json:"pipeline"`
		} `json:"run"`
		Delivery struct {
			Current    bool   `json:"current"`
			PushedHead string `json:"pushed_head"`
		} `json:"delivery"`
	}
	if err := json.Unmarshal(output, &inspected); err != nil {
		return greenhouseRun{}, fmt.Errorf("decode greenhouse axi inspect: %w", err)
	}
	if inspected.Run == nil && inspected.Error != "" {
		return greenhouseRun{}, fmt.Errorf("greenhouse axi inspect: %s", inspected.Error)
	}
	if inspected.Run == nil {
		return greenhouseRun{state: "Greenhouse has no run for it", findings: "Greenhouse did not review this PR.", nextStep: "Ask the Worker to run the Greenhouse pipeline"}, nil
	}
	run, pipeline := *inspected.Run, inspected.Run.Pipeline
	result := greenhouseRun{
		ready:  run.Status == "ci-ready" && inspected.Delivery.Current && (run.Candidate == head || inspected.Delivery.PushedHead == head),
		active: slices.Contains([]string{"running", "cancelling", "writing"}, run.Status),
	}
	result.state = fmt.Sprintf("its Greenhouse run is %q", run.Status)
	if stage := defaultValue(pipeline.Failed, run.Stage); stage != "" {
		result.state += " at " + stage
	}
	result.state += fmt.Sprintf(" with candidate %s, not ci-ready at %s", shortSHA(run.Candidate), shortSHA(head))
	if pipeline.Reason != "" {
		result.state += " (" + pipeline.Reason + ")"
	}
	options := slices.DeleteFunc(inspected.Decision.Options, func(option string) bool { return option == "discard" })
	switch {
	case len(options) > 0:
		result.nextStep = "Ask the Worker to answer the parked Greenhouse gate (" + strings.Join(options, ", ") + ")"
	case slices.ContainsFunc(inspected.Actions, func(action string) bool {
		return slices.Contains([]string{"pipeline", "resolve-conflict", "resume", "rerun", "recover"}, action)
	}):
		result.nextStep = "Ask the Worker to continue the Greenhouse run"
	case slices.Contains(inspected.Actions, "new"):
		result.nextStep = "Ask the Worker to start a new Greenhouse run"
	}
	resolved := map[string]bool{}
	for _, resolution := range pipeline.Resolutions {
		resolved[resolution.Finding] = resolved[resolution.Finding] || resolution.Reopened == ""
	}
	var open []string
	for _, finding := range run.Findings {
		if (finding.Priority == "P0" || finding.Priority == "P1") && !resolved[finding.ID] {
			open = append(open, fmt.Sprintf("%s %s:%d %s", finding.Priority, finding.File, finding.Start, finding.Explanation))
		}
	}
	result.findings = "Greenhouse reports no open blocking findings."
	if len(open) > 0 {
		result.findings = fmt.Sprintf("Open blocking findings (%d): %s", len(open), strings.Join(open, " | "))
	}
	reviewed := false
	for _, stage := range pipeline.Stages {
		reviewed = reviewed || stage.Name == "review" && stage.Status == "passed"
	}
	if !reviewed {
		result.findings = "Its review did not pass. " + result.findings
	}
	return result, nil
}

func (s *Service) greenhouseGate(ctx context.Context, db *store.DB, task store.Task, m mergeMember, observation store.PRObservation) (bypassDecision int64, err error) {
	run, err := readGreenhouseRun(ctx, s.Home, m.task.WorktreePath, m.head)
	if err != nil {
		return 0, cli.Fail("gh_failed", m.label()+"could not read the Greenhouse run: "+err.Error(), "Retry `posse merge "+taskIDString(task.Seq)+" --execute` once Greenhouse answers").WithRetry(true)
	}
	if run.ready {
		return 0, nil
	}
	detail := m.label() + run.state
	if run.active {
		return 0, cli.Fail("gh_failed", detail, "Wait for the Worker's Greenhouse run to reach ci-ready at the declared head")
	}
	if decodeChecks(observation.Checks).NoCI {
		return 0, cli.Fail("gh_failed", detail+"; no CI is configured, so it cannot merge without Greenhouse", defaultValue(run.nextStep, "Ask the Worker to start a new Greenhouse run"))
	}
	question := fmt.Sprintf("Merge %s (%s) without Greenhouse? %sCI checks are green at %s, but %s. %s", taskIDString(task.Seq), task.Title, m.label(), shortSHA(m.head), run.state, run.findings)
	approved, err := db.ApprovedGreenhouseBypass(ctx, task.ID, question)
	if err == nil {
		return approved.ID, nil
	}
	if !store.IsNotFound(err) {
		return 0, err
	}
	decision, err := db.RequireMergeDecision(ctx, task.ProjectID, task.ID, question, true)
	if err != nil {
		return 0, err
	}
	bypass := fmt.Sprintf("Decision %d asks the User to merge without Greenhouse", decision.ID)
	if run.nextStep == "" {
		return 0, cli.Fail("merge_needs_approval", detail+". "+bypass)
	}
	return 0, cli.Fail("merge_needs_approval", detail+". "+run.nextStep+". Last resort: "+bypass, run.nextStep)
}

func (s *Service) requireGreenhouse(ctx context.Context, db *store.DB, task store.Task, members []mergeMember) error {
	for _, m := range members {
		if !m.changed || m.merged() || m.task.MergeMode != "greenhouse" {
			continue
		}
		observation, err := memberObservation(ctx, db, task, m)
		if err != nil {
			return err
		}
		if !observationReady(observation, m.task.PRURL, m.head) {
			continue
		}
		if _, err := s.greenhouseGate(ctx, db, task, m, observation); err != nil {
			return err
		}
	}
	return nil
}

func requireNoCIApproval(ctx context.Context, db *store.DB, task store.Task, members []mergeMember) error {
	for _, m := range members {
		observation, err := memberObservation(ctx, db, task, m)
		if err != nil || !decodeChecks(observation.Checks).NoCI {
			continue
		}
		detail := "no CI is configured; approve the merge Decision for this Task"
		if observationReady(observation, m.task.PRURL, m.head) {
			question := fmt.Sprintf("Merge %s? %shead %s is ready to merge; no CI configured; needs the User's approval", task.Title, m.label(), shortSHA(m.head))
			decision, err := db.RequireMergeDecision(ctx, task.ProjectID, task.ID, question, false)
			if err != nil {
				return err
			}
			detail = fmt.Sprintf("no CI is configured; Decision %d asks the User to approve this merge", decision.ID)
		}
		return cli.Fail("merge_needs_approval", detail)
	}
	return nil
}
