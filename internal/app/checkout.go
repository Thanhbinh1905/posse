package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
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
		if info, err := os.Stat(standard); err == nil && info.IsDir() && !slices.Contains(paths, standard) {
			paths = append(paths, standard)
		}
	}
	return strings.Join(paths, string(os.PathListSeparator))
}

// updateSubmodules updates one submodule at a time, because Git aborts a joint
// update at the first failed clone and leaves the others half checked out.
func updateSubmodules(ctx context.Context, path string) error {
	_, err := missingSubmodules(ctx, path, true)
	return err
}

func missingSubmodules(ctx context.Context, path string, update bool) ([]string, error) {
	entries, err := gitOutputRaw(ctx, path, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, entry := range strings.Split(entries, "\x00") {
		_, name, _ := strings.Cut(entry, "\t")
		if !strings.HasPrefix(entry, "160000 ") {
			continue
		}
		var updateErr error
		if update {
			_, updateErr = commandStdoutArgsWithEnv(ctx, path, []string{"PATH=" + gitSubmodulePath()}, "git", "submodule", "update", "--init", "--force", "--", name)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if _, err := os.Stat(filepath.Join(path, name, ".git")); os.IsNotExist(err) {
			missing = append(missing, name)
			continue
		}
		if updateErr != nil {
			return nil, cli.Fail("sandbox_setup_failed", "cannot check out submodule "+filepath.Join(path, name)+": "+updateErr.Error(), "Fix the submodule or its recorded commit, then retry the Task")
		}
		nested, err := missingSubmodules(ctx, filepath.Join(path, name), update)
		if err != nil {
			return nil, err
		}
		for _, child := range nested {
			missing = append(missing, filepath.Join(name, child))
		}
	}
	return missing, nil
}
