package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

type greenhouseRun struct {
	ready, active, prepared                          bool
	id, prURL, state, workerStep, nextStep, findings string
	status, autoResumeAt                             string
	attempts                                         []greenhouseAttempt
}

type greenhouseAttempt struct {
	Backend string `json:"backend"`
	Model   string `json:"model"`
	Usage   *struct {
		Input      int64 `json:"input_tokens"`
		CacheRead  int64 `json:"cached_input_tokens"`
		CacheWrite int64 `json:"cache_write_tokens"`
		Output     int64 `json:"output_tokens"`
		Requests   int64 `json:"model_calls"`
	} `json:"usage"`
}

const (
	greenhouseUpdateCommand = greenhouseInstallCommand + " && greenhouse stop"
	greenhouseNewRun        = "Ask the Worker to start a new Greenhouse run"
	greenhouseResumeGrace   = 5 * time.Minute
)

func automaticResumePlanned(at string) bool {
	resumeAt, err := time.Parse(time.RFC3339, at)
	return err == nil && resumeAt.After(time.Now().Add(-greenhouseResumeGrace))
}

// After a timeout Greenhouse gets a tenth of the limit for a minute, so one daemon pass never adds up full limits.
var greenhouseTimedOutAt atomic.Int64

func (s *Service) readGreenhouseRun(ctx context.Context, worktree, head string) (greenhouseRun, error) {
	home, err := s.homePath()
	if err != nil {
		return greenhouseRun{}, err
	}
	binary, err := greenhouseBinary(home)
	if err != nil {
		return greenhouseRun{}, err
	}
	limit, recent := externalCommandTimeoutValue(), time.Since(time.Unix(0, greenhouseTimedOutAt.Load())) < time.Minute
	if recent {
		limit /= 10
	}
	output, err := runExternalCommand(ctx, limit, worktree, nil, true, binary, "axi", "inspect")
	if errors.Is(err, context.DeadlineExceeded) {
		if !recent {
			greenhouseTimedOutAt.Store(time.Now().UnixNano())
		}
		err = fmt.Errorf("greenhouse timed out after %s", externalCommandTimeoutValue()) // a short limit only follows a full one
	}
	if err != nil {
		return greenhouseRun{}, err
	}
	var inspected struct {
		Error    string   `json:"error"`
		Actions  []string `json:"actions"`
		Blocked  []string `json:"blocked"`
		Decision struct {
			Options []string `json:"options"`
		} `json:"decision"`
		RunID string `json:"run_id"`
		Run   *struct {
			Attempts  []greenhouseAttempt `json:"attempts"`
			Status    string              `json:"status"`
			Stage     string              `json:"stage"`
			Candidate string              `json:"candidate"`
			Submitted struct {
				Head string `json:"head"`
			} `json:"submitted"`
			Pause struct {
				AutoResumeAt string `json:"auto_resume_at"`
			} `json:"pause"`
			Findings []struct {
				ID          string `json:"id"`
				Priority    string `json:"priority"`
				File        string `json:"file"`
				Start       int    `json:"start"`
				Explanation string `json:"explanation"`
			} `json:"findings"`
			Pipeline struct {
				Failed   string `json:"failed"`
				Reason   string `json:"reason"`
				Handback string `json:"handback"`
				Stages   []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"stages"`
				Resolutions []struct {
					Finding  string `json:"finding"`
					Reopened string `json:"reopened"`
					Kind     string `json:"kind"`
				} `json:"resolutions"`
			} `json:"pipeline"`
		} `json:"run"`
		Delivery struct {
			Current    bool   `json:"current"`
			PRURL      string `json:"pr_url"`
			PushedHead string `json:"pushed_head"`
			Checks     []struct {
				Name       string `json:"name"`
				Status     string `json:"status"`
				Conclusion string `json:"conclusion"`
				Head       string `json:"head"`
			} `json:"checks"`
		} `json:"delivery"`
	}
	if err := json.Unmarshal([]byte(output), &inspected); err != nil {
		return greenhouseRun{}, fmt.Errorf("decode greenhouse axi inspect: %w", err)
	}
	if inspected.Run == nil && inspected.Error != "" {
		return greenhouseRun{}, fmt.Errorf("greenhouse axi inspect: %s", inspected.Error)
	}
	if inspected.Run == nil {
		return greenhouseRun{state: "Greenhouse has no run for it", findings: "Greenhouse did not review this PR.", workerStep: "pipeline", nextStep: "Ask the Worker to run the Greenhouse pipeline"}, nil
	}
	run, pipeline := *inspected.Run, inspected.Run.Pipeline
	result := greenhouseRun{
		id: inspected.RunID, attempts: run.Attempts, status: run.Status, autoResumeAt: run.Pause.AutoResumeAt,
		active:   slices.Contains([]string{"running", "cancelling", "writing"}, run.Status) || automaticResumePlanned(run.Pause.AutoResumeAt),
		prepared: len(pipeline.Stages) > 0,
	}
	failedCheck := ""
	for _, check := range inspected.Delivery.Checks {
		if check.Status != "completed" || check.Conclusion != "success" {
			failedCheck = fmt.Sprintf("%q reports %s", check.Name, defaultValue(check.Conclusion, check.Status))
			break
		}
		if check.Head != run.Candidate {
			failedCheck = fmt.Sprintf("%q ran on %s, not on the candidate", check.Name, shortSHA(check.Head))
			break
		}
	}
	handedBack := run.Pipeline.Handback == "handed-back"
	custody := run.Submitted.Head != "" && run.Submitted.Head != run.Candidate && !handedBack &&
		!slices.Contains([]string{"discarded", "rethought", "restarted"}, run.Status)
	canHandBack := custody && (run.Candidate == head || slices.Contains(inspected.Actions, "handback"))
	switch {
	case run.Status != "ci-ready":
		result.state = fmt.Sprintf("its Greenhouse run is %q", run.Status)
		if stage := defaultValue(pipeline.Failed, run.Stage); stage != "" {
			result.state += " at " + stage
		}
		result.state += `, not "ci-ready"`
		if pipeline.Reason != "" {
			result.state += " (" + pipeline.Reason + ")"
		}
	case run.Candidate != head:
		result.state = fmt.Sprintf("its Greenhouse run is ci-ready for candidate %s, not for the declared head %s", shortSHA(run.Candidate), shortSHA(head))
	case failedCheck != "":
		result.state = "its Greenhouse run is not current: required check " + failedCheck
	case inspected.Delivery.Current && inspected.Delivery.PushedHead == head:
		result.ready, result.prURL = true, inspected.Delivery.PRURL
	case inspected.Delivery.Current:
		result.state = fmt.Sprintf("its Greenhouse delivery pushed head %s, not declared head %s", shortSHA(inspected.Delivery.PushedHead), shortSHA(head))
		result.workerStep = "pipeline"
	case canHandBack:
		result.state = "its Greenhouse run is not current: the branch moved to its candidate without handback"
	case handedBack:
		result.state = "its Greenhouse run is not current: this Greenhouse version drops delivery.current after a handback"
	default:
		result.state = "its Greenhouse run is not current: delivery.current is false"
		if len(inspected.Blocked) > 0 {
			result.state += " (" + strings.Join(inspected.Blocked, "; ") + ")"
		}
	}
	options := slices.DeleteFunc(inspected.Decision.Options, func(option string) bool { return option == "discard" })
	allowed := func(action string) bool { return slices.Contains(inspected.Actions, action) }
	const resume = "Ask the Worker to continue the Greenhouse run"
	switch {
	case result.active:
		result.workerStep = "watch"
	case len(options) > 0:
		result.workerStep, result.nextStep = "ask", "Ask the Worker to answer the parked Greenhouse gate ("+strings.Join(options, ", ")+")"
	case run.Status == "paused" && !result.active:
		result.workerStep, result.nextStep = "resume", "Run `greenhouse axi resume --run "+inspected.RunID+"`"
	case allowed("recover"):
		result.workerStep, result.nextStep = "ask", resume
	case allowed("resolve-conflict"):
		result.workerStep, result.nextStep = "resolve-conflict", resume
	case allowed("rerun"):
		result.workerStep, result.nextStep = "rerun", resume
	case allowed("pipeline"), run.Status == "unconfigured":
		result.workerStep, result.nextStep = "pipeline", resume
	case run.Status == "ci-ready" && canHandBack:
		result.workerStep, result.nextStep = "handback", "Ask the Worker to hand back the Greenhouse candidate"
	case run.Status == "ci-ready" && handedBack && run.Candidate == head && failedCheck == "":
		result.workerStep, result.nextStep = "update", "Update Greenhouse with `"+greenhouseUpdateCommand+"`"
	case allowed("new") && !custody:
		result.workerStep, result.nextStep = "new", greenhouseNewRun
	}
	resolved := map[string]bool{}
	for _, resolution := range pipeline.Resolutions {
		closes := slices.Contains([]string{"", "fixed", "dispute-upheld", "deferred", "clean-review", "dismissed"}, resolution.Kind)
		resolved[resolution.Finding] = closes && resolution.Reopened == ""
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

// The command holds no double quote, because Posse's TOON output escapes it and
// the pasted command would break.
func greenhouseRequestCommand(op string) string {
	return "greenhouse axi inspect | jq -c --arg op " + op + " '{version:2,op:$op,run_id,input_id,gate_id,expected:.token,action_id:($op+(now|tostring))}' | greenhouse axi"
}

func (r greenhouseRun) workerCommand(worktree, target, intent string) string {
	quote := func(text string) string {
		return shellQuote(strings.NewReplacer("'", "’", `"`, "’", "`", "", `\`, "", "\n", " ").Replace(text))
	}
	enter := "cd " + shellQuote(worktree) + " && "
	start := "git fetch origin " + shellQuote(target) + " && greenhouse axi pipeline --intent " + quote(intent) + " --target " + shellQuote("origin/"+target) + " --wait 8m"
	switch r.workerStep {
	case "watch":
		return enter + "greenhouse axi watch --wait 1m"
	case "ask":
		return "posse signal ask " + quote("Greenhouse waits for an answer: "+r.state+". "+r.findings)
	case "update":
		return "posse signal ask " + quote("Greenhouse needs an update: "+greenhouseUpdateCommand)
	case "resume":
		return enter + "greenhouse axi resume --run " + shellQuote(r.id)
	case "pipeline":
		if r.prepared {
			return enter + "greenhouse axi pipeline --wait 8m"
		}
		return enter + start
	}
	command := enter + greenhouseRequestCommand(r.workerStep)
	if r.workerStep == "new" {
		command += " && " + start
	}
	return command
}

func (s *Service) requireGreenhouseReady(ctx context.Context, db *store.DB, project store.Project, task store.Task, heads, prURLs map[string]string) (stuck bool, err error) {
	members := []mergeMember{{project: project, task: task}}
	if project.Kind == store.ProjectKindWorkspace {
		views, err := workspaceMembers(ctx, db, project, task)
		if err != nil {
			return false, err
		}
		members = members[:0]
		for _, view := range views {
			members = append(members, mergeMember{name: view.repo.Repo, project: view.project, task: view.task, repo: &view.repo})
		}
	}
	for _, m := range members {
		head := heads[m.name]
		if m.task.MergeMode != "greenhouse" || m.merged() || head == "" {
			continue
		}
		if ahead, err := commitsAhead(ctx, m.task.WorktreePath, m.task.BaseRef, head); err != nil || ahead == 0 {
			continue
		}
		run, err := s.readGreenhouseRun(ctx, m.task.WorktreePath, head)
		if err != nil {
			return false, cli.Fail("gh_failed", m.label()+"could not read the Greenhouse run: "+err.Error(), "Run `posse signal done` again once `greenhouse axi inspect` answers").WithRetry(true)
		}
		if run.ready {
			if run.prURL == "" {
				return false, cli.Fail("gh_failed", m.label()+"Greenhouse reports no PR for a Change with commits", "Ask the Lead to inspect the Greenhouse delivery")
			}
			if declared := prURLs[m.name]; declared != "" && declared != run.prURL {
				return false, cli.Fail("usage", "Greenhouse reports PR "+run.prURL+" for "+m.name+", but `--pr` names "+declared)
			}
			prURLs[m.name] = run.prURL
			continue
		}
		if run.workerStep == "" {
			stuck = true
			continue
		}
		intent := task.Title
		if brief, err := readTaskBrief(s.Home, project, task); err == nil {
			intent += ". Done when: " + brief.DoneWhen
		}
		return false, cli.Fail("gh_failed", m.label()+run.state,
			"Run: "+run.workerCommand(m.task.WorktreePath, taskTargetBranch(m.project, m.task), intent),
			"Then finish the Greenhouse steps of the launch Brief and repeat `posse signal done`")
	}
	return stuck, nil
}

func (s *Service) refuseFailDuringGreenhouseResume(ctx context.Context, db *store.DB, project store.Project, task store.Task) error {
	members := []memberMerge{{project: project, task: task}}
	if project.Kind == store.ProjectKindWorkspace {
		var err error
		members, err = workspaceMembers(ctx, db, project, task)
		if err != nil {
			return err
		}
	}
	for _, member := range members {
		if member.task.MergeMode != "greenhouse" || member.repo.State == store.TaskRepoMerged {
			continue
		}
		if ahead, err := commitsAhead(ctx, member.task.WorktreePath, member.task.BaseRef, "HEAD"); err != nil || ahead == 0 {
			continue
		}
		run, err := s.readGreenhouseRun(ctx, member.task.WorktreePath, "")
		if err != nil || !automaticResumePlanned(run.autoResumeAt) || run.status != "paused" {
			continue
		}
		return cli.Fail("gh_failed", mergeMember{name: member.repo.Repo}.label()+"Greenhouse paused: "+run.state+"; automatic resume at "+run.autoResumeAt,
			"Run `greenhouse axi watch --run "+run.id+" --wait 1m` and repeat it until the run resumes", "Run `posse signal ask \"<reason unrelated to Greenhouse>\"` if the problem is unrelated to Greenhouse")
	}
	return nil
}

func (s *Service) raiseGreenhouseBlocked(ctx context.Context, db *store.DB, task store.Task, members []mergeMember, heads string) (bool, error) {
	blocked := false
	for _, m := range members {
		if !m.changed || m.merged() || m.task.MergeMode != "greenhouse" {
			continue
		}
		run, err := s.readGreenhouseRun(ctx, m.task.WorktreePath, m.head)
		unread, now := m.task.WorktreePath+m.head, currentTime()
		since, _ := s.refused.LoadOrStore(unread, now)
		if err == nil {
			s.refused.Delete(unread)
			if run.ready {
				continue
			}
		}
		blocked = true
		if run.active || err != nil && now-since.(int64) < refusalWait.Milliseconds() {
			continue
		}
		id := taskIDString(task.Seq)
		next := "Run `posse send " + id + " 'Run posse signal done again and follow its refusal.'`"
		switch run.workerStep {
		case "update":
			next = run.nextStep
		case "":
			next = "Run `posse merge " + id + " --execute` to ask the User about merging without Greenhouse"
		}
		summary, key := fmt.Sprintf("%s cannot merge: %s%s. %s", task.Title, m.label(), run.state, next), "not_mergeable:"
		if err != nil {
			summary, key = fmt.Sprintf("%s is done, but Posse cannot read its Greenhouse run: %s%v", id, m.label(), err), "greenhouse_unreadable:"
		}
		_, err = db.RaiseNotice(ctx, store.Notice{
			ProjectID: task.ProjectID, TaskID: task.ID, Kind: "task_stuck", Summary: summary,
			DataJSON: `{"posture":"not_mergeable"}`, CreatedAt: currentTime(),
		}, key+heads)
		if err != nil {
			return true, err
		}
	}
	return blocked, nil
}

func (s *Service) greenhouseGate(ctx context.Context, db *store.DB, task store.Task, m mergeMember, observation store.PRObservation) (bypassDecision int64, err error) {
	run, err := s.readGreenhouseRun(ctx, m.task.WorktreePath, m.head)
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
		return 0, cli.Fail("gh_failed", detail+"; no CI is configured, so it cannot merge without Greenhouse", defaultValue(run.nextStep, greenhouseNewRun))
	}
	question := fmt.Sprintf("Merge %s (%s) without Greenhouse? %sCI checks are green at %s, but %s. %s", taskIDString(task.Seq), task.Title, m.label(), shortSHA(m.head), run.state, run.findings)
	approved, err := db.ApprovedGreenhouseBypass(ctx, task.ID, m.scope, question)
	if err == nil {
		return approved.ID, nil
	}
	if !store.IsNotFound(err) {
		return 0, err
	}
	decision, err := db.RequireMergeDecision(ctx, task.ProjectID, task.ID, m.scope, question, true)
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
		detail := "no CI is configured and the pull request is not ready to merge, so no Decision is pending yet"
		if observationReady(observation, m.task.PRURL, m.head) {
			question := fmt.Sprintf("Merge %s? %shead %s is ready to merge; no CI configured; needs the User's approval", task.Title, m.label(), shortSHA(m.head))
			decision, err := db.RequireMergeDecision(ctx, task.ProjectID, task.ID, m.scope, question, false)
			if err != nil {
				return err
			}
			detail = fmt.Sprintf("no CI is configured; Decision %d asks the User to approve this merge", decision.ID)
		}
		return cli.Fail("merge_needs_approval", detail)
	}
	return nil
}
