package app

import (
	"context"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
)

func requireGitUnbornTaskSupport(ctx context.Context) error {
	return requireGitVersion(ctx, 36, "Git 2.36 or newer is required for unborn-branch Task worktrees")
}

func requireGitVersion(ctx context.Context, minimumMinor int, requirement string) error {
	output, err := commandOutputArgs(ctx, "", "git", "--version")
	if err != nil {
		return cli.Fail("git_failed", "Git is required to initialize this Project: "+err.Error())
	}
	fields := strings.Fields(string(output))
	if len(fields) < 3 {
		return cli.Fail("git_failed", "could not determine Git's version")
	}
	parts := strings.Split(fields[2], ".")
	if len(parts) < 2 {
		return cli.Fail("git_failed", "could not determine Git's version")
	}
	major, majorErr := strconv.Atoi(parts[0])
	minor, minorErr := strconv.Atoi(parts[1])
	if majorErr != nil || minorErr != nil || major < 2 || (major == 2 && minor < minimumMinor) {
		return cli.Fail("git_failed", requirement, "Upgrade Git before continuing")
	}
	return nil
}
