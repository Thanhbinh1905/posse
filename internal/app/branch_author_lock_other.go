//go:build !linux

package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
)

func acquireBranchAuthorFileLock(ctx context.Context, _ string, commonDir string, scope [32]byte) (*os.File, error) {
	path := filepath.Join(commonDir, fmt.Sprintf("posse-branch-author-%x.lock", scope[:12]))
	return acquireFileLockWithin(ctx, path, fileLockWaitBudget)
}
