package app

import (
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
	case "teardown_dependants":
		if task.State != store.StateClosed {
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
			if err := db.CloseTask(out.Context, task.ID, store.ClosedDiscarded); err != nil {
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
		if decision.Answer == "discard" && task.State == store.StateClosed {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		if decision.Answer != "discard" {
			state := "waiting"
			if decision.Answer == "merge" {
				state = "merge_ready"
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: state}, {Key: "help", Value: []any{"Run `posse merge " + taskIDString(task.Seq) + " --execute` to Merge this Task, or answer `discard` to tear it down"}}})
		}
		if !canDiscardFromDecision(decision.Kind, task) || task.Launches != decision.TaskLaunches {
			return axi.Failure("decision_refused", "merge-ready Decision no longer applies to this Task state or Worker launch", false)
		}
		if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
			return err
		}
		return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
	case "worker_exited":
		if decision.Answer == "discard" && task.State == store.StateClosed {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		if task.Launches != decision.TaskLaunches || !task.Done() {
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
			if task.State == store.StateClosed {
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
			if task.State == store.StateClosed {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, false, decision.UserQuote); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}, {Key: "source_preserved", Value: true}})
		}
		if decision.Answer == "discard" {
			if task.State == store.StateClosed {
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			if !canDiscardFromDecision(decision.Kind, task) {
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
		if decision.Answer == "discard" && task.State == store.StateClosed {
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		if task.Launches != decision.TaskLaunches || task.State != store.StateActive {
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
		if target.State == store.StateClosed || target.Merged() {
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
			if task.State == store.StateClosed {
				if err := db.ObsoleteAppliedOrphanDecision(out.Context, decision.ID); err != nil {
					return err
				}
				return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
			}
			if task.Merged() {
				return axi.Failure("decision_refused", "a merged Task cannot be discarded", false)
			}
			if _, err := s.teardownTask(out.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
				return err
			}
			if err := db.ObsoleteAppliedOrphanDecision(out.Context, decision.ID); err != nil {
				return err
			}
			return out.Print(axi.Object{{Key: "decision", Value: id}, {Key: "state", Value: "torn-down"}})
		}
		return axi.Failure("decision_refused", "branch Orphan Decisions were removed", false)
	case "pr_closed":
		if decision.Answer == "discard" {
			if task.State == store.StateClosed {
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
				if task.Merged() || task.State == store.StateClosed {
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
			if !canDiscardFromDecision(decision.Kind, task) {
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
		if task.Merged() || task.State == store.StateClosed {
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

func canDiscardFromDecision(kind string, task store.Task) bool {
	if task.State != store.StateActive || task.Merged() {
		return false
	}
	switch kind {
	case "recovery":
		return !task.Done()
	case "worker_exited", "merge_ready":
		return task.Done()
	case "pr_closed":
		return !reportedTask(task)
	case "orphan", "quota":
		return true
	default:
		return false
	}
}
