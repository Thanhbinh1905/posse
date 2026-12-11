package app

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

// applyDecision performs only the action the User already chose. Repeating it
// after a crash is safe: discarded refs and torn-down Tasks stay absent.
func (s *Service) applyDecision(out *axi.Context, args []string) error {
	if len(args) != 1 {
		return axi.Usage("apply requires one answered Decision id")
	}
	id, err := strconv.ParseInt(args[0], 10, 64)
	if err != nil || id < 1 {
		return axi.Usage("apply requires a positive Decision id")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(out.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLead(out.Context, db, project); err != nil {
		return err
	}
	decision, err := db.Decision(out.Context, project.ID, id)
	if err != nil {
		return err
	}
	cfg, err := s.prepareTaskProject(out.Context, db, project, decision.TaskID)
	if err != nil {
		return err
	}
	if decision, err = db.Decision(out.Context, project.ID, id); err != nil {
		return err
	}
	if decision.AnsweredAt == 0 {
		return axi.Failure("decision_refused", "Decision has not been answered by the User", false)
	}
	task, err := db.TaskByID(out.Context, project.ID, decision.TaskID)
	if err != nil {
		return err
	}
	if reason := store.BudgetDecisionStaleReason(decision, task, time.Now().Format(time.DateOnly)); reason != "" {
		return axi.Failure("decision_refused", "budget Decision is obsolete: "+reason, false)
	}
	switch decision.Kind {
	case "worker_question":
		if decision.Answer != "retry" && decision.Answer != "stop" {
			break
		}
		noticeID, err := greenhouseDecisionNoticeID(decision.Origin)
		if err != nil {
			break
		}
		var repository, head string
		err = db.QueryRowContext(out.Context, `SELECT json_extract(data_json,'$.repo'),json_extract(data_json,'$.head') FROM notices WHERE id=? AND task_id=? AND kind='needs_decision'`, noticeID, task.ID).Scan(&repository, &head)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return err
		}
		if decision.Answer == "stop" {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "stopped"}})
		}
		if err := s.authorizeGreenhouseRetry(out.Context, db, project, task, decision.ID, repository, head); err != nil {
			return err
		}
		if err := s.startReviewRound(out, db, home, project, task, "", "", true); err != nil {
			return err
		}
		return nil
	case "teardown_dependants":
		if task.State != store.StateTornDown {
			return axi.Failure("decision_refused", "teardown dependant Decision no longer applies", false)
		}
		if decision.Answer == "re-point" && !strings.HasPrefix(decision.AnswerReason, "to=") {
			return axi.Failure("decision_refused", "re-point requires a replacement Task ID", false, "Answer with `posse decide <id> re-point --to tN`")
		}
		if err := s.applyTeardownDependantsDecision(out.Context, db, project, cfg, decision); err != nil {
			return axi.Failure("decision_refused", err.Error(), false)
		}
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: decision.Answer}})
	case "dependency":
		if task.State != store.StateQueued {
			return axi.Failure("decision_refused", "dependency Decision no longer applies to this queued Task", false)
		}
		switch decision.Answer {
		case "cancel":
			if err := db.Transition(out.Context, task.ID, store.StateQueued, store.StateTornDown, "cli", "Canceled before Worker dispatch"); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		case "drop-prerequisite-and-run":
			parts := strings.Split(decision.Origin, ":")
			if len(parts) < 4 || parts[0] != "dependency" || parts[1] != taskIDString(task.Seq) {
				return axi.Failure("decision_refused", "dependency Decision binding is invalid", false)
			}
			plan, err := task.AdmittedPlan()
			if err != nil || plan == nil {
				return axi.Failure("decision_refused", "queued Task has no admitted plan", false)
			}
			revised, err := plan.WithoutDependency(parts[2], parts[3])
			if err != nil {
				return axi.Failure("decision_refused", err.Error(), false)
			}
			if err := db.ReviseTaskPlan(out.Context, task, revised); err != nil {
				return err
			}
			if _, err := s.refillQueuedTasks(out.Context, db, project, cfg, false); err != nil {
				return err
			}
			updated, err := db.TaskByID(out.Context, project.ID, task.ID)
			if err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: string(updated.State)}, {Key: "plan_revision", Value: revised.Revision}})
		default:
			return axi.Failure("decision_refused", "unknown dependency Decision answer", false)
		}
	case "merge_ready":
		if decision.Answer == "discard" && task.State == store.StateTornDown {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		if decision.Answer != "discard" {
			state := "waiting"
			if decision.Answer == "merge" {
				state = "merge_ready"
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: state}, {Key: "help", Value: []any{"Run `posse merge " + taskIDString(task.Seq) + " --execute` to Merge this Task, or answer `discard` to tear it down"}}})
		}
		if !canDiscardFromDecision(decision.Kind, task.State) || task.Launches != decision.TaskLaunches {
			return axi.Failure("decision_refused", "merge-ready Decision no longer applies to this Task state or Worker launch", false)
		}
		if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
			return err
		}
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
	case "worker_exited":
		if decision.Answer == "discard" && task.State == store.StateTornDown {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		if task.Launches != decision.TaskLaunches || (task.State != store.StateDone && task.State != store.StateMerging) {
			return axi.Failure("decision_refused", "worker-exited Decision no longer applies to this Task state or Worker launch", false)
		}
		if decision.Answer == "relaunch" {
			if _, err := s.relaunchTask(out.Context, db, home, project, cfg, task, ""); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "working"}})
		}
		if decision.Answer == "discard" {
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
	case "recovery":
		if decision.Answer == "relaunch" {
			if task.State == store.StateWorking || task.State == store.StateTornDown {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: string(task.State)}})
			}
			if _, err := s.relaunchTask(out.Context, db, home, project, cfg, task, ""); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "working"}})
		}
		if decision.Answer == "preserve" {
			plan, err := task.AdmittedPlan()
			if err != nil {
				return admittedPlanFailure(err)
			}
			if plan == nil || plan.Execution.Mode != "in-place" {
				return axi.Failure("decision_refused", "preserve is available only for in-place recovery", false)
			}
			if task.State == store.StateTornDown {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, false, decision.UserQuote); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}, {Key: "source_preserved", Value: true}})
		}
		if decision.Answer == "discard" {
			if task.State == store.StateTornDown {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			if !canDiscardFromDecision(decision.Kind, task.State) {
				return axi.Failure("decision_refused", "recovery Decision cannot discard a Task in state "+string(task.State), false)
			}
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
	case "budget":
		switch decision.Answer {
		case "continue":
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "continued"}})
		case "interrupt":
			message := "Stop work now and report completion with `posse signal done`. The User selected interrupt after a token budget was exceeded. Do not continue work."
			if err := s.sendInterrupt(out, db, project, task, message, "token budget exceeded", cfg); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "interrupted"}})
		default:
			return axi.Failure("decision_refused", "unknown budget Decision answer", false)
		}
	case "quota":
		if decision.Answer == "discard" && task.State == store.StateTornDown {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		if task.Launches != decision.TaskLaunches || !store.QuotaDecisionState(task.State) {
			return axi.Failure("decision_refused", "quota Decision no longer applies to this Task state or Worker launch", false)
		}
		switch decision.Answer {
		case "relaunch":
			if _, err := s.relaunchTask(out.Context, db, home, project, cfg, task, ""); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "working"}})
		case "discard":
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		default:
			return axi.Failure("decision_refused", "unknown quota Decision answer", false)
		}
	case "review_dispute":
		parts := strings.Split(decision.Origin, ":")
		if len(parts) != 4 || parts[0] != "review_dispute" {
			return axi.Failure("decision_refused", "Greenhouse dispute Decision binding is invalid", false)
		}
		taskID, taskErr := strconv.ParseInt(parts[1], 10, 64)
		findingID, findingErr := strconv.Atoi(parts[2])
		if taskErr != nil || findingErr != nil || taskID != task.ID || findingID < 1 || task.Type != "change" {
			return axi.Failure("decision_refused", "Greenhouse dispute Decision binding is invalid", false)
		}
		digest := sha256.Sum256(decision.Evidence)
		if len(decision.Evidence) == 0 || len(decision.Evidence) > 64*1024 || hex.EncodeToString(digest[:]) != decision.EvidenceDigest {
			return axi.Failure("decision_refused", "stored Greenhouse dispute evidence failed its digest check", false)
		}
		finding, err := db.ProviderFindingForTask(out.Context, task.ID, findingID)
		if err != nil || finding.Severity != "P0" && finding.Severity != "P1" {
			return axi.Failure("decision_refused", "the Greenhouse finding no longer matches the dispute Decision", false)
		}
		targets, err := changeCandidateTargets(out.Context, db, project, task)
		if err != nil {
			return err
		}
		head := ""
		for _, target := range targets {
			if target.Repository == finding.Repository {
				head = target.Commit
				break
			}
		}
		if head != parts[3] || finding.HeadSHA != head {
			return axi.Failure("decision_refused", "the Task head changed after the Greenhouse dispute Decision was created", false)
		}
		if finding.State == "withdrawn" && decision.Answer != "withdraw" {
			return axi.Failure("decision_refused", "the Greenhouse finding was already withdrawn", false)
		}
		switch decision.Answer {
		case "withdraw":
			if decision.AnswerActor != "user" || decision.UserQuote == "" {
				return axi.Failure("decision_refused", "withdrawing a Greenhouse finding requires the User's Decision", false)
			}
			if err := db.WithdrawProviderFinding(out.Context, task.ID, int64(findingID), decision.ID, decision.EvidenceDigest, decision.UserQuote); err != nil {
				return axi.Failure("decision_refused", err.Error(), false)
			}
			allPassed := len(targets) > 0
			for _, target := range targets {
				passed, err := db.GreenhouseGatePass(out.Context, task.ID, target.Repository, target.Commit, greenhouseBlockAt(task))
				if err != nil {
					return err
				}
				allPassed = allPassed && passed
			}
			if allPassed {
				if err := db.ObsoletePendingReviewCapDecisions(out.Context, task.ID, decision.ID); err != nil {
					return err
				}
				body := fmt.Sprintf("[Posse-generated instruction] The User withdrew all blocking Greenhouse findings for Task head %s. Publish this exact head with `posse publish \"%s\"`; do not change the branch before publishing. Do not add closing links; publication closing links come only from this Task's ticket.", shortSHA(head), task.Title)
				signals, err := db.TaskSignals(out.Context, task.ID, 100)
				if err != nil {
					return err
				}
				var lastDone int64
				for _, signal := range signals {
					if signal.Verb == "done" {
						lastDone = signal.At
						break
					}
				}
				_, queued, err := db.QueueMessageOnceAfter(out.Context, task.ID, body, true, lastDone)
				if err != nil {
					return err
				}
				if queued {
					if _, err := db.CreateNotice(out.Context, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "greenhouse_publish_queued", Summary: fmt.Sprintf("%s: User withdrew the blocking Greenhouse findings at %s; Posse queued publication", task.Title, shortSHA(head)), DataJSON: marshalJSON(map[string]string{"head": head})}); err != nil {
						return err
					}
				}
			}
		case "keep":
		default:
			return axi.Failure("decision_refused", "unknown Greenhouse dispute Decision answer", false)
		}
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "finding", Value: "F-" + strconv.Itoa(findingID)}, {Key: "state", Value: decision.Answer}})
	case "greenhouse_coverage":
		if decision.Answer == "hold" {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "held"}})
		}
		repository, head, ok := parseGreenhouseCoverageDecisionOrigin(decision.Origin, task.Seq)
		if !ok || len(head) != 40 && len(head) != 64 || decision.Answer != "accept-coverage-at-exact-head" {
			return axi.Failure("decision_refused", "Greenhouse coverage Decision binding is invalid", false)
		}
		actual := ""
		if project.IsWorkspace() {
			members, err := greenhouseWorkspacePendingHeads(out.Context, db, project, task)
			if err != nil {
				return err
			}
			for _, member := range members {
				if member.Repository == repository {
					actual = member.Head
					break
				}
			}
		} else {
			if repository != project.Name {
				return axi.Failure("decision_refused", "Greenhouse coverage Decision repository does not match this Project", false)
			}
			actual, err = taskBranchAuthorHead(out.Context, project.Root, task.Branch)
			if err != nil {
				return err
			}
		}
		if actual == "" {
			return axi.Failure("decision_refused", "Greenhouse coverage Decision no longer names a changed Member", false)
		}
		if actual != head {
			return axi.Failure("decision_refused", "Task head changed after the partial Greenhouse review; request a new exact-head review", false)
		}
		var reviewedPartial bool
		if err := db.QueryRowContext(out.Context, `SELECT EXISTS(SELECT 1 FROM notices WHERE task_id=? AND kind='greenhouse_partial_review' AND json_extract(data_json,'$.repo')=? AND json_extract(data_json,'$.head')=? AND json_array_length(json_extract(data_json,'$.result.uncovered'))>0)`, task.ID, repository, head).Scan(&reviewedPartial); err != nil {
			return err
		}
		if !reviewedPartial {
			return axi.Failure("decision_refused", "no partial Greenhouse review covers this exact head", false)
		}
		if err := db.RecordGreenhouseCoverageDisposition(out.Context, task.ID, decision.ID, head, decision.Origin, decision.UserQuote, decision.AnswerActor, decision.AnswerReason); err != nil {
			return err
		}
		if err := queueSettledReviewStep(out.Context, db, project, task, "Accepted Greenhouse coverage for Member "+repository+" at exact head "+shortSHA(head)); err != nil {
			return err
		}
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "accepted-coverage"}, {Key: "repository", Value: repository}, {Key: "head", Value: head}})
	case "review_cap":
		taskRef, expectedHead, ok := parseReviewCapOrigin(decision.Origin)
		if !ok || taskRef != taskIDString(task.Seq) || task.Type != "change" {
			return axi.Failure("decision_refused", "Review cap Decision binding is invalid", false)
		}
		actual, err := currentReviewCapHead(out.Context, db, project, task)
		if err != nil {
			return err
		}
		if actual.Head != expectedHead {
			return axi.Failure("decision_refused", "the candidate head changed after this Review cap Decision", false,
				"Run `posse decisions` to find the Review cap Decision for the current candidate. It needs a separate answer.")
		}
		if decision.Answer == "final-fix" {
			grant, err := db.ReviewCapGrant(out.Context, task.ID)
			if err == nil {
				if grant.DecisionID != decision.ID {
					return axi.Failure("review_final_fix_spent", "the one final repair and Review allowance belongs to another Decision", false)
				}
				var result axi.Object
				if err := json.Unmarshal([]byte(grant.ResultJSON), &result); err != nil {
					return err
				}
				return out.Print(result)
			}
			if !store.IsNotFound(err) {
				return err
			}
		}
		switch decision.Answer {
		case "accept-head":
			if err := requireReviewCapCandidateTargetsCurrent(out.Context, db, project, task, actual.Targets); err != nil {
				return err
			}
			heads := make([]string, len(actual.Targets))
			for i, target := range actual.Targets {
				heads[i] = target.Commit
			}
			if err := db.RecordReviewDisposition(out.Context, task.ID, decision.ID, heads, decision.UserQuote, userDispositionBlockAt(task), decision.AnswerActor, decision.AnswerReason); err != nil {
				return err
			}
			if err := queueSettledReviewStep(out.Context, db, project, task, "Authorized acceptance of the candidate head at the Review cap of Task "+taskIDString(task.Seq)); err != nil {
				return err
			}
			help := []any{}
			if task.State == store.StateWorking {
				for _, target := range actual.Targets {
					repoFlag := ""
					repository := ""
					if project.IsWorkspace() {
						repository = target.Repository
						repoFlag = " --repo " + repository
					}
					if !fullPipelineSelected(task, repository) {
						continue
					}
					help = append(help, fmt.Sprintf("In the private candidate checkout for %s, run `posse validate test%s`, `posse validate docs%s` and `posse validate lint%s`, then run `posse publish%s` to promote it. These required stages are not waived by accepting the head.", shortSHA(target.Commit), repoFlag, repoFlag, repoFlag, repoFlag))
				}
			}
			if len(actual.Targets) > 1 {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "accepted-head"}, {Key: "heads", Value: actual.Targets}, {Key: "help", Value: help}})
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "accepted-head"}, {Key: "head", Value: expectedHead}, {Key: "help", Value: help}})
		case "final-fix":
			queued, err := s.queueReviewFix(out.Context, db, project, task, nil, true)
			var failure *axi.Error
			empty := errors.As(err, &failure) && failure.Code == "review_fix_empty"
			duplicate := failure != nil && failure.Code == "review_fix_duplicate"
			if err != nil && !empty && !duplicate {
				return err
			}
			usage, err := db.ReviewCapUsage(out.Context, task.ID)
			if err != nil {
				return err
			}
			state := "final-fix-queued"
			if empty {
				state = "final-review-ready"
			}
			result := axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: state}, {Key: "message", Value: queued.MessageID}, {Key: "patterns", Value: queued.Selected}, {Key: "help", Value: []any{"After repair, run `posse review start " + taskIDString(task.Seq) + "`; one final Review is allowed, not acceptance"}}}
			grant, err := db.RecordReviewCapGrant(out.Context, store.ReviewCapGrant{TaskID: task.ID, DecisionID: decision.ID, Round: usage.ReviewRounds + 1, ResultJSON: marshalJSON(result)})
			if err != nil {
				return err
			}
			if _, err := db.CreateNotice(out.Context, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "review_cap_final_review", Summary: "One final independent Review authorized; this is not head acceptance", DataJSON: marshalJSON(map[string]any{"decision": id, "round": grant.Round})}); err != nil {
				return err
			}
			return out.Print(result)
		case "rethink":
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "rethink"}, {Key: "help", Value: []any{"Create a new Change Brief with `supersedes: " + taskIDString(task.Seq) + "`, then run `posse start --brief <file>`; inherited findings stay visible without being reported again.", "The capped Task remains unchanged; use the normal discard or Orphan path when appropriate."}}})
		case "discard":
			if task.State == store.StateTornDown {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			option := teardownOptions{}
			if decision.AnswerActor == "lead" {
				option.capDecision = decision.ID
			}
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote, option); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		default:
			return axi.Failure("decision_refused", "unknown Review cap Decision answer", false)
		}
	case "review":
		if decision.Answer == "ignore" {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "ignored"}})
		}
		target := task
		if task.ReviewsTaskID != 0 {
			target, err = db.TaskByID(out.Context, project.ID, task.ReviewsTaskID)
			if err != nil {
				return err
			}
		}
		if target.State == store.StateTornDown || target.State == store.StateMerged {
			return axi.Failure("decision_refused", "review target is already finished", false)
		}
		// The answer authorizes sharing the findings, not merging a Change Task.
		file := "findings.toon"
		if task.Type == "review" {
			file = "report.md"
		}
		path := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), file)
		message := "User chose " + decision.Answer + " for findings on " + task.Title + ". Read " + path + " and carry out the chosen response before reporting done."
		if err := db.QueueDecisionMessage(out.Context, decision, target.ID, message); err != nil {
			return err
		}
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "queued"}, {Key: "task", Value: taskIDString(target.Seq)}})
	case "orphan":
		if strings.HasPrefix(decision.Origin, "orphan:unrecoverable:") {
			if decision.Answer == "repair" {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "help", Value: []any{"Repair the Sandbox, then run `posse teardown " + taskIDString(task.Seq) + "` to retry Teardown"}}})
			}
			if task.State == store.StateTornDown {
				if err := db.ObsoleteAppliedOrphanDecision(out.Context, decision.ID); err != nil {
					return err
				}
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			if !store.IsApprovedDiscardSourceState(task.State) {
				return axi.Failure("decision_refused", "Task cannot be discarded in state "+string(task.State), false)
			}
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
				return err
			}
			if err := db.ObsoleteAppliedOrphanDecision(out.Context, decision.ID); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		if decision.Answer == "discard" {
			target := project.Root
			ref := strings.TrimPrefix(decision.Origin, "orphan:")
			if project.IsWorkspace() {
				name, branch, ok := strings.Cut(ref, ":")
				if !ok {
					return fmt.Errorf("invalid workspace Orphan origin")
				}
				member, err := projectTarget(out.Context, db, project, name)
				if err != nil {
					return err
				}
				target, ref = member.Root, branch
			}
			branchRef := "refs/heads/" + ref
			sha, err := gitOutput(out.Context, target, "rev-parse", "--verify", branchRef)
			if err == nil {
				if _, err = gitOutput(out.Context, target, "update-ref", "-d", branchRef, sha); err != nil {
					return err
				}
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "orphan_discarded"}})
		}
		branch := strings.TrimPrefix(decision.Origin, "orphan:")
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "orphan", Value: branch}, {Key: "help", Value: []any{"Write a Change Brief for the follow-up and run `posse start --brief <file> [--name <display-name>] --from-orphan " + strconv.FormatInt(id, 10) + "`"}}})
	case "pr_closed":
		if decision.Answer == "discard" {
			if task.State == store.StateTornDown {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			if !strings.HasPrefix(decision.Origin, "pr_closed:invalid:") {
				if err := s.pollProjectPullRequests(out.Context, db, project, cfg, true); err != nil {
					return err
				}
				task, err = db.TaskByID(out.Context, project.ID, task.ID)
				if err != nil {
					return err
				}
				if task.State == store.StateMerged || task.State == store.StateTornDown {
					return axi.Failure("decision_refused", "Task has merged; use normal Teardown so unmerged work is preserved", false)
				}
				url := closedPRDecisionURL(decision.Origin)
				state := ""
				if !project.IsWorkspace() {
					observation, observationErr := db.LatestPRObservation(out.Context, task.ID)
					if observationErr != nil {
						return observationErr
					}
					if observation.PRURL == url {
						state = observation.State
					}
				} else {
					repos, reposErr := db.TaskRepos(out.Context, task.ID)
					if reposErr != nil {
						return reposErr
					}
					for _, repo := range repos {
						if repo.PRURL != url {
							continue
						}
						observation, observationErr := db.LatestMemberPRObservation(out.Context, task.ID, repo.Repo)
						if observationErr != nil {
							return observationErr
						}
						state = observation.State
						break
					}
				}
				if state != "CLOSED" {
					return axi.Failure("decision_refused", "the PR is no longer verified closed; inspect its current state before discarding", true)
				}
			}
			if err := s.requireNoLiveTaskAgent(out.Context, project, task); err != nil {
				return err
			}
			if !canDiscardFromDecision(decision.Kind, task.State) {
				return axi.Failure("decision_refused", "closed-PR Decision cannot discard a Task in state "+string(task.State), false)
			}
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		url := closedPRDecisionURL(decision.Origin)
		target := project.Root
		memberName := ""
		if project.IsWorkspace() {
			members, err := workspaceMembers(out.Context, db, project, task)
			if err != nil {
				return err
			}
			for _, member := range members {
				if member.repo.PRURL == url {
					target, memberName = member.target.Root, member.repo.Repo
					break
				}
			}
			if memberName == "" {
				return axi.Failure("decision_refused", "closed Member PR is no longer recorded on this Task", false)
			}
		}
		var observation store.PRObservation
		if project.IsWorkspace() {
			observation, err = db.LatestMemberPRObservation(out.Context, task.ID, memberName)
		} else {
			observation, err = db.LatestPRObservation(out.Context, task.ID)
		}
		invalidURL := store.IsNotFound(err)
		if err != nil && !invalidURL {
			return err
		}
		if err == nil && observation.State == "CLOSED" {
			forge, err := forgeForRepository(out.Context, target, cfg, memberName)
			if err != nil {
				return err
			}
			if forge.Kind == "github" {
				if output, err := commandOutputArgs(out.Context, target, "gh", "pr", "reopen", url); err != nil {
					return axi.Failure("pr_reopen_failed", "could not reopen pull request", true, output)
				}
			} else {
				return axi.Failure("pr_reopen_failed", "reopen the merge request on the forge before applying the Decision", true)
			}
		}
		if err := s.pollProjectPullRequests(out.Context, db, project, cfg, true); err != nil {
			return err
		}
		task, err = db.TaskByID(out.Context, project.ID, task.ID)
		if err != nil {
			return err
		}
		if task.State == store.StateMerging || task.State == store.StateDone {
			if err := db.Transition(out.Context, task.ID, task.State, store.StateWorking, "lead", "User chose to reopen and relaunch"); err != nil {
				return err
			}
			task.State = store.StateWorking
		}
		if task.State == store.StateMerged || task.State == store.StateTornDown {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: string(task.State)}})
		}
		relaunched, err := s.relaunchTask(out.Context, db, home, project, cfg, task, "")
		if err != nil {
			return err
		}
		if invalidURL {
			if _, err := s.herdrCall(out.Context, "agent.prompt", map[string]any{"target": relaunched.Pane, "text": "The previous URL " + url + " was not a pull request. Publish a real pull request for this Task and report its new URL with `posse signal done`."}); err != nil {
				return err
			}
		}
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "working"}})
	}
	return axi.Failure("decision_refused", "this Decision has no apply action", false)
}

func greenhouseDecisionNoticeID(origin string) (int64, error) {
	value, ok := strings.CutPrefix(origin, "notice:")
	if !ok {
		return 0, errors.New("not a Greenhouse Notice Decision")
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id < 1 {
		return 0, errors.New("invalid Greenhouse Notice Decision origin")
	}
	return id, nil
}

func (s *Service) authorizeGreenhouseRetry(ctx context.Context, db *store.DB, project store.Project, task store.Task, decisionID int64, repository, head string) error {
	var current string
	if project.IsWorkspace() {
		members, err := greenhouseWorkspacePendingHeads(ctx, db, project, task)
		if err != nil {
			return err
		}
		for _, member := range members {
			if member.Repository == repository {
				current = member.Head
				break
			}
		}
	} else if repository == project.Name {
		var err error
		current, err = lockedTaskBranchAuthorHead(ctx, db, project.Root, task.Branch)
		if err != nil {
			return err
		}
	}
	if current == "" || current != head {
		return axi.Failure("decision_refused", "Greenhouse retry Decision no longer names the current Task head", false)
	}
	return db.RecordGreenhouseReviewDecisionRetry(ctx, project.ID, task.ID, decisionID, repository, head)
}

func canDiscardFromDecision(kind string, state store.State) bool {
	if !store.IsApprovedDiscardSourceState(state) {
		return false
	}
	switch kind {
	case "recovery":
		return state == store.StateFailed || state == store.StateLost
	case "worker_exited":
		return state == store.StateDone || state == store.StateMerging
	case "merge_ready":
		return state == store.StateDone || state == store.StateMerging
	case "pr_closed":
		return state != store.StateReported && state != store.StateMerged
	case "orphan":
		return true
	case "quota":
		return store.QuotaDecisionState(state)
	default:
		return false
	}
}
