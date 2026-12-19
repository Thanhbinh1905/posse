package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) raiseNoticeDecisions(ctx context.Context, db *store.DB, project store.Project) error {
	if err := s.raiseMergeReady(ctx, db, project); err != nil {
		return err
	}
	if err := db.ObsoleteResolvedDecisions(ctx, project.ID); err != nil {
		return err
	}
	notices, err := db.DecisionSourceNotices(ctx, project.ID)
	if err != nil {
		return err
	}
	cfg, err := config.LoadReadOnly(s.Home, project.Name)
	if err != nil {
		return configFailure(err)
	}
	pending, err := db.Decisions(ctx, project.ID, false)
	if err != nil {
		return err
	}
	for _, decision := range pending {
		if decision.Kind != "merge" {
			continue
		}
		task, err := db.TaskByID(ctx, project.ID, decision.TaskID)
		if err != nil {
			return err
		}
		plan, err := task.AdmittedPlan()
		if err != nil {
			return admittedPlanFailure(err)
		}
		if mergeAuthorityAtAction(task, plan, cfg) {
			if err := db.ObsoletePendingMergeReadyDecisions(ctx, task.ID, store.MergeGrantDecisionObsoleteReason); err != nil {
				return err
			}
		}
	}
	through := int64(0)
	for _, notice := range notices {
		through = notice.ID
		if notice.TaskID == 0 || notice.Kind != "merge_ready" {
			continue
		}
		task, err := db.TaskByID(ctx, project.ID, notice.TaskID)
		if err != nil {
			return err
		}
		plan, err := task.AdmittedPlan()
		if err != nil {
			return admittedPlanFailure(err)
		}
		if !task.Done() || mergeAuthorityAtAction(task, plan, cfg) {
			continue
		}
		origin := fmt.Sprintf("notice:%d", notice.ID)
		if err := db.ReviveMergeReadyDecision(ctx, project.ID, origin); err != nil {
			return err
		}
		if _, err := db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: project.ID, TaskID: task.ID, Origin: origin, Kind: "merge", Question: "Merge " + task.Title + "? " + notice.Summary, Options: []string{"approve", "decline"}}); err != nil {
			return err
		}
	}
	if through > 0 {
		return db.AdvanceDecisionNoticeCursor(ctx, project.ID, through)
	}
	return nil
}

func raiseDiscardDecision(ctx context.Context, db *store.DB, project store.Project, task store.Task, work string) error {
	if work == "" {
		work = "it holds no unmerged work"
	}
	question := "Discard " + taskIDString(task.Seq) + " (" + taskDisplayName(task) + ")? " + strings.ToUpper(work[:1]) + work[1:] + ". Approve the discard, or keep the work and start a new Task from its branch."
	decision, err := db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: project.ID, TaskID: task.ID, Origin: fmt.Sprintf("discard:%d:%x", task.ID, sha256.Sum256([]byte(question))), Kind: "discard", Question: question, Options: []string{"approve", "keep"}})
	if err != nil {
		return err
	}
	if _, err := db.RaiseNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "discard_ready", Summary: fmt.Sprintf("Decision #%d: %s", decision.ID, question), DataJSON: marshalJSON(map[string]any{"decision_id": decision.ID}), CreatedAt: currentTime()}, strconv.FormatInt(decision.ID, 10)); err != nil {
		return err
	}
	return axi.Failure("discard_needs_quote", question, false, fmt.Sprintf("Ask the User, then run `posse decide %d approve --user-approved \"<User's words>\"`", decision.ID))
}

func (s *Service) decisions(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("decisions", args, map[string]flagSpec{"all": {boolean: true}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 0 {
		return axi.Usage("decisions takes no positional arguments")
	}
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLeadOrUser(ctx.Context, db, project); err != nil {
		return err
	}
	if err := s.raiseNoticeDecisions(ctx.Context, db, project); err != nil {
		return err
	}
	items, err := db.Decisions(ctx.Context, project.ID, !parsed.Bool("all"))
	if err != nil {
		return err
	}
	rows := make([]any, 0, len(items))
	for _, item := range items {
		rows = append(rows, decisionOutput(ctx.Context, db, project.ID, item))
	}
	help := "Answer a merge or discard Decision with `posse decide <decision> approve --user-approved \"<User's words>\"`, and a question with `posse decide <decision> \"<answer>\"`"
	return ctx.Print(axi.Object{{Key: "decisions", Value: rows}, {Key: "help", Value: []any{help}}})
}

func decisionOutput(ctx context.Context, db *store.DB, projectID int64, d store.Decision) map[string]any {
	return map[string]any{
		"id": d.ID, "kind": d.Kind, "task_id": noticeTaskID(ctx, db, projectID, d.TaskID),
		"question": d.Question, "options": d.Options, "answer": d.Answer, "user_quote": d.UserQuote,
		"answer_actor": d.AnswerActor, "created_at": d.CreatedAt, "answered_at": d.AnsweredAt,
		"obsolete_at": d.ObsoleteAt, "obsolete_reason": d.ObsoleteReason,
	}
}

func (s *Service) requireLeadOrUser(ctx context.Context, db *store.DB, project store.Project) error {
	role := s.configCallerRole(ctx, db)
	if role == "worker" || role == "agent" {
		return axi.Failure("user_only", "a Worker or unbound agent cannot answer a Decision", false)
	}
	if role == "lead" {
		return s.requireLead(ctx, db, project)
	}
	return nil
}

func (s *Service) decide(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("decide", args, map[string]flagSpec{"user-approved": {}, "lead-reason": {}, "head": {}, "recover": {boolean: true}})
	if err != nil {
		return err
	}
	for _, flag := range []string{"lead-reason", "head", "recover"} {
		if _, given := parsed.Flags[flag]; given {
			return axi.Failure("flag_removed", "--"+flag+" was removed with Review-cap Decisions", false, "Nothing replaces it; answer the Decision with `--user-approved \"<User's words>\"`")
		}
	}
	if len(parsed.Positionals) != 2 {
		return axi.Usage("decide requires <decision> <answer>")
	}
	id, err := strconv.ParseInt(parsed.Positionals[0], 10, 64)
	if err != nil || id < 1 {
		return axi.Usage("Decision id must be a positive number")
	}
	answer, quote := parsed.Positionals[1], parsed.Flags["user-approved"]
	if trimmed := strings.TrimSpace(quote); strings.HasPrefix(trimmed, "<") && strings.HasSuffix(trimmed, ">") {
		return axi.Failure("user_approval_placeholder", "--user-approved requires the User's actual words, not a placeholder", false)
	}
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLeadOrUser(ctx.Context, db, project); err != nil {
		return err
	}
	before, err := db.Decision(ctx.Context, project.ID, id)
	if err != nil {
		return axi.Failure("decision_unknown", "Decision not found in this Project", false, "Run `posse decisions` to list pending Decisions")
	}
	actor := "user"
	if s.configCallerRole(ctx.Context, db) == "lead" && strings.TrimSpace(quote) == "" {
		if before.Kind != "question" {
			return axi.Failure("user_only", "only the User answers a "+before.Kind+" Decision; the Lead must quote the User", false, "Pass `--user-approved \"<User's words>\"` after the User answers")
		}
		actor = "lead"
	} else if quote == "" {
		quote = answer // The User's own shell input is their quote.
	}
	decision, err := db.AnswerDecision(ctx.Context, project.ID, id, answer, actor, quote)
	if err != nil {
		return axi.Failure("decision_refused", err.Error(), false, "Run `posse decisions` to inspect valid options")
	}
	task, err := db.TaskByID(ctx.Context, project.ID, decision.TaskID)
	if err != nil {
		return err
	}
	help := "The answer is recorded"
	switch {
	case decision.Kind == "question":
		help = "The answer is queued to " + taskIDString(task.Seq)
	case decision.Kind == "merge" && answer == "approve":
		help = "Run `posse merge " + taskIDString(task.Seq) + " --execute`; the approval covers the current done only"
	case decision.Kind == "discard" && answer == "approve":
		cfg, err := s.prepareTaskProject(ctx.Context, db, project, task.ID)
		if err != nil {
			return err
		}
		if task, err = db.TaskByID(ctx.Context, project.ID, task.ID); err != nil {
			return err
		}
		if _, err := s.teardownTask(ctx.Context, db, project, cfg, task, true, decision.UserQuote); err != nil {
			return err
		}
		help = taskIDString(task.Seq) + " is closed; its discarded work is kept in a bundle"
	}
	return ctx.Print(axi.Object{{Key: "decision", Value: decisionOutput(ctx.Context, db, project.ID, decision)}, {Key: "help", Value: []any{help}}})
}
