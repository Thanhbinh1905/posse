//go:build !linux

package app

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

type sandboxProcessHandle struct{ pid int }

func processIdentityCapabilityError() string {
	return "exact process-instance signaling with pidfds is unavailable on this platform"
}

func openSandboxProcessHandle(pid int) (*sandboxProcessHandle, error) {
	return nil, fmt.Errorf("process-instance signaling is unsupported on this platform; refusing to signal PID %d", pid)
}

func (handle *sandboxProcessHandle) PID() int { return handle.pid }

func (handle *sandboxProcessHandle) Identity() string { return "" }

func (handle *sandboxProcessHandle) Signal(syscall.Signal) error {
	return fmt.Errorf("process-instance signaling is unsupported on this platform")
}

func (handle *sandboxProcessHandle) Alive() (bool, error) {
	return false, fmt.Errorf("process-instance signaling is unsupported on this platform")
}

func (handle *sandboxProcessHandle) Close() error { return nil }

func sandboxProcessGroupID(pid int) (int, error) {
	return 0, fmt.Errorf("process group is unsupported on this platform for PID %d", pid)
}

func processGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}
