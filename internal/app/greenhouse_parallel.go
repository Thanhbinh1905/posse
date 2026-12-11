package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/store"
)

type parallelReviewAction string

const (
	parallelReviewSkip   parallelReviewAction = "skip"
	parallelReviewStart  parallelReviewAction = "start"
	parallelReviewResume parallelReviewAction = "resume"
)

type parallelReviewOwner struct {
	PID         int    `json:"pid"`
	Head        string `json:"head"`
	RequestedAt int64  `json:"requested_at"`
}

func nextGreenhouseLedgerGrant(requests []store.GreenhouseReviewRequest, taskID int64, repository, prefix string) int {
	next := 1
	for _, request := range requests {
		if request.TaskID != taskID || request.Repository != repository || !strings.HasPrefix(request.Grant, prefix+"/r") {
			continue
		}
		number, err := strconv.Atoi(strings.TrimPrefix(request.Grant, prefix+"/r"))
		if err == nil && number >= next {
			next = number + 1
		}
	}
	return next
}

const greenhouseReviewFailureLimit = 3

func repeatedGreenhouseReviewFailures(requests []store.GreenhouseReviewRequest, taskID int64, repository, head string) (int, int64) {
	count, latestFailure := 0, int64(0)
	for _, request := range requests {
		if request.TaskID != taskID || request.Repository != repository || request.RequestedHead != head {
			continue
		}
		failures := request.FailureCount
		if failures == 0 && request.Outcome == "failed" {
			failures = 1
		}
		count += failures
		if failures > 0 {
			latestFailure = max(latestFailure, request.SettledAt)
		}
	}
	return count, latestFailure
}

func greenhouseReviewHasRefusedRequest(requests []store.GreenhouseReviewRequest, taskID int64, repository, head string) bool {
	for _, request := range requests {
		if request.TaskID == taskID && request.Repository == repository && request.RequestedHead == head && request.Outcome == "refused" {
			return true
		}
	}
	return false
}

func greenhouseReviewRetryAt(requests []store.GreenhouseReviewRequest, taskID int64, repository, head string) int64 {
	count, latestFailure := repeatedGreenhouseReviewFailures(requests, taskID, repository, head)
	for _, request := range requests {
		if request.TaskID != taskID || request.Repository != repository || request.RequestedHead != head || request.Outcome != "refused" {
			continue
		}
		count++
		latestFailure = max(latestFailure, request.SettledAt)
	}
	if count == 0 {
		return 0
	}
	delay := time.Duration(30*(1<<min(count-1, 3))) * time.Second
	return latestFailure + delay.Milliseconds()
}

func greenhouseReviewBackoffUntil(now int64, requests []store.GreenhouseReviewRequest, taskID int64, repository, head string, explicitStart bool, latestFailure string) int64 {
	retryBackoff := !explicitStart || transientGreenhouseFailure(errors.New(latestFailure)) || greenhouseReviewHasRefusedRequest(requests, taskID, repository, head)
	retryAt := int64(0)
	if retryBackoff {
		retryAt = greenhouseReviewRetryAt(requests, taskID, repository, head)
	}
	if resetAt := greenhouseFailureResetAt(latestFailure); resetAt > retryAt {
		retryAt = resetAt
	}
	if now < retryAt {
		return retryAt
	}
	return 0
}

func greenhouseFailureResetAt(reason string) int64 {
	const marker = "reset_at="
	index := strings.LastIndex(reason, marker)
	if index < 0 {
		return 0
	}
	fields := strings.Fields(reason[index+len(marker):])
	if len(fields) == 0 {
		return 0
	}
	value := strings.TrimRight(fields[0], ").,")
	resetAt, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return 0
	}
	return resetAt.UnixMilli()
}

func nextParallelReviewAction(hasVerdict, hasPending bool) parallelReviewAction {
	if hasPending {
		return parallelReviewResume
	}
	if hasVerdict {
		return parallelReviewSkip
	}
	return parallelReviewStart
}

func parallelReviewLockPath(roundDir, repository string) string {
	return filepath.Join(roundDir, repository+".parallel.lock")
}

func parallelReviewOwnerPath(roundDir, repository string) string {
	return filepath.Join(roundDir, repository+".parallel-owner.json")
}

func parallelReviewPending(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func parallelPendingGrant(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var pending struct {
		Grant string `json:"grant"`
	}
	if err := json.Unmarshal(data, &pending); err != nil {
		return "", err
	}
	return pending.Grant, nil
}

func parallelRequestMetadata(head string, requestedAt int64, hasPending bool, owner *parallelReviewOwner) (string, int64) {
	if hasPending && owner != nil {
		if owner.Head != "" {
			head = owner.Head
		}
		if owner.RequestedAt > 0 {
			requestedAt = owner.RequestedAt
		}
	}
	return head, requestedAt
}

func acquireParallelReviewLock(path string) (*os.File, bool, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return file, false, nil
}

func inheritedParallelReviewLock(fd int, path string) (*os.File, error) {
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		return nil, errors.New("invalid inherited parallel review lock")
	}
	fileInfo, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	pathInfo, err := os.Stat(path)
	if err != nil || !os.SameFile(fileInfo, pathInfo) {
		_ = file.Close()
		return nil, errors.New("inherited parallel review lock does not match its path")
	}
	return file, nil
}

func parallelReviewInFlight(path string) (bool, error) {
	file, busy, err := acquireParallelReviewLock(path)
	if err != nil || busy {
		return busy, err
	}
	return false, releaseParallelReviewLock(file)
}

func releaseParallelReviewLock(file *os.File) error {
	if file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	closeErr := file.Close()
	return errors.Join(unlockErr, closeErr)
}

func readParallelReviewOwner(path string) (*parallelReviewOwner, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var owner parallelReviewOwner
	if err := json.Unmarshal(data, &owner); err != nil {
		return nil, err
	}
	if owner.PID < 2 || owner.Head == "" {
		return nil, errors.New("invalid parallel review owner")
	}
	return &owner, nil
}

func writeParallelReviewOwner(path string, owner parallelReviewOwner) error {
	data, err := json.Marshal(owner)
	if err != nil {
		return err
	}
	return atomicfile.Write(path, data, 0o600)
}

func clearParallelReviewOwner(path, pending string, pid int) error {
	owner, err := readParallelReviewOwner(path)
	if err != nil || owner == nil || owner.PID != pid {
		return err
	}
	if _, err := os.Stat(pending); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
