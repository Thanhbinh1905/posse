package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) resumeActions(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, snapshot herdr.Snapshot, allowLaunch, allowNetwork bool, before int64) error {
	actions, err := db.Actions(ctx, project.ID)
	if err != nil {
		return err
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	for _, action := range actions {
		if action.UpdatedAt > before {
			continue
		}
		first, err := db.ActionByTask(ctx, action.TaskID)
		if err != nil {
			if store.IsNotFound(err) {
				continue
			}
			return err
		}
		if first.ID != action.ID {
			continue
		}
		if intentProcessAlive(action) || !allowLaunch && (action.Command == "start" || action.Command == "relaunch") || !allowNetwork && action.Command == "merge --open-pr" {
			continue
		}
		claimed, err := db.ClaimAction(ctx, action.ID, action.ProcessID, os.Getpid(), action.Step)
		if err != nil {
			return err
		}
		if !claimed {
			continue
		}
		action.ProcessID = os.Getpid()
		task, err := db.TaskByID(ctx, project.ID, action.TaskID)
		if err != nil {
			return err
		}
		switch action.Command {
		case "interrupt", "pr-release":
			err = db.FinishAction(ctx, action.ID, action.ProcessID)
		case "start":
			err = s.recoverStartAction(ctx, db, project, cfg, task, action, snapshot)
		case "relaunch":
			var payload struct {
				PreviousLaunch int    `json:"previous_launch"`
				Profile        string `json:"profile"`
			}
			if err = json.Unmarshal([]byte(action.PayloadJSON), &payload); err != nil {
				break
			}
			pane, found := findTaskPane(snapshot.Panes, task)
			markedWorking := strings.HasSuffix(action.Step, ":task.working") || strings.HasSuffix(action.Step, ":task.progress")
			if task.Launches > payload.PreviousLaunch && (markedWorking || found && s.paneHasAgentAuthority(ctx, pane.PaneID)) {
				if action.Step == "done:agent.start" || action.Step == "in_progress:agent.prompt" {
					path := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "relaunch.md")
					err = s.deliverLaunchPromptFocused(ctx, pane.PaneID, "Read "+path+" and follow it.")
				}
				if err == nil {
					err = s.markRelaunchedWorking(ctx, db, project.ID, task.ID, false, snapshot.ServerStartedAt, func(step string, effect func() error) error { return s.runActionStep(ctx, db, action, step, effect) })
				}
				if err == nil {
					err = db.FinishAction(ctx, action.ID, action.ProcessID)
				}
			} else {
				_, err = s.relaunchTask(ctx, db, home, project, cfg, task, payload.Profile)
			}
		case "merge --open-pr":
			err = s.recoverOpenPullRequestAction(ctx, db, project, task, action)
		case "merge --execute":
			err = s.recoverMergeAction(ctx, db, project, cfg, task, action)
		case workspaceMergeAction:
			err = s.recoverWorkspaceMergeAction(ctx, db, project, task, action)
		case "teardown":
			if task.State == store.StateTornDown {
				var settled bool
				if settled, err = s.finishSettledTeardownAction(ctx, db, project.ID, task.ID); err == nil && !settled {
					err = db.FinishAction(ctx, action.ID, action.ProcessID)
				}
				break
			}
			var payload discardActionPayload
			if err = json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
				if !payload.Discard && task.State != store.StateMerged && task.State != store.StateReported && task.State != store.StateDone && task.State != store.StateTornDown {
					err = fmt.Errorf("close recovery refused Task in state %s", task.State)
					break
				}
				_, err = s.teardownTask(ctx, db, project, cfg, task, payload.Discard, payload.UserQuote, teardownOptions{keepPullRequests: payload.KeepPullRequests})
			}
		default:
			err = fmt.Errorf("interrupted %s: retry the command", action.Command)
		}
		if err != nil {
			if err = settleFailedAction(ctx, db, action, err); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) recoverOpenPullRequestAction(ctx context.Context, db *store.DB, project store.Project, task store.Task, intent store.Action) error {
	if task.MergeMode != "pr" || task.GatedSHA == "" || task.Branch == "" {
		return db.FinishAction(ctx, intent.ID, intent.ProcessID)
	}
	output, err := runOutputStep(ctx, db, intent, "pr.recover_lookup", project.Root, "gh", "pr", "list", "--state", "open", "--base", taskTargetBranch(project, task), "--head", task.Branch, "--json", "url,headRefName,headRefOid", "--limit", "5")
	if err != nil {
		return err
	}
	prURL, head, found, err := openPullRequestForBranch(output, task.Branch)
	if err != nil {
		return err
	}
	if !found {
		return db.FinishAction(ctx, intent.ID, intent.ProcessID)
	}
	if head != task.GatedSHA {
		return pullRequestHeadMismatch(intent, head, task.GatedSHA)
	}
	if err := validatePullRequestOrigin(ctx, project.Root, prURL); err != nil {
		return err
	}
	if err := db.UpdateTaskMerge(ctx, task.ID, prURL, ""); err != nil {
		return err
	}
	if task.State == store.StateDone {
		if err := db.Transition(ctx, task.ID, store.StateDone, store.StateMerging, "cli", "Recovered the open pull request for the gated Task branch"); err != nil {
			return err
		}
	}
	if err := createPROpenedNotice(ctx, db, project, task, prURL, task.GatedSHA, task.Title+": pull request opened"); err != nil {
		return err
	}
	return db.FinishAction(ctx, intent.ID, intent.ProcessID)
}

func (s *Service) recoverStartAction(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, intent store.Action, snapshot herdr.Snapshot) error {
	if task.State != store.StateSpawning {
		return db.FinishAction(ctx, intent.ID, intent.ProcessID)
	}
	// The caller's snapshot can predate the start that was just interrupted;
	// judging the pane from it would misreport a pane the start already opened.
	if fresh, err := s.snapshot(ctx); err == nil {
		snapshot = fresh
	}
	pane, found := findAppPane(snapshot.Panes, task.PaneID, task.PaneLabel)
	if !found {
		if err := s.failSpawn(ctx, db, project, task.ID, task.Title, "start was interrupted before a Worker pane appeared"); err != nil {
			return err
		}
		return nil
	}
	if pane.Agent == "" {
		if err := s.failSpawn(ctx, db, project, task.ID, task.Title, "start was interrupted before its Worker started"); err != nil {
			return err
		}
		return nil
	}
	if !strings.HasPrefix(intent.Step, "done:agent.prompt") && !strings.HasPrefix(intent.Step, "done:task.working") && pane.AgentStatus != "working" && taskKind(cfg, task) != "codex" && taskKind(cfg, task) != "opencode" {
		home, err := s.homePath()
		if err != nil {
			return err
		}
		launchPath := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "launch.md")
		if _, err := os.Stat(launchPath); err != nil {
			if failErr := s.failSpawn(ctx, db, project, task.ID, task.Title, "start was interrupted before launch.md was written"); failErr != nil {
				return failErr
			}
			return nil
		}
		if err := s.deliverLaunchPrompt(ctx, pane.PaneID, "Read "+launchPath+" and follow it."); err != nil {
			var focused *axi.Error
			if errors.As(err, &focused) && focused.Code == "pane_focused" {
				return db.FinishAction(ctx, intent.ID, intent.ProcessID)
			}
			if failErr := s.failSpawn(ctx, db, project, task.ID, task.Title, "interrupted start could not resume its Worker: "+err.Error()); failErr != nil {
				return failErr
			}
			return nil
		}
	}
	if err := s.refreshWorkerDisplay(ctx, db, project, task.ID, taskKind(cfg, task)); err != nil {
		return err
	}
	if err := db.Transition(ctx, task.ID, store.StateSpawning, store.StateWorking, "cli", "Recovered an interrupted start after the Worker started"); err != nil && err != store.ErrStateRace {
		return err
	}
	s.relabelProjectTabs(ctx, db, project)
	return db.FinishAction(ctx, intent.ID, intent.ProcessID)
}

func (s *Service) recoverMergeAction(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, intent store.Action) error {
	finish := func(evidence string) error {
		if err := db.ReconcileResourceLeasesForIntent(ctx, intent.ID, evidence); err != nil {
			return err
		}
		return db.FinishAction(ctx, intent.ID, intent.ProcessID)
	}
	if task.State == store.StateTornDown || task.State == store.StateMerged {
		return finish("verified Task is already terminal")
	}
	if deliveredByPullRequest(task.MergeMode) {
		var payload struct {
			Quote string `json:"user_quote"`
		}
		if err := json.Unmarshal([]byte(intent.PayloadJSON), &payload); err != nil {
			return err
		}
		args := []string{taskIDString(task.Seq), "--execute"}
		if payload.Quote != "" {
			args = append(args, "--user-approved", payload.Quote)
		}
		return s.merge(&axi.Context{Context: ctx, Out: io.Discard, ErrOut: io.Discard}, args)
	}
	if task.State == store.StateDone {
		return finish("verified Task is done and no local merge is pending")
	}
	if task.State != store.StateMerging {
		return finish("verified Task is not in local merging state")
	}

	merged := false
	if task.GatedSHA != "" {
		targetRef := "refs/heads/" + taskTargetBranch(project, task)
		_, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", task.GatedSHA, targetRef)
		merged = err == nil
	}
	if !merged {
		if err := db.Transition(ctx, task.ID, store.StateMerging, store.StateDone, "cli", "Interrupted Merge did not complete its merge"); err != nil {
			return err
		}
		if err := db.ClearTaskGatedSHA(ctx, task.ID); err != nil {
			return err
		}
		return finish("re-read target ref and confirmed the interrupted local merge did not merge")
	}
	mergedRef, err := gitOutput(ctx, project.Root, "rev-parse", "refs/heads/"+taskTargetBranch(project, task))
	if err != nil {
		return err
	}
	if err := db.UpdateTaskMerge(ctx, task.ID, task.PRURL, mergedRef); err != nil {
		return err
	}
	if err := db.Transition(ctx, task.ID, store.StateMerging, store.StateMerged, "cli", "Local fast-forward completed at "+mergedRef); err != nil {
		return err
	}
	task.State = store.StateMerged
	task.MergedRef = mergedRef
	if err := finish("re-read target ref and recorded the interrupted local merge as merged"); err != nil {
		return err
	}
	if shouldAutoTeardownMerged(cfg) {
		_, err = s.teardownTask(ctx, db, project, cfg, task, false, "")
		return err
	}
	return nil
}
