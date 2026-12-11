package app

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/execution"
	"github.com/thanhbinh1905/posse/internal/store"
)

type pruneItem struct {
	kind        string
	label       string
	path        string
	state       string
	reason      string
	bytes       int64
	seq         int
	sha         string
	sandbox     store.Sandbox
	files       []string
	taskID      int64
	repoRoot    string
	sandboxPath string
	repo        string
}

func taskScratchPruneItems(ctx context.Context, db *store.DB, home string, project store.Project) ([]pruneItem, error) {
	path, err := taskScratchPath(home, project, store.Task{Seq: 1})
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(path)
	scratchRoot := filepath.Dir(root)
	for _, directory := range []string{scratchRoot, root} {
		info, err := os.Lstat(directory)
		if os.IsNotExist(err) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refuse to inspect unsafe Task scratch root %s", directory)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	items := []pruneItem{}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasPrefix(entry.Name(), "t") {
			continue
		}
		seq, err := strconv.Atoi(strings.TrimPrefix(entry.Name(), "t"))
		if err != nil || seq < 1 || "t"+strconv.Itoa(seq) != entry.Name() {
			continue
		}
		path := filepath.Join(root, entry.Name())
		state, reason, taskID, eligible, err := taskScratchPruneOwnership(ctx, db, project, seq)
		if err != nil {
			return nil, err
		}
		if !eligible {
			continue
		}
		bytes, err := pathBytes(path)
		if err != nil {
			return nil, err
		}
		items = append(items, pruneItem{kind: "scratch", label: entry.Name(), path: path, state: state, reason: reason, bytes: bytes, seq: seq, taskID: taskID})
	}
	return items, nil
}

func taskScratchPruneOwnership(ctx context.Context, db *store.DB, project store.Project, seq int) (string, string, int64, bool, error) {
	task, err := db.Task(ctx, project.ID, taskIDString(seq))
	if store.IsNotFound(err) {
		return "orphan", "Task no longer exists", 0, true, nil
	}
	if err != nil {
		return "", "", 0, false, err
	}
	if !terminalScratchState(task.State) {
		return string(task.State), "Task is active", task.ID, false, nil
	}
	if _, err := db.IntentByTask(ctx, task.ID); err == nil {
		return string(task.State), "Task has an active operation", task.ID, false, nil
	} else if !store.IsNotFound(err) {
		return "", "", 0, false, err
	}
	sandbox, err := db.SandboxByTask(ctx, task.ID)
	if err == nil && sandbox.State != "idle" && sandbox.State != "broken" {
		return string(task.State), "Task still owns a Sandbox", task.ID, false, nil
	}
	if err != nil && !store.IsNotFound(err) {
		return "", "", 0, false, err
	}
	return string(task.State), "terminal Task scratch", task.ID, true, nil
}

func terminalScratchState(state store.State) bool {
	switch state {
	case store.StateMerged, store.StateTornDown, store.StateFailed, store.StateLost:
		return true
	default:
		return false
	}
}

func expiredTaskArtifactItems(home string, project store.Project, tasks []store.Task, retention time.Duration, now time.Time) ([]pruneItem, error) {
	items := []pruneItem{}
	cutoff := now.Add(-retention).UnixMilli()
	for _, task := range tasks {
		if task.State != store.StateTornDown || task.UpdatedAt > cutoff {
			continue
		}
		root, exists, err := safeTaskArtifactRoot(home, project, task.Seq)
		if err != nil {
			return nil, err
		}
		if !exists {
			continue
		}
		files, bytes, err := taskArtifactFiles(root)
		if err != nil {
			return nil, err
		}
		if len(files) == 0 {
			continue
		}
		items = append(items, pruneItem{kind: "artifacts", label: taskIDString(task.Seq), path: root, state: string(task.State), reason: "Task artifacts exceeded retention", bytes: bytes, seq: task.Seq, files: files})
	}
	return items, nil
}

func safeTaskArtifactRoot(home string, project store.Project, seq int) (string, bool, error) {
	if project.Name == "" || project.Name == "." || project.Name == ".." || filepath.Base(project.Name) != project.Name || strings.ContainsAny(project.Name, `/\\`) {
		return "", false, fmt.Errorf("unsafe Project name %q for Task artifacts", project.Name)
	}
	if seq < 1 {
		return "", false, fmt.Errorf("invalid Task sequence %d for artifacts", seq)
	}
	homeRoot, err := filepath.Abs(home)
	if err != nil {
		return "", false, err
	}
	homeRoot, err = filepath.EvalSymlinks(homeRoot)
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	root := filepath.Join(homeRoot, "projects", project.Name, "tasks", taskIDString(seq))
	for _, directory := range []string{
		filepath.Join(homeRoot, "projects"),
		filepath.Join(homeRoot, "projects", project.Name),
		filepath.Join(homeRoot, "projects", project.Name, "tasks"),
		root,
	} {
		info, err := os.Lstat(directory)
		if os.IsNotExist(err) {
			return root, false, nil
		}
		if err != nil {
			return "", false, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("refuse to inspect Task artifacts beneath unsafe directory %s", directory)
		}
	}
	return root, true, nil
}

func taskArtifactFiles(root string) ([]string, int64, error) {
	preserve := map[string]bool{"task.toml": true, "brief.md": true, "launch.md": true, "relaunch.md": true, "findings.toon": true}
	files := []string{}
	var bytes int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if preserve[relative] {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		files = append(files, relative)
		bytes += info.Size()
		return nil
	})
	if os.IsNotExist(err) {
		return nil, 0, nil
	}
	return files, bytes, err
}

func removeTaskArtifacts(home string, project store.Project, seq int, files []string) error {
	root, exists, err := safeTaskArtifactRoot(home, project, seq)
	if err != nil || !exists {
		return err
	}
	return removeTaskArtifactFiles(root, files)
}

func removeTaskArtifactFiles(root string, files []string) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	rootInfo, err := os.Lstat(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("refuse to remove artifacts beneath non-directory Task data %s", root)
	}
	for _, relative := range files {
		if filepath.IsAbs(relative) || filepath.Clean(relative) != relative || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("unsafe Task artifact path %q", relative)
		}
		path := filepath.Join(root, relative)
		missingParent := false
		for directory := filepath.Dir(path); ; directory = filepath.Dir(directory) {
			directoryRelative, err := filepath.Rel(root, directory)
			if err != nil || directoryRelative == ".." || strings.HasPrefix(directoryRelative, ".."+string(os.PathSeparator)) {
				return fmt.Errorf("task artifact parent escapes Task data: %s", directory)
			}
			info, err := os.Lstat(directory)
			if os.IsNotExist(err) {
				missingParent = true
				break
			}
			if err != nil {
				return err
			}
			if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refuse to remove artifacts through unsafe directory %s", directory)
			}
			if info.Mode().Perm()&0o700 != 0o700 {
				if err := os.Chmod(directory, info.Mode().Perm()|0o700); err != nil {
					return err
				}
			}
			if directory == root {
				break
			}
		}
		if missingParent {
			continue
		}
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refuse to remove non-regular Task artifact %s", path)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		for directory := filepath.Dir(path); directory != root && pathInside(directory, root); directory = filepath.Dir(directory) {
			if err := os.Remove(directory); err != nil {
				break
			}
		}
	}
	return nil
}

func mergedOrDiscardedBranchItems(ctx context.Context, db *store.DB, home string, project store.Project, tasks []store.Task) ([]pruneItem, error) {
	items := []pruneItem{}
	for _, task := range tasks {
		if task.Branch == "" || !strings.HasPrefix(task.Branch, "posse/") || task.State != store.StateMerged && task.State != store.StateTornDown {
			continue
		}
		blocked, err := taskBranchPruneBlocked(ctx, db, task)
		if err != nil {
			return nil, err
		}
		if blocked {
			continue
		}
		approved, err := db.LatestApprovalBranchSHA(ctx, task.ID, "discard")
		if store.IsNotFound(err) {
			approved = ""
		} else if err != nil {
			return nil, err
		}
		if project.IsWorkspace() {
			workspaceItems, err := workspaceBranchPruneItems(ctx, db, home, project, task, approved)
			if err != nil {
				return nil, err
			}
			items = append(items, workspaceItems...)
			continue
		}
		checkedOut, err := branchCheckedOutInLiveWorktree(ctx, project.Root, task.Branch)
		if err != nil {
			return nil, err
		}
		if checkedOut {
			continue
		}
		branchRef := "refs/heads/" + task.Branch
		sha, err := gitOutput(ctx, project.Root, "rev-parse", "--verify", branchRef)
		if err != nil {
			if isMissingGitRef(err) {
				continue
			}
			return nil, err
		}
		targetRef := "refs/heads/" + taskTargetBranch(project, task)
		var targetErr error
		if task.MergeMode == "local" {
			_, targetErr = gitOutput(ctx, project.Root, "rev-parse", "--verify", targetRef+"^{commit}")
		} else {
			targetRef, targetErr = taskTargetRef(ctx, project, task)
		}
		discardBaseRef := task.BaseRef
		if discardBaseRef == "" {
			discardBaseRef = project.DefaultBranch
		}
		eligible, reason := false, ""
		if approved != "" && sha == approved {
			captured, err := discardTipBundleExists(ctx, home, project, task, project.Name, project.Root, sha, discardBaseRef)
			if err != nil {
				return nil, err
			}
			if captured {
				eligible, reason = true, "approved discard tip is captured"
			}
		} else if deletes, err := taskDeletesBranchOnMerge(task, ""); err != nil {
			return nil, err
		} else if deletes {
			if targetErr == nil {
				if _, err := gitOutput(ctx, project.Root, "merge-base", "--is-ancestor", branchRef, targetRef); err == nil {
					eligible, reason = true, "Task branch is merged"
				}
			}
			if !eligible && deliveredByPullRequest(task.MergeMode) {
				observation, observationErr := db.LatestPRObservation(ctx, task.ID)
				if observationErr != nil && !store.IsNotFound(observationErr) {
					return nil, observationErr
				}
				if observationErr == nil && observation.State == "MERGED" && sha == observation.HeadSHA {
					eligible, reason = true, "merged PR head is captured"
				}
			}
		}
		if !eligible {
			continue
		}
		baseRef := discardBaseRef
		if targetErr == nil {
			baseRef = targetRef
		}
		bytes, err := gitReachableBytes(ctx, project.Root, branchRef, baseRef)
		if err != nil {
			return nil, err
		}
		items = append(items, pruneItem{kind: "branch", label: task.Branch, path: project.Root, state: string(task.State), reason: reason, bytes: bytes, seq: task.Seq, sha: sha, taskID: task.ID})
	}
	return items, nil
}

func taskBranchPruneBlocked(ctx context.Context, db *store.DB, task store.Task) (bool, error) {
	adoptions, err := db.TaskAdoptions(ctx, task.ID)
	if err != nil {
		return false, err
	}
	for _, a := range adoptions {
		if a.SourceTaskID == task.ID {
			return true, nil
		}
	}
	if _, err := db.IntentByTask(ctx, task.ID); err == nil {
		return true, nil
	} else if !store.IsNotFound(err) {
		return false, err
	}
	sandbox, err := db.SandboxByTask(ctx, task.ID)
	if err == nil {
		return sandbox.TaskID == task.ID && (sandbox.State == "held" || sandbox.State == "releasing" || sandbox.State == "pruning"), nil
	}
	if store.IsNotFound(err) {
		return false, nil
	}
	return false, err
}

func branchCheckedOutInAnyWorktree(ctx context.Context, root, branch string) (bool, error) {
	listing, err := gitOutput(ctx, root, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	want := "refs/heads/" + branch
	for _, line := range strings.Split(listing, "\n") {
		if strings.TrimSpace(strings.TrimPrefix(line, "branch ")) == want && strings.HasPrefix(line, "branch ") {
			return true, nil
		}
	}
	return false, nil
}

func branchCheckedOutInLiveWorktree(ctx context.Context, root, branch string) (bool, error) {
	listing, err := gitOutput(ctx, root, "worktree", "list", "--porcelain")
	if err != nil {
		return false, err
	}
	want := "refs/heads/" + branch
	for _, block := range strings.Split(listing, "\n\n") {
		var path, checkedOutBranch string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "worktree "):
				path = strings.TrimPrefix(line, "worktree ")
			case strings.HasPrefix(line, "branch "):
				checkedOutBranch = strings.TrimPrefix(line, "branch ")
			}
		}
		if checkedOutBranch != want || path == "" {
			continue
		}
		if _, err := os.Lstat(path); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}

func workspaceBranchPruneItems(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, approved string) ([]pruneItem, error) {
	repos, err := db.TaskRepos(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	projectRepos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	approvedTips := map[string]string{}
	for _, pair := range strings.Split(approved, ",") {
		if repository, sha, ok := strings.Cut(pair, "="); ok {
			approvedTips[repository] = sha
		}
	}
	items := []pruneItem{}
	for _, repo := range repos {
		root := filepath.Join(project.Root, repo.Repo)
		var defaultBranch string
		found := false
		for _, projectRepo := range projectRepos {
			if projectRepo.Name == repo.Repo {
				root = filepath.Join(project.Root, projectRepo.Path)
				defaultBranch = projectRepo.DefaultBranch
				found = true
				break
			}
		}
		if !found {
			continue
		}
		checkedOut, err := branchCheckedOutInLiveWorktree(ctx, root, task.Branch)
		if err != nil {
			return nil, err
		}
		if checkedOut {
			continue
		}
		branchRef := "refs/heads/" + task.Branch
		discardBase := repo.BaseRef
		if discardBase == "" {
			discardBase = defaultBranch
		}
		memberProject := project
		memberProject.Root, memberProject.DefaultBranch, memberProject.Kind = root, defaultBranch, store.ProjectKindRepo
		memberTask := task
		memberTask.TargetBranch = repo.TargetBranch
		targetRef := "refs/heads/" + taskTargetBranch(memberProject, memberTask)
		var targetErr error
		if repo.MergeMode == "local" {
			_, targetErr = gitOutput(ctx, root, "rev-parse", "--verify", targetRef+"^{commit}")
		} else {
			targetRef, targetErr = taskTargetRef(ctx, memberProject, memberTask)
		}
		branchBase := discardBase
		if targetErr == nil {
			branchBase = targetRef
		}
		sha, err := gitOutput(ctx, root, "rev-parse", "--verify", branchRef)
		if err != nil {
			if isMissingGitRef(err) {
				continue
			}
			return nil, err
		}
		eligible, reason := false, ""
		if approvedSHA := approvedTips[repo.Repo]; approvedSHA != "" && sha == approvedSHA {
			captured, err := discardTipBundleExists(ctx, home, project, task, repo.Repo, root, sha, discardBase)
			if err != nil {
				return nil, err
			}
			if !captured {
				continue
			}
			eligible, reason = true, "approved discard tip is captured"
		} else if deletes, err := taskDeletesBranchOnMerge(task, repo.Repo); err != nil {
			return nil, err
		} else if deletes && repo.State == store.TaskRepoMerged && repo.MergedRef != "" && repo.GatedSHA == sha {
			if _, err := gitOutput(ctx, root, "merge-base", "--is-ancestor", sha, repo.MergedRef); err == nil || deliveredByPullRequest(repo.MergeMode) {
				eligible, reason = true, "Task branch is merged"
			}
		}
		if !eligible {
			continue
		}
		bytes, err := gitReachableBytes(ctx, root, branchRef, branchBase)
		if err != nil {
			return nil, err
		}
		items = append(items, pruneItem{kind: "branch", label: task.Branch, path: root, state: string(task.State), reason: reason, bytes: bytes, seq: task.Seq, sha: sha, taskID: task.ID})
	}
	return items, nil
}

func discardTipBundleExists(ctx context.Context, home string, project store.Project, task store.Task, repository, root, sha, baseRef string) (bool, error) {
	if baseRef != "" {
		if base, err := gitOutput(ctx, root, "merge-base", sha, baseRef); err == nil && base == sha {
			return true, nil
		}
	}
	homeRoot, err := filepath.Abs(home)
	if err != nil {
		return false, err
	}
	homeRoot, err = filepath.EvalSymlinks(homeRoot)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	artifactRoot := filepath.Join(homeRoot, "projects", project.Name, "tasks", taskIDString(task.Seq), "discard")
	relative, err := filepath.Rel(homeRoot, artifactRoot)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return false, fmt.Errorf("discard artifact path escapes Posse home: %s", artifactRoot)
	}
	for directory := artifactRoot; ; directory = filepath.Dir(directory) {
		info, err := os.Lstat(directory)
		if os.IsNotExist(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false, nil
		}
		if directory == homeRoot {
			break
		}
	}
	bundle := filepath.Join(artifactRoot, discardTipName(repository, sha))
	info, err := os.Lstat(bundle)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, nil
	}
	if _, err := gitOutput(ctx, root, "bundle", "verify", bundle); err != nil {
		return false, nil
	}
	heads, err := gitOutput(ctx, root, "bundle", "list-heads", bundle)
	if err != nil {
		return false, nil
	}
	return bundleHasCommit(heads, sha), nil
}

func gitReachableBytes(ctx context.Context, root, ref, base string) (int64, error) {
	command := exec.CommandContext(ctx, "git", "-C", root, "rev-list", "--objects", ref, "--not", base)
	output, err := command.Output()
	if err != nil {
		return 0, err
	}
	ids := []string{}
	seen := map[string]bool{}
	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	for scanner.Scan() {
		id := strings.Fields(scanner.Text())
		if len(id) > 0 && !seen[id[0]] {
			seen[id[0]] = true
			ids = append(ids, id[0])
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	check := exec.CommandContext(ctx, "git", "-C", root, "cat-file", "--batch-check=%(objectsize)")
	check.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	output, err = check.Output()
	if err != nil {
		return 0, err
	}
	var total int64
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		size, err := strconv.ParseInt(strings.TrimSpace(line), 10, 64)
		if err == nil {
			total += size
		}
	}
	return total, nil
}

func staleOwnedWorktreeItems(ctx context.Context, db *store.DB, project store.Project, home string, sandboxes []store.Sandbox) ([]pruneItem, error) {
	type repository struct {
		root       string
		memberPath string
	}
	repositories := []repository{{root: project.Root}}
	if project.IsWorkspace() {
		projectRepos, err := db.ProjectRepos(ctx, project.ID)
		if err != nil {
			return nil, err
		}
		repositories = nil
		for _, repo := range projectRepos {
			if repo.Status == store.RepoMissing {
				continue
			}
			repositories = append(repositories, repository{root: filepath.Join(project.Root, repo.Path), memberPath: repo.Path})
		}
	}
	managed := poolProjectPath(home, project.Name)
	items := []pruneItem{}
	seen := map[string]bool{}
	for _, repository := range repositories {
		listing, err := gitOutput(ctx, repository.root, "worktree", "list", "--porcelain")
		if err != nil {
			return nil, err
		}
		for _, block := range strings.Split(listing, "\n\n") {
			var path string
			prunable := false
			for _, line := range strings.Split(block, "\n") {
				if strings.HasPrefix(line, "worktree ") {
					path = strings.TrimPrefix(line, "worktree ")
				}
				if strings.HasPrefix(line, "prunable ") {
					prunable = true
				}
			}
			if !prunable || path == "" || !safeManagedSandboxParent(home, project.Name) {
				continue
			}
			sandboxPath := filepath.Clean(path)
			if project.IsWorkspace() {
				var ok bool
				sandboxPath, ok = managedWorkspaceWorktreeSandbox(managed, path, repository.memberPath)
				if !ok {
					continue
				}
			} else if !managedSandboxPath(managed, path) {
				continue
			}
			if _, err := os.Lstat(path); err == nil || !os.IsNotExist(err) {
				continue
			}
			if seen[filepath.Clean(path)] {
				continue
			}
			seen[filepath.Clean(path)] = true
			if project.IsWorkspace() {
				info, statErr := os.Lstat(sandboxPath)
				if statErr == nil && (!info.IsDir() || info.Mode()&os.ModeSymlink != 0) {
					continue
				} else if statErr != nil && !os.IsNotExist(statErr) {
					return nil, statErr
				}
			}
			canonicalSandbox, err := execution.CanonicalPath(sandboxPath)
			if err != nil {
				return nil, err
			}
			var knownSandbox store.Sandbox
			for _, sandbox := range sandboxes {
				canonical, err := execution.CanonicalPath(sandbox.Path)
				if err != nil {
					return nil, err
				}
				if canonical == canonicalSandbox {
					knownSandbox = sandbox
					break
				}
			}
			if knownSandbox.ID != 0 && (knownSandbox.State == "held" || knownSandbox.State == "releasing" || knownSandbox.State == "pruning" || knownSandbox.TaskID != 0) {
				continue
			}
			items = append(items, pruneItem{
				kind: "worktree-registration", label: filepath.Base(sandboxPath), path: filepath.Clean(path),
				state: "stale", reason: "missing Posse-owned Sandbox checkout", sandbox: knownSandbox,
				repoRoot: repository.root, sandboxPath: sandboxPath,
			})
		}
	}
	return items, nil
}

func managedWorkspaceWorktreeSandbox(managed, path, memberPath string) (string, bool) {
	root, err := execution.CanonicalPath(managed)
	if err != nil {
		return "", false
	}
	canonical, err := execution.CanonicalPath(path)
	if err != nil {
		return "", false
	}
	relative, err := filepath.Rel(root, canonical)
	if err != nil || relative == "." || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", false
	}
	parts := strings.Split(filepath.Clean(relative), string(filepath.Separator))
	if len(parts) < 2 {
		return "", false
	}
	if _, ok := sandboxDirectoryNumber(parts[0]); !ok {
		return "", false
	}
	if filepath.Clean(filepath.Join(parts[1:]...)) != filepath.Clean(memberPath) {
		return "", false
	}
	return filepath.Join(managed, parts[0]), true
}

func safeManagedSandboxPath(home, project, path string) bool {
	root := poolProjectPath(home, project)
	if !managedSandboxPath(root, path) || !safeManagedSandboxParent(home, project) {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func safeManagedSandboxParent(home, project string) bool {
	root := poolProjectPath(home, project)
	for _, directory := range []string{filepath.Dir(root), root} {
		info, err := os.Lstat(directory)
		if os.IsNotExist(err) {
			return true
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

func managedSandboxPath(root, path string) bool {
	root, err := execution.CanonicalPath(root)
	if err != nil {
		return false
	}
	absolute, err := execution.CanonicalPath(path)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(root, absolute)
	if err != nil || filepath.Dir(relative) != "." {
		return false
	}
	name := filepath.Base(relative)
	_, ok := sandboxDirectoryNumber(name)
	return ok
}

func removeStaleWorktreeRegistration(ctx context.Context, root, path string) error {
	common, err := gitOutput(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	common = strings.TrimSpace(common)
	adminRoot := filepath.Join(common, "worktrees")
	entries, err := os.ReadDir(adminRoot)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	want, err := execution.CanonicalPath(filepath.Join(path, ".git"))
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		admin := filepath.Join(adminRoot, entry.Name())
		gitdir := filepath.Join(admin, "gitdir")
		info, err := os.Lstat(gitdir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		contents, err := os.ReadFile(gitdir)
		if err != nil {
			return err
		}
		registered := strings.TrimSpace(string(contents))
		if !filepath.IsAbs(registered) {
			registered = filepath.Join(admin, registered)
		}
		canonical, err := execution.CanonicalPath(registered)
		if err != nil {
			return err
		}
		if canonical != want {
			continue
		}
		return os.RemoveAll(admin)
	}
	return nil
}

func pathBytes(root string) (int64, error) {
	var total int64
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	if os.IsNotExist(err) {
		return 0, nil
	}
	return total, err
}
