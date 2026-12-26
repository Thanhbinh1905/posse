package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const gitFetchAttempts = 4

const gitFetchTimeoutAttempts = 3

// A fetch holding the lock can legitimately run for several seconds and retry
// after a timeout, and concurrent Worker publishes routinely queue behind each other.
var fetchLockWaitBudget = gitFetchTimeoutAttempts * externalCommandTimeout

const fetchLockBusyReason = "another origin fetch is in progress; retry, or find a stopped one with `fuser` on the lock"

func gitFetch(ctx context.Context, root string, args ...string) (string, error) {
	lock, err := acquireRepositoryFetchLock(ctx, root)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	defer unix.Flock(int(lock.Fd()), unix.LOCK_UN)

	commandArgs := append([]string{"fetch", "--no-tags", "--no-write-fetch-head"}, args...)
	for attempt, timeouts := 0, 0; ; attempt++ {
		output, err := gitOutput(ctx, root, commandArgs...)
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			if timeouts++; timeouts < gitFetchTimeoutAttempts {
				continue
			}
			return output, fmt.Errorf("fetch timed out on all %d attempts: %w", timeouts, err)
		}
		if err == nil || attempt+1 >= gitFetchAttempts || !isTransientGitFetchLock(err) {
			return output, err
		}
		delay := 25 * time.Millisecond * time.Duration(1<<attempt)
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return "", ctx.Err()
		}
	}
}

func acquireRepositoryFetchLock(ctx context.Context, root string) (*os.File, error) {
	commonDir, err := repositoryCommonDir(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("resolve Git common directory for fetch lock: %w", err)
	}
	return acquireFileLockReason(ctx, repositoryFetchLockPath(commonDir), fetchLockWaitBudget, fetchLockBusyReason)
}

func acquireRepositorySyncLock(ctx context.Context, root string) (*os.File, error) {
	return repositorySyncLock(ctx, root, fileLockWaitBudget)
}

func repositorySyncLock(ctx context.Context, root string, budget time.Duration) (*os.File, error) {
	commonDir, err := repositoryCommonDir(ctx, root)
	if err != nil {
		return nil, fmt.Errorf("resolve Git common directory for sync lock: %w", err)
	}
	return acquireFileLockWithin(ctx, repositorySyncLockPath(commonDir), budget)
}

func repositoryFetchLockPath(commonDir string) string {
	return filepath.Join(commonDir, "posse-fetch.lock")
}

func repositorySyncLockPath(commonDir string) string {
	return filepath.Join(commonDir, "posse-sync.lock")
}

func repositoryCommonDir(ctx context.Context, root string) (string, error) {
	commonDir, err := gitOutput(ctx, root, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(root, commonDir)
	}
	commonDir, err = filepath.Abs(commonDir)
	if err != nil {
		return "", err
	}
	if commonDir, err = filepath.EvalSymlinks(commonDir); err != nil {
		return "", err
	}
	return commonDir, nil
}

func isTransientGitFetchLock(err error) bool {
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "cannot lock ref") || strings.Contains(message, "another git process seems to be running") {
		return true
	}
	return strings.Contains(message, ".lock") &&
		(strings.Contains(message, "file exists") || strings.Contains(message, "unable to create") || strings.Contains(message, "could not create"))
}
