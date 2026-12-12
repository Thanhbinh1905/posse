package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

// The pool that workspace Tasks still use until they get their own mirrors (W2.5).

var errSandboxDefaultRefUnavailable = errors.New("no safe local default ref is available to reset the Sandbox")

// unbornIdleBranch is the unborn branch an idle Sandbox waits on while the
// default branch has no commit. Git cannot detach HEAD without a commit, and
// waiting on the default branch would check it out in the Sandbox once it
// gains its first commit.
const unbornIdleBranch = "posse/unborn"

func sandboxAcquisitionFailure(sandbox store.Sandbox, step string, err error) *axi.Error {
	var resetErr *sandboxResetError
	if errors.As(err, &resetErr) {
		step, err = resetErr.step, resetErr.err
	}
	return axi.Failure(
		"sandbox_acquisition_failed",
		fmt.Sprintf("sandbox-%d failed during %s: %v", sandbox.Number, step, err),
		true,
		"Inspect the failed Task checkout before relaunching it",
	)
}

func abandonUnpreparedSandbox(ctx context.Context, db *store.DB, task store.Task, sandbox store.Sandbox) error {
	if err := db.BeginSandboxRelease(ctx, sandbox.ID, task.ID); err != nil {
		return err
	}
	return db.FinishSandboxRelease(ctx, sandbox.ID, task.ID)
}

func sandboxDefaultRef(ctx context.Context, target repoTarget) (string, bool) {
	if _, err := gitOutput(ctx, target.Root, "remote", "get-url", "origin"); err == nil {
		return "refs/remotes/origin/" + target.DefaultBranch, true
	}
	return "refs/heads/" + target.DefaultBranch, false
}

// resetUnbornWorktree empties a worktree of a repository whose default branch
// has no commit and leaves it on the unborn branch named branch.
func resetUnbornWorktree(ctx context.Context, path, branch, clean string) error {
	if _, err := gitOutput(ctx, path, "switch", "--discard-changes", "--orphan", branch); err != nil {
		return err
	}
	if _, err := gitOutput(ctx, path, "read-tree", "--empty"); err != nil {
		return err
	}
	return cleanWorktree(ctx, path, clean)
}

func sandboxResetRef(ctx context.Context, target repoTarget, fetch bool) (string, bool, error) {
	remoteRef := "refs/remotes/origin/" + target.DefaultBranch
	localRef := "refs/heads/" + target.DefaultBranch
	_, remoteErr := gitOutput(ctx, target.Root, "remote", "get-url", "origin")
	remote := remoteErr == nil
	if remote && fetch {
		return remoteRef, true, nil
	}
	if remote {
		if _, err := gitOutput(ctx, target.Root, "rev-parse", "--verify", "--quiet", remoteRef+"^{commit}"); err == nil {
			return remoteRef, false, nil
		}
	}
	if _, err := gitOutput(ctx, target.Root, "rev-parse", "--verify", "--quiet", localRef+"^{commit}"); err == nil {
		return localRef, remote, nil
	}
	return "", remote, fmt.Errorf("%w: checked %s and %s", errSandboxDefaultRefUnavailable, remoteRef, localRef)
}

// resetWorktree detaches a Sandbox worktree at the repository's default branch
// and cleans it. Teardown and unrequested workspace Members use the last fetched
// ref; acquisition fetches before new work starts.
func resetWorktree(ctx context.Context, path string, target repoTarget, clean string, fetch bool) error {
	if defaultBranchUnborn(ctx, target) {
		if err := resetUnbornWorktree(ctx, path, unbornIdleBranch, clean); err != nil {
			return &sandboxResetError{step: "reset unborn worktree", err: err}
		}
		return nil
	}
	ref, remote, err := sandboxResetRef(ctx, target, fetch)
	if err != nil {
		return &sandboxResetError{step: "resolve reset ref", err: err}
	}
	if remote && fetch {
		if _, err := gitFetch(ctx, target.Root, "origin"); err != nil {
			return &sandboxResetError{step: "fetch default branch", err: err}
		}
	}
	if _, err := gitOutput(ctx, path, "checkout", "--detach", "--force", ref); err != nil {
		return &sandboxResetError{step: "checkout default branch", err: err}
	}
	if _, err := gitOutput(ctx, path, "reset", "--hard", ref); err != nil {
		return &sandboxResetError{step: "reset tracked files", err: err}
	}
	hasSubmodules, err := worktreeHasSubmodules(ctx, path)
	if err != nil {
		return &sandboxResetError{step: "check for submodules", err: err}
	}
	if hasSubmodules {
		if _, err := commandStdoutArgsWithEnv(ctx, path, []string{"PATH=" + gitSubmodulePath()}, "git", "-C", path, "submodule", "update", "--init", "--recursive", "--force"); err != nil {
			return &sandboxResetError{step: "update submodules", err: fmt.Errorf("git submodule update --init --recursive --force: %w", err)}
		}
	}
	if err := cleanWorktree(ctx, path, clean); err != nil {
		return &sandboxResetError{step: "clean untracked files", err: err}
	}
	return nil
}

// cleanWorktree removes untracked files, and ignored ones for a pristine clean,
// and verifies that nothing remains.
func cleanWorktree(ctx context.Context, path, clean string) error {
	if err := makeSandboxUntrackedWritable(ctx, path, clean); err != nil {
		return err
	}
	args := []string{"clean", "-fd"}
	if clean == "pristine" {
		args = []string{"clean", "-fdx"}
	}
	if _, err := gitOutput(ctx, path, args...); err != nil {
		return err
	}
	status, err := gitStatusOutput(ctx, path, "--porcelain")
	if err != nil {
		return err
	}
	if status != "" {
		return fmt.Errorf("sandbox is not clean: %s", status)
	}
	return nil
}

func makeSandboxUntrackedWritable(ctx context.Context, path, clean string) error {
	root, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	trackedOutput, err := gitOutputRaw(ctx, root, "ls-files", "-z")
	if err != nil {
		return err
	}
	trackedDirs := map[string]bool{}
	for _, tracked := range strings.Split(trackedOutput, "\x00") {
		for parent := filepath.Dir(filepath.FromSlash(tracked)); parent != "."; parent = filepath.Dir(parent) {
			trackedDirs[filepath.ToSlash(parent)] = true
		}
	}
	untrackedOutput, err := gitOutputRaw(ctx, root, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return err
	}
	paths := strings.Split(untrackedOutput, "\x00")
	if clean == "pristine" {
		ignoredOutput, err := gitOutputRaw(ctx, root, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")
		if err != nil {
			return err
		}
		paths = append(paths, strings.Split(ignoredOutput, "\x00")...)
	}
	writable := map[string]bool{}
	for _, candidate := range paths {
		if candidate == "" {
			continue
		}
		relative := filepath.Clean(filepath.FromSlash(candidate))
		if filepath.IsAbs(relative) || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("git reported an untracked path outside the Sandbox: %q", candidate)
		}
		target := relative
		for parent := filepath.Dir(relative); parent != "."; parent = filepath.Dir(parent) {
			if trackedDirs[filepath.ToSlash(parent)] {
				break
			}
			target = parent
		}
		writable[target] = true
	}
	for target := range writable {
		if err := makeSandboxPathWritable(root, target); err != nil {
			return err
		}
	}
	return nil
}

func makeSandboxPathWritable(root, relative string) error {
	parts := strings.Split(filepath.ToSlash(relative), "/")
	current := root
	for index, part := range parts {
		current = filepath.Join(current, filepath.FromSlash(part))
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if index < len(parts)-1 {
			if !info.IsDir() {
				return nil
			}
			if info.Mode().Perm()&0o700 != 0o700 {
				if err := os.Chmod(current, info.Mode()|0o700); err != nil {
					return err
				}
			}
			continue
		}
		return makeSandboxTreeWritable(current)
	}
	return nil
}

func makeSandboxTreeWritable(path string) error {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && info.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if info.Mode().Perm()&0o200 == 0 {
			return os.Chmod(path, info.Mode()|0o200)
		}
		return nil
	}
	if info.Mode().Perm()&0o700 != 0o700 {
		if err := os.Chmod(path, info.Mode()|0o700); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := makeSandboxTreeWritable(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func sandboxWorktreeClean(ctx context.Context, path string) bool {
	if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
		return false
	}
	status, err := gitStatusOutput(ctx, path, "--porcelain", "--ignore-submodules=all")
	if err != nil || status != "" {
		return false
	}
	return submodulesHaveNoUnsavedWork(ctx, path) == nil
}

func submodulesHaveNoUnsavedWork(ctx context.Context, path string) error {
	_, err := gitOutput(ctx, path, "submodule", "foreach", "--recursive", `status=$(git status --porcelain --ignore-submodules=all); if test -n "$status"; then echo "uncommitted work in $displaypath: $status" >&2; exit 1; fi; upstream=$(git rev-parse --abbrev-ref --symbolic-full-name '@{upstream}' 2>/dev/null) || upstream=; if test -n "$upstream"; then if test -n "$(git rev-list "$upstream..HEAD")"; then echo "unpushed commits in $displaypath" >&2; exit 1; fi; elif test -z "$(git branch -r --contains HEAD)"; then echo "cannot verify whether commits are pushed in $displaypath" >&2; exit 1; fi`)
	return err
}

func breakSandbox(ctx context.Context, db *store.DB, project store.Project, task store.Task, sandbox store.Sandbox, reason string, cause error) error {
	if sandbox.State != "held" || sandbox.TaskID != task.ID {
		return store.ErrStateRace
	}
	if err := withSandboxStateLock(ctx, db, func() error { return db.BreakSandbox(ctx, sandbox.ID, task.ID) }); err != nil {
		return err
	}
	summary := fmt.Sprintf("sandbox-%d: %s", sandbox.Number, reason)
	if cause != nil {
		summary += ": " + truncate(strings.TrimSpace(cause.Error()), 400)
	}
	_, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "sandbox_broken", Summary: summary + ". Inspect the checkout and preserve its work before removing it", DataJSON: `{}`})
	return err
}

type sandboxResetError struct {
	step string
	err  error
}

func (e *sandboxResetError) Error() string { return fmt.Sprintf("%s: %v", e.step, e.err) }
func (e *sandboxResetError) Unwrap() error { return e.err }
