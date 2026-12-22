package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) startTaskAction(ctx context.Context, db *store.DB, projectID, taskID int64, command string) (store.Action, error) {
	return s.startTaskActionWithPayload(ctx, db, projectID, taskID, command, `{}`)
}

func (s *Service) startTaskActionWithPayload(ctx context.Context, db *store.DB, projectID, taskID int64, command, payload string) (store.Action, error) {
	return s.startTaskActionWithInitialStep(ctx, db, projectID, taskID, command, payload, "started", 0)
}

func (s *Service) startTaskActionWithInitialStep(ctx context.Context, db *store.DB, projectID, taskID int64, command, payload, step string, limitID int64) (store.Action, error) {
	var action store.Action
	err := withSandboxStateLock(ctx, db, func() error {
		prior, err := db.ActionByTask(ctx, taskID)
		if err == nil && limitID != 0 {
			return store.ErrActionOwned
		}
		if err == nil && prior.Command == command && (prior.ProcessID == os.Getpid() || !intentProcessAlive(prior)) {
			if prior.ProcessID != os.Getpid() {
				claimed, err := db.ClaimAction(ctx, prior.ID, prior.ProcessID, os.Getpid(), prior.Step)
				if err != nil {
					return err
				}
				if !claimed {
					return store.ErrActionOwned
				}
				prior.ProcessID = os.Getpid()
			}
			action = prior
			return nil
		}
		if err != nil && !store.IsNotFound(err) {
			return err
		}
		if err == nil && (prior.Command == command || !intentProcessAlive(prior)) {
			return fmt.Errorf("%w: %s at %s", store.ErrActionOwned, prior.Command, prior.Step)
		}
		if err := db.StartAction(ctx, projectID, taskID, command, step, payload, os.Getpid()); err != nil {
			return err
		}
		actions, err := db.Actions(ctx, projectID)
		for _, a := range actions {
			if a.TaskID == taskID && a.ProcessID == os.Getpid() && a.Command == command {
				action = a
			}
		}
		return err
	})
	if err != nil {
		return action, err
	}
	for {
		first, err := db.ActionByTask(ctx, taskID)
		if err != nil {
			return action, err
		}
		if first.ID == action.ID {
			return action, nil
		}
		select {
		case <-ctx.Done():
			return action, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func actionStartFailure(err error) error {
	if store.IsOnlyBusy(err) {
		return cli.Fail("store_busy", "the command did not start: "+err.Error()).WithRetry(true)
	}
	return cli.Fail("intent_active", "Task already has an unfinished command: "+err.Error()).WithRetry(true)
}

func processAlive(processID int) bool {
	if processID < 1 {
		return false
	}
	err := syscall.Kill(processID, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func intentProcessAlive(intent store.Action) bool {
	if !processAlive(intent.ProcessID) {
		return false
	}
	if intent.ProcessBootID == "" || intent.ProcessStartTime == "" {
		return true
	}
	bootID, startTime, err := store.ProcessIdentityForPID(intent.ProcessID)
	return err == nil && bootID == intent.ProcessBootID && startTime == intent.ProcessStartTime
}

func (s *Service) holdTaskTeardown(ctx context.Context, db *store.DB, taskID int64) (func(), error) {
	key := fmt.Sprintf("%s:%d", db.Path, taskID)
	for {
		s.teardownMu.Lock()
		held, busy := s.teardowns[key]
		if !busy {
			if s.teardowns == nil {
				s.teardowns = map[string]chan struct{}{}
			}
			released := make(chan struct{})
			s.teardowns[key] = released
			s.teardownMu.Unlock()
			return func() {
				s.teardownMu.Lock()
				delete(s.teardowns, key)
				s.teardownMu.Unlock()
				close(released)
			}, nil
		}
		s.teardownMu.Unlock()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func (s *Service) beginActionStep(ctx context.Context, db *store.DB, intent store.Action, step string) error {
	return db.UpdateActionStep(ctx, intent.ID, os.Getpid(), "in_progress:"+step)
}

func teardownStepIndex(step string) int {
	steps := []string{"worker.stop", "task.helpers.stop", "approval.record", "discard.capture", "process.stop", "panes.close", "sandbox.stop", "orphan.snapshot", "report.attachments", "task.files.save", "candidates.remove", "scratch.remove", "sandbox.release", "branch.remove", "task.torn_down", "task.files.remove"}
	for index, candidate := range steps {
		if candidate == step {
			return index
		}
	}
	return -1
}

func (s *Service) runActionStep(ctx context.Context, db *store.DB, intent store.Action, step string, action func() error) error {
	if intent.Command == "teardown" && intent.TaskID > 0 {
		current, err := db.ActionByTask(ctx, intent.TaskID)
		if err != nil {
			return err
		}
		priorStep := strings.TrimPrefix(current.Step, "resuming:")
		priorDone := strings.HasPrefix(priorStep, "done:")
		priorName := strings.TrimPrefix(strings.TrimPrefix(priorStep, "done:"), "in_progress:")
		if priorDone && priorName == step {
			return nil
		}
		if teardownStepIndex(priorName) > teardownStepIndex(step) {
			// Older A01 Teardown stopped processes before verifying pane removal.
			// Recheck that safety boundary when resuming such an intent.
			if step != "panes.close" || priorName != "sandbox.stop" {
				return nil
			}
		}
	}
	if err := s.beginActionStep(ctx, db, intent, step); err != nil {
		return err
	}
	crashActionAt(intent.Command, "before", step)
	if err := action(); err != nil {
		return err
	}
	return s.completeActionStep(ctx, db, intent, step)
}

func (s *Service) completeActionStep(ctx context.Context, db *store.DB, intent store.Action, step string) error {
	if err := db.UpdateActionStep(ctx, intent.ID, os.Getpid(), "done:"+step); err != nil {
		return err
	}
	crashActionAt(intent.Command, "after", step)
	return nil
}

const intentPauseLimit = 15 * time.Minute

func crashActionAt(command, phase, step string) {
	// Isolated E2E can hold a live command exactly between intent steps
	// while its Herdr group closes. Never enable the pause in a User home.
	if os.Getenv("POSSE_TEST_ROOT") != "" && os.Getenv("POSSE_INTENT_PAUSE_AT") == command+":"+phase+":"+step {
		if marker := os.Getenv("POSSE_INTENT_PAUSE_FILE"); marker != "" {
			_ = os.WriteFile(marker, []byte(step), 0o600)
			// The test resumes the command, or its fixture root disappears. The
			// deadline only keeps a killed test from leaving the command behind.
			for deadline := time.Now().Add(intentPauseLimit); time.Now().Before(deadline); {
				if _, err := os.Stat(marker + ".continue"); err == nil {
					break
				}
				if _, err := os.Stat(os.Getenv("POSSE_TEST_ROOT")); errors.Is(err, os.ErrNotExist) {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	crashAt := os.Getenv("POSSE_INTENT_CRASH_AT")
	if crashAt == command+":"+phase+":"+step || (phase == "after" && (crashAt == step || crashAt == command+":"+step)) {
		os.Exit(86)
	}
}

// finishSettledTeardownAction completes a Teardown intent whose Task already
// reached torn-down. Only idempotent bookkeeping follows that step, so another
// Teardown may finish it even while the recorded owner process stays alive.
func (s *Service) finishSettledTeardownAction(ctx context.Context, db *store.DB, projectID, taskID int64) (bool, error) {
	intent, err := db.ActionByTask(ctx, taskID)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if intent.Command != "teardown" || strings.TrimPrefix(intent.Step, "resuming:") != "done:task.torn_down" {
		return false, nil
	}
	task, err := db.TaskByID(ctx, projectID, taskID)
	if err != nil || task.State != store.StateClosed {
		return false, err
	}
	if err := db.ObsoleteTaskDecisions(ctx, task.ID); err != nil {
		return false, err
	}
	if err := s.regenerateProjects(ctx, db); err != nil {
		return false, err
	}
	if err := db.FinishAction(ctx, intent.ID, intent.ProcessID); err != nil && !errors.Is(err, store.ErrActionOwned) {
		return false, err
	}
	return true, nil
}

func (s *Service) finishTaskAction(ctx context.Context, db *store.DB, taskID int64) error {
	intent, err := db.ActionByTask(ctx, taskID)
	if store.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return db.FinishAction(ctx, intent.ID, os.Getpid())
}

// settleFailedAction ends an action whose command refused to run, and counts
// any other failure as an attempt the daemon retries.
func settleFailedAction(ctx context.Context, db *store.DB, action store.Action, cause error) error {
	var refusal *axi.Error
	if errors.As(cause, &refusal) && !refusal.Retryable {
		return db.RefuseAction(ctx, action.ID, action.ProcessID)
	}
	return db.RetryAction(ctx, action, cause)
}
