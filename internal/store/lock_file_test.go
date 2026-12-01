package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A confined Worker opens existing lock files read-only. The store lock helper
// must still take an exclusive flock(2) on that descriptor and exclude a second
// holder; an fcntl write lock would fail with EBADF instead.
func TestReadOnlyLockFileTakesExclusiveLockAndExcludesSecondHolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a read-only file for writing")
	}
	path := filepath.Join(t.TempDir(), "posse.db.mount-lock")
	if err := os.WriteFile(path, nil, 0o400); err != nil {
		t.Fatal(err)
	}
	holder, err := acquireStoreFileLock(context.Background(), path, "read-only test")
	if err != nil {
		t.Fatalf("exclusive lock through the read-only fallback: %v", err)
	}
	flags, err := unix.FcntlInt(holder.Fd(), unix.F_GETFL, 0)
	if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY {
		t.Fatalf("fallback lock descriptor access mode = %#x, %v; want read-only", flags&unix.O_ACCMODE, err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if second, err := acquireStoreFileLock(waitCtx, path, "read-only test"); !errors.Is(err, context.DeadlineExceeded) {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second exclusive lock = %v, want it to wait while the first holder keeps the lock", err)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := acquireStoreFileLock(context.Background(), path, "read-only test")
	if err != nil {
		t.Fatalf("second exclusive lock after release: %v", err)
	}
	_ = second.Close()
}
