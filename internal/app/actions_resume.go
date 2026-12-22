package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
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
		if action.OwnerAlive() || !allowLaunch && (action.Command == "start" || action.Command == "relaunch") || !allowNetwork && action.Command == "merge --open-pr" {
			continue
		}
		if !allowNetwork && action.Command == mergeAction {
			task, err := db.TaskByID(ctx, project.ID, action.TaskID)
			if err != nil {
				return err
			}
			if project.HasMembers() || task.MergeMode != "local" {
				continue
			}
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
		case "interrupt":
			err = db.FinishAction(ctx, action.ID, action.ProcessID)
		case "start":
			err = s.recoverStartAction(ctx, db, project, cfg, task, action, snapshot)
		case "relaunch":
			var payload struct {
				PreviousLaunch int    `json:"previous_launch"`
				Profile        string `json:"profile"`
				Message        int64  `json:"message"`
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
			} else if payload.Message != 0 {
				err = db.FailReopen(ctx, action.ID, action.ProcessID)
			} else {
				_, err = s.relaunchTask(ctx, db, home, project, cfg, task, payload.Profile)
			}
		case mergeAction, "merge --open-pr", "merge --execute", "merge --workspace":
			err = s.recoverMergeAction(ctx, db, project, task, action)
		case "teardown":
			if task.State == store.StateClosed {
				var settled bool
				if settled, err = s.finishSettledTeardownAction(ctx, db, project.ID, task.ID); err == nil && !settled {
					err = db.FinishAction(ctx, action.ID, action.ProcessID)
				}
				break
			}
			var payload discardActionPayload
			if err = json.Unmarshal([]byte(action.PayloadJSON), &payload); err == nil {
				if !payload.Discard && !task.Merged() && !task.Done() {
					err = fmt.Errorf("close recovery refused Task %s without a current done", taskIDString(task.Seq))
					break
				}
				_, err = s.teardownTask(ctx, db, project, cfg, task, payload.Discard, payload.UserQuote, teardownOptions{keepBranch: &payload.KeepBranch, keepPullRequests: payload.KeepPullRequests})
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

func (s *Service) recoverStartAction(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, task store.Task, intent store.Action, snapshot herdr.Snapshot) error {
	if task.State != store.StateActive {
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
			if cli.Is(err, "pane_focused") {
				task.PaneID = pane.PaneID
				if err := db.RecordTaskEvent(ctx, task, "launch_deferred"); err != nil {
					return err
				}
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
	s.relabelProjectTabs(ctx, db, project)
	return db.FinishAction(ctx, intent.ID, intent.ProcessID)
}

// recoverMergeAction runs an interrupted merge again; its checks and merges
// are idempotent. Rows of the commands it replaced end, and the Lead runs
// `posse merge` again.
func (s *Service) recoverMergeAction(ctx context.Context, db *store.DB, project store.Project, task store.Task, action store.Action) error {
	if action.Command != mergeAction || task.State == store.StateClosed || task.Merged() || !task.Done() {
		return db.FinishAction(ctx, action.ID, action.ProcessID)
	}
	var payload struct {
		Quote string `json:"user_quote"`
	}
	if err := json.Unmarshal([]byte(action.PayloadJSON), &payload); err != nil {
		return err
	}
	return s.mergeTask(&axi.Context{Context: ctx, Out: io.Discard, ErrOut: io.Discard}, db, project, task, true, payload.Quote)
}
