package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

// signal is `posse signal done|ask|fail`. Only an unused configured skill
// (I4) refuses a done; everything else is recorded as a fact for the Lead.
func (s *Service) signal(ctx *axi.Context, args []string) error {
	var files []string
	filtered := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == "--attach" || args[i] == "--file" {
			if i+1 == len(args) || strings.HasPrefix(args[i+1], "--") {
				return axi.Usage(args[i] + " requires a path")
			}
			i++
			files = append(files, args[i])
		} else {
			filtered = append(filtered, args[i])
		}
	}
	parsed, err := parseArgs("signal", filtered, map[string]flagSpec{"report": {}, "findings": {}, "resolutions": {}, "pr": {}, "head": {}, "greenhouse-run": {}, "verdict": {}, "turn": {}, "note-file": {}, "no-change": {boolean: true}})
	if err != nil {
		return err
	}
	for _, removed := range []struct{ flag, help string }{
		{"greenhouse-run", "Pass the PR the Greenhouse pipeline opened with `--pr <url>`"},
		{"head", "Run the Greenhouse pipeline in the Sandbox and pass its PR with `--pr <url>`"},
		{"resolutions", "The built-in Review Loop was removed; nothing replaces resolutions"},
	} {
		if _, given := parsed.Flags[removed.flag]; given {
			return axi.Failure("flag_removed", "--"+removed.flag+" was removed", false, removed.help)
		}
	}
	if len(parsed.Positionals) < 1 {
		return axi.Usage("signal requires done, ask or fail")
	}
	verb := map[string]string{"done": "done", "ask": "ask", "needs-decision": "ask", "fail": "fail", "failed": "fail"}[parsed.Positionals[0]]
	if parsed.Positionals[0] == "working" || parsed.Positionals[0] == "blocked" {
		return axi.Failure("signal_removed", "`posse signal "+parsed.Positionals[0]+"` was removed", false, "Turn starts come from harness hooks; declare `done`, `ask` or `fail` when the Task ends or needs an answer")
	}
	if verb == "" {
		return axi.Usage("Signal verb must be done, ask or fail")
	}
	note := strings.Join(parsed.Positionals[1:], " ")
	if path, given := parsed.Flags["note-file"]; given {
		if note != "" {
			return axi.Usage("--note-file cannot be combined with a positional note")
		}
		if note, err = readProseInput(path, os.Stdin); err != nil {
			return axi.Failure("prose_input_failed", err.Error(), false)
		}
	}
	if strings.TrimSpace(note) == "" {
		return axi.Usage("signal requires <verb> <note> or --note-file <path|->")
	}
	verdict, verdictGiven := parsed.Flags["verdict"]
	if verdictGiven && !store.ValidReviewVerdict(verdict) {
		return axi.Usage("--verdict must be pass, changes_requested or inconclusive")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	task, err := s.workerTask(ctx.Context, db)
	if err != nil {
		if store.IsBusy(err) {
			return err
		}
		return axi.Failure("worker_task_unknown", "cannot find the Worker's Task from this pane or worktree", false, "Run `posse signal` from the Worker's Herdr pane")
	}
	project, err := db.ProjectByID(ctx.Context, task.ProjectID)
	if err != nil {
		return err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	if _, err := recordTaskUsage(ctx.Context, db, task, cfg); err != nil {
		return err
	}
	data := map[string]any{}
	declaration := store.Declaration{Verb: verb, Note: note, Data: data}
	taskDir := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
	if verb == "ask" && parsed.Flags["findings"] != "" {
		if _, err := copySignalFile(home, project, task, parsed.Flags["findings"], filepath.Join(taskDir, "findings.toon")); err != nil {
			return axi.Failure("signal_invalid", err.Error(), false)
		}
	}
	var facts []string
	if verb == "done" {
		if task.Type != "change" && parsed.Flags["report"] != "" {
			if _, err := copySignalFile(home, project, task, parsed.Flags["report"], filepath.Join(taskDir, "report.md")); err != nil {
				return axi.Failure("signal_invalid", err.Error(), false)
			}
		}
		if task.Type != "change" && len(files) > 0 {
			if err := saveExplicitAttachments(task, home, project, files); err != nil {
				return axi.Failure("signal_invalid", err.Error(), false)
			}
		}
		if parsed.Flags["pr"] != "" {
			data["pr_url"] = parsed.Flags["pr"]
		}
		var heads map[string]string
		var noCommits bool
		facts, heads, noCommits, err = s.doneFacts(ctx.Context, db, project, task, parsed.Flags["pr"], taskDir)
		if err != nil {
			return err
		}
		if task.Type == "review" && !verdictGiven {
			facts = append(facts, "no_verdict")
		}
		if unused, err := unusedRoleSkills(ctx.Context, db, home, project, task); err != nil {
			return err
		} else if unused = withoutDiffSkills(unused, noCommits); len(unused) > 0 {
			payload, _ := json.Marshal(map[string]any{"skills": unused, "note": note})
			if err := db.RecordHarnessEvent(ctx.Context, "posse", "done_refused", "done_refused", "", project.Name, taskIDString(task.Seq), "", string(payload)); err != nil {
				return err
			}
			return axi.Failure("skills_unused", "configured skills have 0 recorded uses: "+quotedSkillNames(unused), false, "Invoke each skill at its step, then declare done again; `posse brief` lists the steps")
		} else if !skillUsesKnown(home, project, task) {
			facts = append(facts, "skills_unverified")
		}
		if len(heads) > 0 {
			data["heads"] = heads
			if task.MergeMode == "greenhouse" && !project.IsWorkspace() {
				data["gated_head"] = heads[""]
			}
		}
		if verdictGiven {
			data["verdict"] = verdict
			if err := s.bindVerdict(ctx.Context, db, home, project, task, verdict, &declaration); err != nil {
				return err
			}
		}
	}
	if pending, err := db.HasPendingTaskInstructions(ctx.Context, task.ID); err != nil {
		return err
	} else if pending && verb == "done" {
		facts = append(facts, "instruction_pending")
	}
	if len(facts) > 0 {
		data["facts"] = facts
		declaration.Summary = note + " [" + strings.Join(facts, ", ") + "]"
	}
	if _, err := db.Declare(ctx.Context, task, declaration); err != nil {
		if store.IsBusy(err) {
			return axi.Failure("store_busy", "the store was busy and this Signal was not recorded", true, "Run `posse signal` again with the same Signal")
		}
		return err
	}
	result := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "signal", Value: verb}}
	if len(facts) > 0 {
		result = append(result, axi.Field{Key: "facts", Value: facts})
	}
	maintenanceCtx, cancelMaintenance := context.WithTimeout(ctx.Context, runtime.ReconcileBudget)
	defer cancelMaintenance()
	if _, err := s.prepareTaskProject(maintenanceCtx, db, project, task.ID); err != nil {
		if store.IsOnlyBusy(err) {
			return ctx.Print(result)
		}
		if maintenanceCtx.Err() != nil {
			fmt.Fprintln(ctx.ErrOut, "Signal recorded; Project maintenance deferred: it ran out of time. No action is needed; Watch and the next posse command retry it.")
			return ctx.Print(result)
		}
		fmt.Fprintf(ctx.ErrOut, "Signal recorded; Project maintenance deferred: %v. Do not resend the Signal; Watch and the next posse command retry the maintenance, so act on this error only if it repeats.\n", normalizeCommandError(store.WithoutBusy(err)))
	}
	if err := s.regenerateProjects(maintenanceCtx, db); err != nil && !store.IsOnlyBusy(err) {
		fmt.Fprintf(ctx.ErrOut, "Signal recorded; projects.md update deferred: %v\n", normalizeCommandError(store.WithoutBusy(err)))
	}
	return ctx.Print(result)
}

// doneFacts reads each member's declared head and the facts of section 2 of
// the rebuild architecture. A git error is a fact about the member, not a
// refusal.
func (s *Service) doneFacts(ctx context.Context, db *store.DB, project store.Project, task store.Task, pr, taskDir string) (facts []string, heads map[string]string, noCommits bool, err error) {
	add := func(fact string) {
		if !slices.Contains(facts, fact) {
			facts = append(facts, fact)
		}
	}
	heads = map[string]string{}
	if task.Type != "change" {
		if info, statErr := os.Stat(filepath.Join(taskDir, "report.md")); statErr != nil || info.Size() == 0 {
			add("no_report")
		}
		return facts, heads, false, nil
	}
	type member struct{ name, worktree, base, pr, mode string }
	members := []member{{worktree: task.WorktreePath, base: task.BaseRef, pr: defaultValue(pr, task.PRURL), mode: task.MergeMode}}
	if project.IsWorkspace() {
		repos, err := db.TaskRepos(ctx, task.ID)
		if err != nil {
			return nil, nil, false, err
		}
		members = members[:0]
		for _, repo := range repos {
			members = append(members, member{name: repo.Repo, worktree: repo.WorktreePath, base: repo.BaseRef, pr: repo.PRURL, mode: repo.MergeMode})
		}
	}
	noCommits = true
	for _, m := range members {
		if status, err := gitStatusOutput(ctx, m.worktree, "--porcelain"); err != nil || status != "" {
			add("uncommitted_changes")
		}
		head, err := gitOutput(ctx, m.worktree, "rev-parse", "HEAD")
		if err != nil {
			continue
		}
		heads[m.name] = head
		ahead, err := commitsAhead(ctx, m.worktree, m.base, "HEAD")
		if err != nil || ahead == 0 {
			continue
		}
		noCommits = false
		forge := m.mode == "pr" || m.mode == "greenhouse"
		if forge && m.pr == "" {
			add("no_pr")
		}
		if forge && m.pr != "" && !project.IsWorkspace() {
			if observation, err := db.LatestPRObservation(ctx, task.ID); err == nil && observation.PRURL == m.pr && observation.HeadSHA != head {
				add("pr_head_differs")
			}
		}
	}
	if noCommits {
		add("no_commits")
	}
	return facts, heads, noCommits, nil
}

// bindVerdict attaches a Review verdict to the revision or Report the Review
// Task was started for, when it has one.
func (s *Service) bindVerdict(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, verdict string, declaration *store.Declaration) error {
	if task.Type != "review" {
		return nil
	}
	if task.ReviewsTaskID != 0 {
		if isReport, err := isReportReviewTask(ctx, db, task); err != nil {
			return err
		} else if isReport {
			report, err := db.TaskByID(ctx, task.ProjectID, task.ReviewsTaskID)
			if err != nil {
				return err
			}
			if report.ReportDigest != "" {
				declaration.ReportReview = &store.ReportReviewInput{ReportTaskID: report.ID, ReportDigest: report.ReportDigest, Verdict: verdict}
			}
			return nil
		}
	}
	targets, err := db.ReviewTargets(ctx, task.ID)
	if err != nil || len(targets) == 0 {
		return err
	}
	digest, err := fileSHA256(filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "report.md"))
	if err != nil {
		return fmt.Errorf("a Review verdict needs the Report: %w", err)
	}
	declaration.Verdict = &store.ReviewVerdictInput{Verdict: verdict, ReportSHA256: digest}
	return nil
}
