//go:build linux

package app

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Confined Workers can use the granted WAL file for keyed branch locks without another writable path.
func acquireBranchAuthorFileLock(ctx context.Context, path, _ string, scope [32]byte) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	offset := int64(binary.BigEndian.Uint64(scope[:8]) & (uint64(1)<<63 - 1))
	lockPath := fmt.Sprintf("%s@%d", path, offset)
	waitCtx, cancel := context.WithTimeout(ctx, fileLockWaitBudget)
	defer cancel()
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: int16(io.SeekStart), Start: offset, Len: 1}
	for {
		err = unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLK, &lock)
		if err == nil {
			return file, nil
		}
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
			_ = file.Close()
			return acquireFileLockWithin(ctx, path, fileLockWaitBudget)
		}
		if !errors.Is(err, unix.EAGAIN) && !errors.Is(err, unix.EACCES) && !errors.Is(err, unix.EINTR) {
			_ = file.Close()
			return nil, err
		}
		timer := time.NewTimer(25 * time.Millisecond)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			_ = file.Close()
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, ctx.Err()
			}
			return nil, &fileLockWaitError{path: lockPath}
		case <-timer.C:
		}
	}
}
