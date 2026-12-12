//go:build linux

package app

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/thanhbinh1905/posse/internal/store"
)

// sandboxProcessHandle signals one process instance through a pidfd, so a
// reused PID is never signalled.
type sandboxProcessHandle struct {
	pid      int
	fd       int
	identity string
}

func processIdentityCapabilityError() string { return "" }

func openSandboxProcessHandle(pid int) (*sandboxProcessHandle, error) {
	bootID, startTime, err := store.ProcessIdentityForPID(pid)
	if err != nil {
		return nil, err
	}
	fd, err := unix.PidfdOpen(pid, 0)
	for errors.Is(err, unix.EINTR) {
		fd, err = unix.PidfdOpen(pid, 0)
	}
	if err != nil {
		return nil, fmt.Errorf("open pidfd for PID %d: %w", pid, err)
	}
	currentBootID, currentStartTime, err := store.ProcessIdentityForPID(pid)
	if err != nil || currentBootID != bootID || currentStartTime != startTime {
		_ = unix.Close(fd)
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("PID %d changed process identity while opening its pidfd", pid)
	}
	return &sandboxProcessHandle{pid: pid, fd: fd, identity: bootID + "/" + startTime}, nil
}

func (handle *sandboxProcessHandle) PID() int { return handle.pid }

func (handle *sandboxProcessHandle) Identity() string { return handle.identity }

func (handle *sandboxProcessHandle) Signal(signal syscall.Signal) error {
	err := unix.PidfdSendSignal(handle.fd, unix.Signal(signal), nil, 0)
	for errors.Is(err, unix.EINTR) {
		err = unix.PidfdSendSignal(handle.fd, unix.Signal(signal), nil, 0)
	}
	if err != nil && !errors.Is(err, unix.ESRCH) {
		return fmt.Errorf("signal process instance %d: %w", handle.pid, err)
	}
	return nil
}

func (handle *sandboxProcessHandle) Alive() (bool, error) {
	poll := []unix.PollFd{{Fd: int32(handle.fd), Events: unix.POLLIN}}
	_, err := unix.Poll(poll, 0)
	for errors.Is(err, unix.EINTR) {
		_, err = unix.Poll(poll, 0)
	}
	if err != nil {
		return false, err
	}
	return poll[0].Revents&unix.POLLIN == 0, nil
}

func (handle *sandboxProcessHandle) Close() error {
	if handle.fd < 0 {
		return nil
	}
	err := unix.Close(handle.fd)
	handle.fd = -1
	return err
}

func sandboxProcessGroupID(pid int) (int, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(stat)[strings.LastIndexByte(string(stat), ')')+1:])
	if len(fields) < 3 {
		return 0, fmt.Errorf("process stat for PID %d has no process group", pid)
	}
	group, err := strconv.Atoi(fields[2])
	if err != nil || group <= 0 {
		return 0, fmt.Errorf("invalid process group for PID %d", pid)
	}
	return group, nil
}

func processGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}
