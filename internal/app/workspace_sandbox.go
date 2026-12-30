package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/store"
)

// sharedFilesLimit caps the shared workspace files copied into each Sandbox, so a
// large artifact at the workspace root fails loudly instead of filling the disk.
const (
	sharedFilesLimit   = 64 << 20
	sharedEntriesLimit = 10000
)

var mergeRank = map[string]int{"local": 0, "pr": 1, "greenhouse": 2}

// taskMember is one member repository a workspace Task checks out.
type taskMember struct {
	repoTarget
	Path         string // relative to the Project root and to the Sandbox
	MergeMode    string
	BaseRef      string
	BaseCommit   string
	TargetBranch string
}

func singleRootRepositoryMember(project store.Project, members []taskMember) bool {
	return project.Kind == store.ProjectKindRepo && len(members) == 1 && members[0].Path == "."
}

func (s *Service) planTaskMembersWithChoice(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, brief dispatch.Brief, reviewed *store.Task, userChoice bool) ([]taskMember, string, error) {
	if project.Kind == store.ProjectKindRepo {
		return s.planRepositoryTaskMember(ctx, db, project, cfg, brief, reviewed, userChoice)
	}
	if !project.HasMembers() {
		if brief.RootContext != "" {
			return nil, "", cli.Fail("brief_invalid", "root_context: is valid only in a workspace Project", "Remove `root_context:` from the Brief")
		}
		if len(brief.Repos) > 0 {
			return nil, "", cli.Fail("brief_invalid", "repos: is valid only in a workspace Project", "Remove `repos:` from the Brief")
		}
		if len(brief.BaseByRepo) > 0 || len(brief.TargetByRepo) > 0 {
			return nil, "", cli.Fail("brief_invalid", "base and target member maps are valid only in a workspace Project", "Use a scalar `base:` or `target:` branch in a repository Project")
		}
		return nil, "", nil
	}
	requested := brief.Repos
	if reviewed != nil {
		reviewedRepos, err := db.TaskRepos(ctx, reviewed.ID)
		if err != nil {
			return nil, "", err
		}
		if len(requested) == 0 {
			for _, repo := range reviewedRepos {
				requested = append(requested, repo.Repo)
			}
		}
		for _, name := range requested {
			found := false
			for _, repo := range reviewedRepos {
				found = found || repo.Repo == name
			}
			if !found {
				return nil, "", cli.Fail("brief_invalid", "the reviewed Task does not touch member "+name, "List only members of "+taskIDString(reviewed.Seq)+" in `repos:`")
			}
		}
	}
	if len(requested) == 0 && brief.Type == "change" {
		return nil, "", cli.Fail("brief_invalid", "a Change Brief in a workspace Project must list the members it changes in `repos:`", "Add `repos: [<member>, ...]` to the Brief frontmatter; `posse --full` lists members")
	}
	if err := validateBranchMapMembers("base", brief.BaseByRepo, requested); err != nil {
		return nil, "", err
	}
	if err := validateBranchMapMembers("target", brief.TargetByRepo, requested); err != nil {
		return nil, "", err
	}
	if err := discoverWorkspaceMembers(ctx, db, project, requested...); err != nil {
		return nil, "", err
	}
	repos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, "", err
	}
	byName := map[string]store.ProjectRepo{}
	for _, repo := range repos {
		byName[repo.Name] = repo
	}
	members := make([]taskMember, 0, len(requested))
	taskMode := "local"
	for _, name := range requested {
		repo, found := byName[name]
		if !found || repo.Status != store.RepoActive {
			return nil, "", cli.Fail("brief_invalid", fmt.Sprintf("repos: %s is not a member of Project %s", name, project.Name), "Run `posse --full` to list members")
		}
		member := taskMember{repoTarget: repoTarget{Name: repo.Name, Root: filepath.Join(project.Root, repo.Path), DefaultBranch: repo.DefaultBranch}, Path: repo.Path}
		remote := originHost(ctx, member.Root)
		member.MergeMode = memberMergeMode(cfg, repo.Name, remote)
		if brief.Delivery != "" {
			if !userChoice && mergeRank[brief.Delivery] < mergeRank[member.MergeMode] {
				return nil, "", cli.Fail("brief_invalid", fmt.Sprintf("delivery %s would loosen member %s from %s", brief.Delivery, name, member.MergeMode), "Remove the delivery: line, or write delivery: "+member.MergeMode)
			}
			member.MergeMode = brief.Delivery
		}
		if member.MergeMode != "local" && remote == "" {
			return nil, "", cli.Fail("brief_invalid", "member "+name+" has no origin and can only Merge locally", "Remove delivery from the Brief")
		}
		member.BaseRef = memberBaseRef(member.repoTarget, remote != "")
		members = append(members, member)
	}
	// Validate every Member's compatibility before resolving any branch.
	for i := range members {
		member := &members[i]
		repo := byName[member.Name]
		if brief.Type == "change" {
			baseBranch, baseSelected := branchSelection(brief.Base, brief.BaseByRepo, repo.Name)
			if baseSelected {
				if err := member.selectBase(ctx, db, project, baseBranch); err != nil {
					return nil, "", err
				}
			}
			var targetSelected bool
			member.TargetBranch, targetSelected = targetBranchForTask(cfg, brief, repo.Name, repo.DefaultBranch)
			if targetSelected {
				targetRef, err := selectedBranchRef(ctx, member.Root, member.TargetBranch, "target")
				if err != nil {
					return nil, "", err
				}
				if baseFromTarget(cfg, brief, repo.Name, repo.DefaultBranch) {
					member.BaseRef = targetRef
				}
			}
		}
		if reviewed != nil && reviewed.Type == "change" {
			view, memberTask := project, *reviewed
			view.Root = member.Root
			memberTask.WorktreePath = filepath.Join(reviewed.WorktreePath, member.Path)
			member.BaseRef = reviewed.Branch
			member.Root = taskRepositoryRoot(view, memberTask)
		}
		if mergeRank[member.MergeMode] > mergeRank[taskMode] {
			taskMode = member.MergeMode
		}
	}
	return members, taskMode, nil
}

func (s *Service) planRepositoryTaskMember(ctx context.Context, db *store.DB, project store.Project, cfg config.Config, brief dispatch.Brief, reviewed *store.Task, userChoice bool) ([]taskMember, string, error) {
	if brief.RootContext != "" {
		return nil, "", cli.Fail("brief_invalid", "root_context: is valid only in a workspace Project", "Remove `root_context:` from the Brief")
	}
	if len(brief.Repos) > 0 {
		return nil, "", cli.Fail("brief_invalid", "repos: is valid only in a workspace Project", "Remove `repos:` from the Brief")
	}
	if len(brief.BaseByRepo) > 0 || len(brief.TargetByRepo) > 0 {
		return nil, "", cli.Fail("brief_invalid", "base and target member maps are valid only in a workspace Project", "Use a scalar `base:` or `target:` branch in a repository Project")
	}
	repos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, "", err
	}
	if len(repos) != 1 || repos[0].Path != "." || repos[0].Status != store.RepoActive {
		return nil, "", cli.Fail("project_not_found", "repository Project has no active root Member", "Run `posse sync` and retry")
	}
	repo := repos[0]
	member := taskMember{repoTarget: repoTarget{Name: repo.Name, Root: project.Root, DefaultBranch: repo.DefaultBranch}, Path: repo.Path}
	remote := originHost(ctx, member.Root)
	member.BaseRef = memberBaseRef(member.repoTarget, remote != "")
	member.MergeMode = memberMergeMode(cfg, "", remote)
	if brief.Delivery != "" {
		if !userChoice && mergeRank[brief.Delivery] < mergeRank[member.MergeMode] {
			return nil, "", cli.Fail("brief_invalid", fmt.Sprintf("delivery %s would loosen member %s from %s", brief.Delivery, repo.Name, member.MergeMode), "Remove the delivery: line, or write delivery: "+member.MergeMode)
		}
		member.MergeMode = brief.Delivery
	}
	if member.MergeMode != "local" && remote == "" {
		return nil, "", cli.Fail("git_failed", "Project "+project.Name+" has no origin remote to open a pull request against", "Add one with `git remote add origin <url>` and push "+repo.DefaultBranch+", or remove `delivery: pr` from the Brief to Merge locally")
	}
	if brief.Type == "change" {
		if brief.Base != "" {
			if err := member.selectBase(ctx, db, project, brief.Base); err != nil {
				return nil, "", err
			}
		} else {
			member.BaseRef, err = defaultBranchBase(ctx, project)
			if err != nil {
				return nil, "", err
			}
		}
		var targetSelected bool
		member.TargetBranch, targetSelected = targetBranchForTask(cfg, brief, repo.Name, repo.DefaultBranch)
		if targetSelected {
			targetRef, err := selectedBranchRef(ctx, member.Root, member.TargetBranch, "target")
			if err != nil {
				return nil, "", err
			}
			if baseFromTarget(cfg, brief, repo.Name, repo.DefaultBranch) {
				member.BaseRef = targetRef
			}
		}
	}
	if reviewed != nil && reviewed.Type == "change" {
		memberTask := *reviewed
		memberTask.WorktreePath = filepath.Join(reviewed.WorktreePath, member.Path)
		member.BaseRef = reviewed.Branch
		member.Root = taskRepositoryRoot(project, memberTask)
	}
	return []taskMember{member}, member.MergeMode, nil
}

func memberBaseRef(target repoTarget, hasOrigin bool) string {
	if hasOrigin {
		return "refs/remotes/origin/" + target.DefaultBranch
	}
	return "refs/heads/" + target.DefaultBranch
}

func (s *Service) acquireWorkspaceSandbox(ctx context.Context, db *store.DB, project store.Project, task store.Task, members []taskMember, home string, _ string, setup []string, rootContext string, localFallback ...*string) (string, error) {
	path := filepath.Join(home, "tasks", project.Name, taskIDString(task.Seq), project.Name)
	if err := db.SetTaskWorktree(ctx, task.ID, path); err != nil {
		return path, err
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		return path, err
	}
	targets, err := workspaceSandboxTargets(ctx, db, project)
	if err != nil {
		return path, err
	}
	reserved := map[string]bool{}
	for _, target := range targets {
		reserved[target.Path] = true
	}
	hasRootMember := project.Kind == store.ProjectKindRepo && len(targets) == 1 && targets[0].Path == "."
	if !hasRootMember && (rootContext == "" || rootContext == "legacy" || rootContext == "read-only") {
		if err := copySharedFilesWithMode(project.Root, path, reserved, rootContext == "read-only"); err != nil {
			return path, err
		}
	}
	rows := make([]store.TaskRepo, 0, len(members))
	for _, member := range members {
		worktree := filepath.Join(path, member.Path)
		base, err := addWorkspaceMember(ctx, home, project, task, member, worktree, localFallback...)
		if err != nil {
			return path, err
		}
		baseRef := base
		if task.Type != "research" && project.Kind == store.ProjectKindRepo {
			baseRef = member.BaseRef
			if plan, planErr := task.AdmittedBrief(); planErr == nil && plan != nil {
				for _, selected := range plan.Execution.Members {
					if selected.Name == member.Name && selected.BaseCommit != "" {
						baseRef = selected.BaseCommit
						break
					}
				}
			}
		}
		rows = append(rows, store.TaskRepo{Repo: member.Name, WorktreePath: worktree, BaseRef: baseRef, TargetBranch: member.TargetBranch, MergeMode: member.MergeMode})
	}
	if err := db.CreateTaskRepos(ctx, task.ID, rows); err != nil {
		return path, err
	}
	for _, command := range setup {
		if output, err := commandOutputArgs(ctx, path, "/bin/sh", "-c", command); err != nil {
			return path, cli.Fail("sandbox_setup_failed", fmt.Sprintf("setup %q failed: %s", command, truncate(strings.TrimSpace(output), 1200)), "Fix the setup command, then retry the Task")
		}
	}
	if rootContext == "read-only" {
		if err := makeWorkspaceSharedFilesReadOnly(path, reserved); err != nil {
			return path, err
		}
	}
	if rootContext != "legacy" && rootContext != "" {
		if err := writeWorkspaceRootBaseline(home, project, task, path, reserved); err != nil {
			return path, err
		}
	}
	return path, nil
}

type workspaceRootFingerprint struct {
	Mode   uint32 `json:"mode"`
	SHA256 string `json:"sha256,omitempty"`
	Link   string `json:"link,omitempty"`
}

func workspaceRootBaselinePath(home string, project store.Project, task store.Task) string {
	return filepath.Join(home, "projects", project.Name, ".workspace-root-baselines", taskIDString(task.Seq)+".json")
}

func writeWorkspaceRootBaseline(home string, project store.Project, task store.Task, root string, members map[string]bool) error {
	states, err := workspaceRootFileStates(root, members)
	if err != nil {
		return err
	}
	data, err := json.Marshal(states)
	if err != nil {
		return err
	}
	path := workspaceRootBaselinePath(home, project, task)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func workspaceRootFileStates(root string, members map[string]bool) (map[string]workspaceRootFingerprint, error) {
	states := map[string]workspaceRootFingerprint{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == "." {
			return err
		}
		if members[relative] || entry.Name() == ".git" && entry.IsDir() {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !safeWorkspaceRootPath(relative) {
			return fmt.Errorf("unsafe workspace-root path %q", relative)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		state := workspaceRootFingerprint{Mode: uint32(info.Mode() & (fs.ModeType | 0o777))}
		if info.Mode().IsRegular() {
			contents, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(contents)
			state.SHA256 = hex.EncodeToString(sum[:])
		} else if info.Mode()&os.ModeSymlink != 0 {
			state.Link, err = os.Readlink(path)
			if err != nil {
				return err
			}
		} else if !info.IsDir() {
			return fmt.Errorf("unsupported workspace-root file type at %s", relative)
		}
		states[relative] = state
		return nil
	})
	return states, err
}

func validateWorkspaceRootChanges(home string, project store.Project, task store.Task, members map[string]bool) error {
	path := workspaceRootBaselinePath(home, project, task)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read workspace root acquisition baseline: %w", err)
	}
	var baseline map[string]workspaceRootFingerprint
	if err := json.Unmarshal(data, &baseline); err != nil {
		return fmt.Errorf("decode workspace root acquisition baseline: %w", err)
	}
	current, err := workspaceRootFileStates(task.WorktreePath, members)
	if err != nil {
		return err
	}
	changed := []string{}
	for name, state := range current {
		if before, ok := baseline[name]; !ok || before != state {
			changed = append(changed, name)
		}
	}
	for name := range baseline {
		if _, ok := current[name]; !ok {
			changed = append(changed, name)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	sort.Strings(changed)
	failure := &workspaceRootChangedError{changed: changed}
	for _, name := range changed {
		_, present := current[name]
		if _, known := baseline[name]; !present || known {
			failure.leadOnly = append(failure.leadOnly, name)
		} else if parent := filepath.Dir(name); parent == "." || baseline[parent] != (workspaceRootFingerprint{}) {
			failure.movable = append(failure.movable, name)
		}
	}
	return failure
}

type workspaceRootChangedError struct{ changed, movable, leadOnly []string }

func (e *workspaceRootChangedError) Error() string {
	return fmt.Sprintf("shared workspace-root files changed: %q", e.changed)
}

func (e *workspaceRootChangedError) help(source, sandbox, scratch string) []string {
	var help []string
	if len(e.movable) > 0 {
		kept := filepath.Join(scratch, fmt.Sprintf("workspace-root-%d", currentTime()))
		var parents, moves []string
		for _, name := range e.movable {
			target := filepath.Join(kept, name)
			parents = append(parents, shellQuote(filepath.Dir(target)))
			moves = append(moves, "mv -- "+shellQuote(filepath.Join(sandbox, name))+" "+shellQuote(target))
		}
		help = append(help, fmt.Sprintf("You can write the Sandbox root. Move the added files out, then repeat `posse signal done` and name them in its note: `mkdir -p %s && %s`", strings.Join(slices.Compact(parents), " "), strings.Join(moves, " && ")))
	}
	if len(e.leadOnly) > 0 {
		help = append(help, fmt.Sprintf("Run `posse signal ask` to have the Lead restore %q in %s from %s, then repeat `posse signal done`", e.leadOnly, sandbox, source))
	}
	return help
}

func addWorkspaceMember(ctx context.Context, home string, project store.Project, task store.Task, member taskMember, path string, localFallback ...*string) (string, error) {
	view := project
	view.Root, view.DefaultBranch = member.Root, member.DefaultBranch
	mirror, err := ensureRepositoryMirror(ctx, home, view, member.repoTarget, member.TargetBranch, task.Type == "research")
	if err != nil {
		return "", err
	}
	// Only a Worker that runs Greenhouse goes without the push hook.
	useHooks := func(err error) error {
		switch {
		case err != nil:
			return err
		case task.Type == "change" && member.MergeMode == "greenhouse":
			// Absent when the mirror has no setting to copy.
			_, _ = gitOutput(ctx, path, "config", "--worktree", "--unset-all", "core.hooksPath")
			return nil
		}
		lock, err := acquireFileLockWithin(ctx, mirror+".lock", fetchLockWaitBudget)
		if err != nil {
			return err
		}
		return errors.Join(refuseTargetPushes(ctx, mirror, path), lock.Close())
	}
	if strings.HasPrefix(member.BaseRef, "posse/t") {
		member.Root = mirror
	} else if defaultBranchUnborn(ctx, member.repoTarget) {
		_, err = gitOutput(ctx, mirror, "worktree", "add", "--orphan", "-b", task.Branch, path)
		return member.BaseRef, useHooks(err)
	}
	plan, _ := task.AdmittedBrief()
	var base string
	if task.Type == "research" && (plan == nil || len(plan.Dependencies) == 0) {
		base, err = defaultBranchBase(ctx, view)
	} else {
		base, err = taskCheckoutBase(ctx, member.Root, task, member.Name, member.BaseRef, localFallback...)
	}
	if err != nil {
		return "", err
	}
	if task.Type == "research" || project.Kind == store.ProjectKindRepo || strings.HasPrefix(base, "refs/heads/") {
		base, err = gitOutput(ctx, member.Root, "rev-parse", "--verify", base+"^{commit}")
		if err != nil {
			return "", err
		}
	}
	if _, err := gitOutput(ctx, mirror, "cat-file", "-e", base+"^{commit}"); err != nil {
		base, err = gitOutput(ctx, member.Root, "rev-parse", base+"^{commit}")
		if err != nil {
			return "", err
		}
		if _, err := gitFetch(ctx, mirror, member.Root, base); err != nil {
			return "", err
		}
	}
	create := "-b"
	// A released start leaves its branch behind; resetting an ancestor of base loses no commit.
	if _, err := gitOutput(ctx, mirror, "merge-base", "--is-ancestor", "refs/heads/"+task.Branch, base); err == nil {
		create = "-B"
	}
	_, err = gitOutput(ctx, mirror, "worktree", "add", create, task.Branch, path, base)
	if err := useHooks(err); err != nil {
		return "", err
	}
	return base, updateSubmodules(ctx, path)
}

// workspaceSandboxTargets lists every member, including missing ones, so stale
// worktrees of a removed member are still reset and never copied as shared files.
func workspaceSandboxTargets(ctx context.Context, db *store.DB, project store.Project) ([]taskMember, error) {
	repos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	targets := make([]taskMember, 0, len(repos))
	for _, repo := range repos {
		if repo.Path != "." || project.Kind != store.ProjectKindRepo {
			if !safeWorkspaceRootPath(repo.Path) {
				return nil, fmt.Errorf("unsafe workspace Member path %q", repo.Path)
			}
		}
		targets = append(targets, taskMember{repoTarget: repoTarget{Name: repo.Name, Root: filepath.Join(project.Root, repo.Path), DefaultBranch: repo.DefaultBranch}, Path: repo.Path})
	}
	return targets, nil
}

func validateWorkspaceSandboxRoot(sandboxPath string) error {
	info, err := os.Lstat(sandboxPath)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("sandbox root is not a real directory")
	}
	return nil
}

func validateWorkspaceSandboxMemberPath(sandboxPath, memberPath string, allowRoot bool) error {
	if memberPath != "." || !allowRoot {
		if !safeWorkspaceRootPath(memberPath) {
			return fmt.Errorf("unsafe relative path %q", memberPath)
		}
	}
	if err := validateWorkspaceSandboxRoot(sandboxPath); err != nil {
		return err
	}
	current := sandboxPath
	if memberPath == "." {
		return nil
	}
	parts := strings.Split(memberPath, string(os.PathSeparator))
	for index, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("sandbox path component %q is a symlink", current)
		}
		if !info.IsDir() {
			return fmt.Errorf("sandbox path component %q is not a directory", current)
		}
		if index == len(parts)-1 {
			return nil
		}
	}
	return nil
}

func workspaceSandboxWorktreePresent(path string) (bool, error) {
	info, err := os.Lstat(filepath.Join(path, ".git"))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf(".git entry is a symlink")
	}
	return true, nil
}

// releaseWorkspaceSandbox preserves pre-scope cleanup for legacy plans. New scoped
// Tasks reset selected Members and remove clean legacy extras without resetting them.
func releaseWorkspaceSandbox(ctx context.Context, db *store.DB, project store.Project, task store.Task, clean string, removeSandbox func(context.Context, string, string) error) error {
	if err := validateWorkspaceSandboxRoot(task.WorktreePath); err != nil {
		return err
	}
	targets, err := workspaceSandboxTargets(ctx, db, project)
	if err != nil {
		return err
	}
	plan, err := task.AdmittedBrief()
	if err != nil {
		return err
	}
	legacyScope := plan == nil || plan.Execution.RootContext == ""
	taskRepos, err := db.TaskRepos(ctx, task.ID)
	if err != nil {
		return err
	}
	selected := make(map[string]bool, len(taskRepos))
	for _, repo := range taskRepos {
		selected[repo.Repo] = true
	}
	reserved := map[string]bool{}
	for _, target := range targets {
		reserved[target.Path] = true
		if err := validateWorkspaceSandboxMemberPath(task.WorktreePath, target.Path, project.Kind == store.ProjectKindRepo); err != nil {
			return fmt.Errorf("unsafe Member %s Sandbox path: %w", target.Name, err)
		}
		worktree := filepath.Join(task.WorktreePath, target.Path)
		present, err := workspaceSandboxWorktreePresent(worktree)
		if err != nil {
			return fmt.Errorf("inspect Member %s worktree: %w", target.Name, err)
		}
		if !present {
			continue
		}
		if selected[target.Name] || legacyScope {
			if _, err := os.Stat(target.Root); err != nil {
				continue
			}
			if err := submodulesHaveNoUnsavedWork(ctx, worktree); err != nil {
				return fmt.Errorf("%s submodule: %w", target.Name, err)
			}
			if err := resetWorktree(ctx, worktree, target.repoTarget, clean, false); err != nil {
				return fmt.Errorf("%s: %w", target.Name, err)
			}
			if project.Kind == store.ProjectKindRepo && target.Path == "." {
				return removeSandbox(ctx, target.Root, worktree)
			}
			continue
		}
		if _, err := os.Stat(target.Root); err != nil {
			return fmt.Errorf("cannot safely drain legacy Member %s worktree: repository is unavailable: %w", target.Name, err)
		}
		if !sandboxWorktreeClean(ctx, worktree) {
			return fmt.Errorf("cannot safely drain legacy Member %s worktree because it is not clean", target.Name)
		}
		branch, err := gitOutput(ctx, worktree, "branch", "--show-current")
		if err != nil {
			return fmt.Errorf("inspect legacy Member %s worktree: %w", target.Name, err)
		}
		if branch != "" {
			return fmt.Errorf("cannot safely drain legacy Member %s worktree because it is on branch %s", target.Name, branch)
		}
		if err := removeSandbox(ctx, target.Root, worktree); err != nil {
			return fmt.Errorf("drain legacy Member %s worktree: %w", target.Name, err)
		}
	}
	return removeSharedCopies(task.WorktreePath, reserved)
}

// removeSharedCopies deletes everything in a workspace Sandbox except member worktrees.
func removeSharedCopies(sandboxPath string, reserved map[string]bool) error {
	entries, err := os.ReadDir(sandboxPath)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if reserved[entry.Name()] {
			if _, err := os.Stat(filepath.Join(sandboxPath, entry.Name(), ".git")); err == nil {
				continue
			}
		}
		path := filepath.Join(sandboxPath, entry.Name())
		if err := makeSandboxTreeWritable(path); err != nil {
			return err
		}
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}

func copySharedFilesWithMode(root, sandboxPath string, reserved map[string]bool, readOnly bool) error {
	type entry struct {
		rel  string
		size int64
		dir  fs.DirEntry
	}
	var entries []entry
	var total int64
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == "." {
			return err
		}
		if d.IsDir() {
			if reserved[rel] || d.Name() == ".git" {
				return filepath.SkipDir
			}
			if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
				return filepath.SkipDir
			}
		}
		if readOnly && d.Type()&fs.ModeSymlink != 0 {
			return cli.Fail("sandbox_setup_failed", fmt.Sprintf("read-only workspace root context contains symlink %s", rel), "Remove the symlink or omit root_context from the Brief")
		}
		if readOnly && !d.IsDir() && !d.Type().IsRegular() {
			return cli.Fail("sandbox_setup_failed", fmt.Sprintf("read-only workspace root context contains unsupported file type %s", rel), "Remove the special file or omit root_context from the Brief")
		}
		if readOnly && len(entries) >= sharedEntriesLimit {
			return cli.Fail("sandbox_setup_failed", fmt.Sprintf("the shared workspace context contains more than %d entries", sharedEntriesLimit), "Reduce the selected shared-root context")
		}
		var size int64
		if d.Type().IsRegular() {
			info, err := d.Info()
			if err != nil {
				return err
			}
			size = info.Size()
			total += size
		}
		entries = append(entries, entry{rel: rel, size: size, dir: d})
		return nil
	})
	if err != nil {
		return err
	}
	if total > sharedFilesLimit {
		sort.Slice(entries, func(i, j int) bool { return entries[i].size > entries[j].size })
		largest := make([]string, 0, 3)
		for index := 0; index < len(entries) && index < 3; index++ {
			largest = append(largest, entries[index].rel+" ("+strconv.FormatInt(entries[index].size>>20, 10)+" MiB)")
		}
		return cli.Fail("sandbox_setup_failed", fmt.Sprintf("the shared workspace files add up to %d MiB, over the %d MiB a Sandbox copies", total>>20, sharedFilesLimit>>20), "Move large files out of "+root+"; the largest are "+strings.Join(largest, ", "))
	}
	for _, item := range entries {
		if err := copyEntry(filepath.Join(root, item.rel), filepath.Join(sandboxPath, item.rel), item.dir); err != nil {
			return err
		}
	}
	return nil
}

func makeWorkspaceSharedFilesReadOnly(sandboxPath string, reserved map[string]bool) error {
	var paths []string
	var total int64
	err := filepath.WalkDir(sandboxPath, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(sandboxPath, path)
		if err != nil || rel == "." {
			return err
		}
		if entry.IsDir() && (reserved[rel] || entry.Name() == ".git") {
			return filepath.SkipDir
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("unexpected symlink in copied read-only context: %s", rel)
		}
		if !entry.IsDir() && !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported file type in copied read-only context: %s", rel)
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			total += info.Size()
			if total > sharedFilesLimit {
				return cli.Fail("sandbox_setup_failed", fmt.Sprintf("the read-only workspace context exceeds %d MiB after setup", sharedFilesLimit>>20), "Reduce shared-root context or setup output")
			}
		}
		if entry.IsDir() || entry.Type().IsRegular() {
			if len(paths) >= sharedEntriesLimit {
				return cli.Fail("sandbox_setup_failed", fmt.Sprintf("the read-only workspace context exceeds %d entries after setup", sharedEntriesLimit), "Reduce shared-root context or setup output")
			}
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for index := len(paths) - 1; index >= 0; index-- {
		path := paths[index]
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode := info.Mode().Perm() &^ 0o222
		if info.IsDir() {
			mode |= 0o555
		} else {
			mode |= 0o444
		}
		if err := os.Chmod(path, mode); err != nil {
			return err
		}
	}
	return nil
}

func copyEntry(source, target string, d fs.DirEntry) error {
	info, err := d.Info()
	if err != nil {
		return err
	}
	switch {
	case d.IsDir():
		return os.MkdirAll(target, info.Mode().Perm()|0o700)
	case d.Type()&fs.ModeSymlink != 0:
		link, err := os.Readlink(source)
		if err != nil {
			return err
		}
		return os.Symlink(link, target)
	case d.Type().IsRegular():
		in, err := os.Open(source)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, in); err != nil {
			_ = out.Close()
			return err
		}
		return out.Close()
	default:
		return nil
	}
}

func commitsAhead(ctx context.Context, worktree, base, head string) (int, error) {
	baseRef, err := sandboxTargetRef(ctx, worktree, base)
	if err != nil {
		return 0, err
	}
	count, err := gitOutput(ctx, worktree, "rev-list", "--count", baseRef+".."+head)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(count)
}

func safeWorkspaceRootPath(path string) bool {
	return path != "" && path != "." && path != ".." && !filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.HasPrefix(path, ".."+string(os.PathSeparator))
}
