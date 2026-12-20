//go:build linux

package app

import (
	"errors"
	"fmt"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/thanhbinh1905/posse/internal/store"
)

// sandboxProcessHandle signals one process instance through a pidfd, so a
// reused PID is never signalled.
type sandboxProcessHandle struct {
	pid      int
	fd int
}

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
	return &sandboxProcessHandle{pid: pid, fd: fd}, nil
}

func (handle *sandboxProcessHandle) PID() int { return handle.pid }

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

func (handle *sandboxProcessHandle) Close() error {
	if handle.fd < 0 {
		return nil
	}
	err := unix.Close(handle.fd)
	handle.fd = -1
	return err
}
