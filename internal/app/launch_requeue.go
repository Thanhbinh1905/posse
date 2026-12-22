package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/thanhbinh1905/posse/internal/store"
)

var errLaunchRequeued = errors.New("queued Task launch returned to the queue")

const launchRetryNoticeAfter = 5

func (s *Service) failLaunchStep(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, intent store.Action, members []taskMember, requeue bool, cause error) error {
	var lockWait *fileLockWaitError
	if requeue && errors.As(cause, &lockWait) {
		err := requeueLaunch(ctx, db, home, project, task, intent, members, cause)
		if err == nil {
			return errLaunchRequeued
		}
		cause = errors.Join(cause, fmt.Errorf("return Task to the queue: %w", err))
	}
	_ = s.failSpawn(ctx, db, project, task.ID, task.Title, cause.Error())
	return cause
}

func requeueLaunch(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, intent store.Action, members []taskMember, cause error) error {
	if err := removePartialSandbox(ctx, home, project, task, members); err != nil {
		return err
	}
	if err := db.RequeueLaunch(ctx, intent, cause); err != nil {
		return err
	}
	retry, err := db.LaunchRetry(ctx, task.ID)
	if err != nil || retry.Failures < launchRetryNoticeAfter {
		return nil
	}
	summary := fmt.Sprintf("Queued Task %s could not start %d times: %v. It stays queued and Posse keeps retrying.", taskIDString(task.Seq), retry.Failures, cause)
	_, _ = db.RaiseNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "task_stuck", Summary: summary, DataJSON: `{"posture":"launch_retry"}`, CreatedAt: currentTime()}, "launch_retry")
	return nil
}

// Delete the Task branch only where this start left a checkout. Elsewhere the
// branch predates the start and may hold work.
func removePartialSandbox(ctx context.Context, home string, project store.Project, task store.Task, members []taskMember) error {
	root := filepath.Join(home, "tasks", project.Name, taskIDString(task.Seq))
	var mirrors []string
	if len(members) == 0 {
		members = []taskMember{{repoTarget: repoTarget{Name: project.Name}}}
	}
	for _, member := range members {
		if _, err := os.Lstat(filepath.Join(root, project.Name, member.Path, ".git")); err == nil {
			mirrors = append(mirrors, filepath.Join(home, "mirrors", project.Name, member.Name+".git"))
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if err := removeTree(root); err != nil {
		return err
	}
	for _, mirror := range mirrors {
		if _, err := gitOutput(ctx, mirror, "worktree", "prune"); err != nil {
			return err
		}
		if _, err := gitOutput(ctx, mirror, "update-ref", "-d", "refs/heads/"+task.Branch); err != nil {
			return err
		}
	}
	return nil
}
