package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

// signal is `posse signal done|ask|fail`. A Review done without a verdict, an
// unused configured skill (I4) and a Greenhouse run the Worker can still make
// ready refuse a done; missing work is recorded as a fact for the Lead.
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
	parsed, err := parseArgs("signal", filtered, map[string]flagSpec{"report": {}, "findings": {}, "resolutions": {}, "pr": {repeatable: true}, "head": {}, "greenhouse-run": {}, "verdict": {}, "turn": {}, "note-file": {}, "no-change": {boolean: true}})
	if err != nil {
		return err
	}
	for _, removed := range []struct{ flag, help string }{
		{"greenhouse-run", "Pass the PR the Greenhouse pipeline opened with `--pr <url>`"},
		{"head", "Run the Greenhouse pipeline in the Sandbox and pass its PR with `--pr <url>`"},
		{"resolutions", "The built-in Review Loop was removed; nothing replaces resolutions"},
	} {
		if _, given := parsed.Flags[removed.flag]; given {
			return cli.Fail("usage", "--"+removed.flag+" was removed", removed.help)
		}
	}
	if len(parsed.Positionals) < 1 {
		return axi.Usage("signal requires done, ask or fail")
	}
	verb := map[string]string{"done": "done", "ask": "ask", "needs-decision": "ask", "fail": "fail", "failed": "fail"}[parsed.Positionals[0]]
	if parsed.Positionals[0] == "working" || parsed.Positionals[0] == "blocked" {
		return cli.Fail("usage", "`posse signal "+parsed.Positionals[0]+"` was removed", "Turn starts come from harness hooks; declare `done`, `ask` or `fail` when the Task ends or needs an answer")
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
			return cli.Fail("usage", err.Error())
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
		return cli.Fail("not_in_task", "cannot find the Worker's Task from this pane or worktree", "Run `posse signal` from the Worker's Herdr pane")
	}
	project, err := db.ProjectByID(ctx.Context, task.ProjectID)
	if err != nil {
		return err
	}
	leaseBefore := currentTime() - deliveryClaimTimeout.Milliseconds()
	// Waiting instructions come before any check: they may change what the Worker does.
	if err := db.TakeInstructions(ctx.Context, task, leaseBefore); err != nil {
		return signalFailure(ctx, task, verb, err)
	}
	if verb == "fail" {
		if err := s.refuseFailDuringGreenhouseResume(ctx.Context, db, project, task); err != nil {
			return err
		}
	}
	// Refused before any file is saved, so the repeat can supply the same files.
	if verb == "done" && task.Type == "review" && !verdictGiven {
		return cli.Fail("usage", "a Review Task's done requires --verdict; nothing was recorded", "Repeat `posse signal done` with `--verdict pass|changes_requested|inconclusive`")
	}
	data := map[string]any{}
	declaration := store.Declaration{Verb: verb, Note: note, Data: data}
	taskDir := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
	if verb == "ask" && parsed.Flags["findings"] != "" {
		if _, err := copySignalFile(home, project, task, parsed.Flags["findings"], filepath.Join(taskDir, "findings.toon")); err != nil {
			return cli.Fail("usage", err.Error())
		}
	}
	var facts []string
	if verb == "done" {
		if task.Type != "change" && parsed.Flags["report"] != "" {
			if _, err := copySignalFile(home, project, task, parsed.Flags["report"], filepath.Join(taskDir, "report.md")); err != nil {
				return cli.Fail("usage", err.Error())
			}
		}
		var memberPRs map[string]string
		if project.Kind == store.ProjectKindWorkspace {
			if memberPRs, err = s.declaredMemberPRs(ctx.Context, db, project, task, parsed.Repeated["pr"]); err != nil {
				return err
			}
		} else {
			memberPRs = map[string]string{"": parsed.Flags["pr"]}
		}
		if project.Kind == store.ProjectKindWorkspace {
			rootContext := "legacy"
			if plan, planErr := task.AdmittedPlan(); planErr != nil {
				return admittedPlanFailure(planErr)
			} else if plan != nil {
				rootContext = plan.Execution.RootContext
			}
			if rootContext != "legacy" && rootContext != "" {
				targets, targetErr := workspaceSandboxTargets(ctx.Context, db, project)
				if targetErr != nil {
					return targetErr
				}
				members := make(map[string]bool, len(targets))
				for _, target := range targets {
					members[target.Path] = true
				}
				if rootErr := validateWorkspaceRootChanges(home, project, task, members); rootErr != nil {
					help := []string{"Run `posse signal ask` with this message so the Lead clears it in " + task.WorktreePath + ", then repeat `posse signal done`"}
					var changes *workspaceRootChangedError
					if errors.As(rootErr, &changes) {
						scratch, err := taskScratchPath(home, project, task)
						if err != nil {
							return err
						}
						help = changes.help(project.Root, task.WorktreePath, scratch)
					}
					return cli.Fail("state_changed", rootErr.Error(), help...)
				}
			}
		}
		var heads map[string]string
		var noCommits bool
		facts, heads, noCommits, err = s.doneFacts(ctx.Context, db, project, task, parsed.Flags["pr"], memberPRs, taskDir)
		if err != nil {
			return err
		}
		if task.Type == "change" && !noCommits {
			if project.Kind == store.ProjectKindWorkspace {
				repos, err := db.TaskRepos(ctx.Context, task.ID)
				if err != nil {
					return err
				}
				for _, repo := range repos {
					head := heads[repo.Repo]
					if head == "" {
						continue
					}
					memberTask := task
					memberTask.BaseRef, memberTask.TargetBranch = repo.BaseRef, repo.TargetBranch
					if err := refuseAgentAttribution(ctx.Context, repo.WorktreePath, head, memberTask); err != nil {
						return err
					}
				}
			} else if err := refuseAgentAttribution(ctx.Context, task.WorktreePath, heads[""], task); err != nil {
				return err
			}
		}
		if unused, err := unusedRoleSkills(ctx.Context, db, home, project, task); err != nil {
			return err
		} else if unused = withoutDiffSkills(unused, noCommits); len(unused) > 0 {
			payload, _ := json.Marshal(map[string]any{"skills": unused, "note": note})
			if err := db.RecordHarnessEvent(ctx.Context, "posse", "done_refused", "", project.Name, taskIDString(task.Seq), "", string(payload)); err != nil {
				return err
			}
			return cli.Fail("skills_unused", "invoke each configured skill once before `posse signal done`; if a skill does not apply, read it, state why you stopped in the done summary, then repeat `posse signal done`: "+quotedSkillNames(unused))
		} else if !skillUsesKnown(home, project, task) {
			facts = append(facts, "skills_unverified")
		}
		if task.Type == "change" {
			if memberPRs == nil {
				memberPRs = map[string]string{}
			}
			stuck, err := s.requireGreenhouseReady(ctx.Context, db, project, task, heads, memberPRs)
			if err != nil {
				if cli.Is(err, "gh_failed") {
					if recordErr := db.RecordHarnessEvent(ctx.Context, "posse", "done_refused", "", project.Name, taskIDString(task.Seq), "", marshalJSON(map[string]any{"reason": err.Error(), "note": note})); recordErr != nil {
						return recordErr
					}
				}
				return err
			}
			if stuck {
				facts = append(facts, "greenhouse_not_ready")
			}
			if project.Kind == store.ProjectKindWorkspace && len(memberPRs) > 0 {
				data["pr_urls"] = memberPRs
			} else if memberPRs[""] != "" {
				data["pr_url"] = memberPRs[""]
			}
		}
		if len(heads) > 0 {
			data["heads"] = heads
			if task.MergeMode == "greenhouse" && project.Kind == store.ProjectKindRepo {
				data["gated_head"] = heads[""]
			}
		}
		if verdictGiven {
			data["verdict"] = verdict
			if task.Type == "review" && task.ReviewsTaskID != 0 {
				reviewed, err := db.TaskByID(ctx.Context, task.ProjectID, task.ReviewsTaskID)
				if err != nil {
					return err
				}
				if reviewed.Type == "change" {
					digest, err := fileSHA256(filepath.Join(taskDir, "report.md"))
					if err != nil {
						return fmt.Errorf("a Review verdict needs the Report: %w", err)
					}
					declaration.Verdict = &store.ReviewVerdictInput{Verdict: verdict, ReportSHA256: digest}
				} else {
					data["report_digest"] = reviewed.ReportDigest
				}
			}
		}
	}
	if len(facts) > 0 {
		data["facts"] = facts
		declaration.Summary = note + " [" + strings.Join(facts, ", ") + "]"
	}
	// Saved after every done check, and undone if the done is not recorded.
	undoSave := func() error { return nil }
	if verb == "done" && len(files) > 0 {
		if undoSave, err = saveExplicitAttachments(task, home, project, files); err != nil {
			return cli.Fail("usage", err.Error())
		}
	}
	declaration.LeaseBefore = leaseBefore
	if _, err := db.Declare(ctx.Context, task, declaration); err != nil {
		return signalFailure(ctx, task, verb, errors.Join(err, undoSave()))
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

// signalFailure reports why a Signal was not recorded. Waiting instructions are
// printed in full, with the help last so that a cut output still says how to
// read them again.
func signalFailure(ctx *axi.Context, task store.Task, verb string, err error) error {
	if errors.Is(err, store.ErrDeliveryInProgress) {
		return cli.Fail("intent_active", "a Lead instruction is being delivered and this Signal was not recorded", "Run `posse signal` again in a minute with the same Signal, after reading any instruction that arrives").WithRetry(true)
	}
	if store.IsBusy(err) {
		return cli.Fail("store_busy", "the store was busy and this Signal was not recorded", "Run `posse signal` again with the same Signal").WithRetry(true)
	}
	var waiting *store.InstructionsWaiting
	if !errors.As(err, &waiting) {
		return err
	}
	if err := ctx.Print(axi.Object{
		{Key: "task", Value: taskIDString(task.Seq)}, {Key: "signal", Value: verb}, {Key: "recorded", Value: false},
		{Key: "instructions", Value: instructionRows(waiting.Messages)},
		{Key: "help", Value: []any{"Your signal was not recorded. Read these instructions, then signal again. `posse status " + taskIDString(task.Seq) + "` shows them again."}},
	}); err != nil {
		return err
	}
	return axi.Reported(cli.Fail("state_changed", "instructions were waiting for the Worker"))
}

func instructionRows(messages []store.Message) []any {
	rows := make([]any, 0, len(messages))
	for _, message := range messages {
		rows = append(rows, map[string]any{"id": message.ID, "instruction": message.Body})
	}
	return rows
}

func (s *Service) declaredMemberPRs(ctx context.Context, db *store.DB, project store.Project, task store.Task, values []string) (map[string]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	members, err := workspaceMembers(ctx, db, project, task)
	if err != nil {
		return nil, err
	}
	cfg, err := config.LoadReadOnly(s.Home, project.Name)
	if err != nil {
		return nil, configError(err)
	}
	urls := map[string]string{}
	for _, value := range values {
		name, url, _ := strings.Cut(value, "=")
		index := slices.IndexFunc(members, func(m memberMerge) bool { return m.repo.Repo == name })
		if index < 0 || !deliveredByPullRequest(members[index].repo.MergeMode) {
			return nil, axi.Usage("--pr in a Workspace Task requires <member>=<url> for a greenhouse or pr member of this Task")
		}
		forge, err := forgeForRepository(ctx, members[index].project.Root, cfg, name)
		if err != nil {
			return nil, err
		}
		if _, err := forgeReference(url, forge); err != nil {
			return nil, cli.Fail("usage", name+": "+err.Error())
		}
		urls[name] = url
	}
	return urls, nil
}

// doneFacts reads each member's declared head and the facts of section 2 of
// the rebuild architecture. A git error is a fact about the member, not a
// refusal.
func (s *Service) doneFacts(ctx context.Context, db *store.DB, project store.Project, task store.Task, pr string, memberPRs map[string]string, taskDir string) (facts []string, heads map[string]string, noCommits bool, err error) {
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
	if project.Kind == store.ProjectKindWorkspace {
		repos, err := db.TaskRepos(ctx, task.ID)
		if err != nil {
			return nil, nil, false, err
		}
		members = members[:0]
		for _, repo := range repos {
			members = append(members, member{name: repo.Repo, worktree: repo.WorktreePath, base: repo.BaseRef, pr: defaultValue(memberPRs[repo.Repo], repo.PRURL), mode: repo.MergeMode})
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
		if errors.Is(err, errSandboxTargetMissing) {
			add("base_unknown")
			noCommits = false
		}
		if err != nil || ahead == 0 {
			continue
		}
		noCommits = false
		if m.mode == "pr" && m.pr == "" {
			add("no_pr")
		}
		if m.mode != "local" && m.pr != "" && project.Kind == store.ProjectKindRepo {
			if observation, err := db.LatestPRObservation(ctx, task.ID); err == nil && observation.PRURL == m.pr && observation.HeadSHA != head {
				if published, err := db.WasPublished(ctx, task.ID, m.name, "head_sha", head); err != nil || !published {
					add("pr_head_differs")
				}
			}
		}
	}
	if noCommits {
		add("no_commits")
	}
	return facts, heads, noCommits, nil
}
