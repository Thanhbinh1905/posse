package app

import (
	"context"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
)

func requireGitUnbornTaskSupport(ctx context.Context) error {
	return requireGitVersion(ctx, 36, "Git 2.36 or newer is required for unborn-branch Task worktrees")
}

func requireGitVersion(ctx context.Context, minimumMinor int, requirement string) error {
	output, err := commandOutputArgs(ctx, "", "git", "--version")
	if err != nil {
		return axi.Failure("git_unavailable", "Git is required to initialize this Project", false, err.Error())
	}
	fields := strings.Fields(string(output))
	if len(fields) < 3 {
		return axi.Failure("git_version_unknown", "could not determine Git's version", false)
	}
	parts := strings.Split(fields[2], ".")
	if len(parts) < 2 {
		return axi.Failure("git_version_unknown", "could not determine Git's version", false)
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil || major < 2 || (major == 2 && minor < minimumMinor) {
		return axi.Failure("git_version_unsupported", requirement, false, "Upgrade Git before continuing")
	}
	return nil
}
