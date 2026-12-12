package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

// defaultBranchUnborn reports whether the repository's default branch has no
// commit yet: its checkout is on that branch, and neither the branch nor
// origin's copy exists.
func defaultBranchUnborn(ctx context.Context, target repoTarget) bool {
	head, err := gitOutput(ctx, target.Root, "symbolic-ref", "--quiet", "HEAD")
	if err != nil || head != "refs/heads/"+target.DefaultBranch {
		return false
	}
	for _, ref := range []string{"refs/heads/" + target.DefaultBranch, "refs/remotes/origin/" + target.DefaultBranch} {
		if _, err := gitOutput(ctx, target.Root, "rev-parse", "--verify", "--quiet", ref+"^{commit}"); err == nil {
			return false
		}
	}
	return true
}

func projectRepoTarget(project store.Project) repoTarget {
	return repoTarget{Root: project.Root, DefaultBranch: project.DefaultBranch}
}

func gitSubmodulePath() string {
	paths := filepath.SplitList(os.Getenv("PATH"))
	for _, standard := range []string{"/usr/local/bin", "/usr/bin", "/bin"} {
		if info, err := os.Stat(standard); err == nil && info.IsDir() {
			found := false
			for _, path := range paths {
				if path == standard {
					found = true
					break
				}
			}
			if !found {
				paths = append(paths, standard)
			}
		}
	}
	return strings.Join(paths, string(os.PathListSeparator))
}

func worktreeHasSubmodules(ctx context.Context, path string) (bool, error) {
	if _, err := os.Stat(filepath.Join(path, ".gitmodules")); err == nil {
		return true, nil
	} else if !os.IsNotExist(err) {
		return false, err
	}
	entries, err := gitOutputRaw(ctx, path, "ls-files", "--stage", "-z")
	if err != nil {
		return false, err
	}
	for _, entry := range strings.Split(entries, "\x00") {
		if strings.HasPrefix(entry, "160000 ") {
			return true, nil
		}
	}
	return false, nil
}
