//go:build !linux

package app

import (
	"context"
	"os"
)

func acquireBranchAuthorFileLock(ctx context.Context, _ string, commonDir string, scope [32]byte) (*os.File, error) {
	return acquireBranchAuthorFallbackLock(ctx, commonDir, scope)
}
