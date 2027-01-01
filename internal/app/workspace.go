package app

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/thanhbinh1905/posse/internal/cli"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

// detectedProject is what `posse up` finds in a folder
// that is not registered yet.
type detectedProject struct {
	Kind          string
	Root          string
	Name          string
	DefaultBranch string // repo Projects only
	Repos         []detectedRepo
	Hint          string
}

type detectedRepo struct {
	Name          string
	Path          string // relative to the workspace root
	DefaultBranch string
	Remote        string // origin host, or "" without an origin
}

// repoTarget is one repository posse works on: the Project itself for a repo
// Project (Name ""), or one member of a workspace Project.
const noOriginHost = "<no-origin>"

type repoTarget struct {
	Name          string
	Root          string
	DefaultBranch string
	OriginHost    string
}

// currentDir returns the working directory with symlinks resolved, so it compares
// equal to the resolved roots Git reports.
func currentDir() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if resolved, resolveErr := filepath.EvalSymlinks(dir); resolveErr == nil {
		dir = resolved
	}
	return filepath.Clean(dir), nil
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// detectProject finds the Project shape of dir: the enclosing Git repository, a
// workspace of direct child repositories, or a Directory Project without Git.
func detectProject(ctx context.Context, dir string) (detectedProject, error) {
	if top, err := gitTop(ctx, dir); err == nil {
		branch, err := defaultBranch(ctx, top)
		if err != nil {
			return detectedProject{}, cli.Fail("git_failed", "could not determine the default branch of "+top, err.Error(), "Check out the default branch or run `git remote set-head origin --auto`")
		}
		detected := detectedProject{Kind: store.ProjectKindRepo, Root: top, Name: projectName(filepath.Base(top)), DefaultBranch: branch}
		detected.Repos = []detectedRepo{{Name: detected.Name, Path: ".", DefaultBranch: branch, Remote: originHost(ctx, top)}}
		if parent := filepath.Dir(top); parent != top {
			if siblings, scanErr := scanWorkspace(ctx, parent); scanErr == nil && len(siblings) > 1 {
				if _, parentErr := gitTop(ctx, parent); parentErr != nil {
					detected.Hint = fmt.Sprintf("%s holds %d repositories; run `posse up` there to manage them as one workspace Project", parent, len(siblings))
				}
			}
		}
		return detected, nil
	}
	repos, err := scanWorkspace(ctx, dir)
	if err != nil {
		return detectedProject{}, err
	}
	kind := store.ProjectKindWorkspace
	if len(repos) == 0 {
		kind = store.ProjectKindDirectory
	}
	return detectedProject{Kind: kind, Root: dir, Name: projectName(filepath.Base(dir)), Repos: repos}, nil
}

func projectCapabilities(kind string) axi.Object {
	execution := "git-sandbox"
	if kind == store.ProjectKindDirectory {
		execution = "none"
	}
	return axi.Object{{Key: "interaction", Value: "ready"}, {Key: "execution", Value: execution}}
}

const directoryProjectHelp = "This Directory Project supports exploration and planning only. For Workers it must be a Git repository or hold some: with the User's consent, run `git init` and make a first commit here; the next Posse command picks it up"

func executionUnavailable(project store.Project) error {
	return cli.Fail("not_in_project", "Project "+project.Name+" is a Directory Project without Git: its Lead can explore and plan, but Posse admits no Tasks here", directoryProjectHelp)
}

// promoteDirectoryProject turns a Directory Project into the repo Project or
// Workspace its folder has become since registration. On any error it returns
// the Project unchanged.
func promoteDirectoryProject(ctx context.Context, db *store.DB, project store.Project) (store.Project, error) {
	if !project.IsDirectory() {
		return project, nil
	}
	detected, err := detectProject(ctx, project.Root)
	// A repository around the folder is not the folder becoming one.
	if err != nil || detected.Kind == store.ProjectKindDirectory || detected.Root != project.Root {
		return project, err
	}
	members := storedWorkspaceMembers(detected.Repos)
	if detected.Kind == store.ProjectKindRepo {
		members[0].Name, members[0].OriginHost = project.Name, ""
	}
	if err := db.PromoteDirectoryProject(ctx, project.ID, detected.Kind, members); err != nil {
		return project, err
	}
	promoted, err := db.ProjectByID(ctx, project.ID)
	if err != nil {
		return project, err
	}
	return promoted, nil
}

// scanWorkspace lists the direct child folders of root that are the top level of
// their own Git repository. Hidden folders and linked worktrees are skipped: a
// linked worktree is another checkout of a member, not a member of its own.
func scanWorkspace(ctx context.Context, root string, only ...string) ([]detectedRepo, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	repos := []detectedRepo{}
	names := map[string]string{}
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		name := projectName(entry.Name())
		if len(only) > 0 && !slices.Contains(only, name) {
			continue
		}
		path := filepath.Join(root, entry.Name())
		if _, err := os.Stat(filepath.Join(path, ".git")); err != nil {
			continue
		}
		top, err := gitTop(ctx, path)
		if err != nil || top != path {
			continue
		}
		gitDir, gitDirErr := gitOutput(ctx, path, "rev-parse", "--absolute-git-dir")
		commonDir, commonErr := gitOutput(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if gitDirErr != nil || commonErr != nil || filepath.Clean(gitDir) != filepath.Clean(commonDir) {
			continue
		}
		if name == "" {
			return nil, cli.Fail("usage", "cannot derive a member name from folder "+entry.Name(), "Rename the folder to use letters, digits, - or _")
		}
		if previous, taken := names[name]; taken {
			return nil, cli.Fail("usage", fmt.Sprintf("folders %s and %s both map to member name %s", previous, entry.Name(), name), "Rename one of the folders")
		}
		names[name] = entry.Name()
		branch, err := defaultBranch(ctx, path)
		if err != nil {
			return nil, cli.Fail("git_failed", "could not determine the default branch of member "+name, err.Error(), "Check out its default branch or run `git -C "+path+" remote set-head origin --auto`")
		}
		repos = append(repos, detectedRepo{Name: name, Path: entry.Name(), DefaultBranch: branch, Remote: originHost(ctx, path)})
	}
	sort.Slice(repos, func(i, j int) bool { return repos[i].Name < repos[j].Name })
	return repos, nil
}

// originHost returns the host of a repository's origin remote, or "" without one.
func originHost(ctx context.Context, root string) string {
	remote, err := gitOutput(ctx, root, "remote", "get-url", "origin")
	if err != nil || remote == "" {
		return ""
	}
	return remoteOriginHost(remote)
}

func remoteOriginHost(remote string) string {
	if strings.Contains(remote, "://") {
		if parsed, parseErr := url.Parse(remote); parseErr == nil && parsed.Hostname() != "" {
			return parsed.Hostname()
		}
		return "local"
	}
	hostPath := remote
	if at := strings.LastIndex(hostPath, "@"); at >= 0 {
		hostPath = hostPath[at+1:]
	}
	if separator := strings.IndexByte(hostPath, ':'); separator > 0 && !strings.ContainsRune(hostPath[:separator], '/') {
		return hostPath[:separator]
	}
	return "local"
}

// memberMergeMode is how one member Merges: its own `repositories.<name>.delivery`,
// else `local` when it has no origin to open a pull request against, else the Project's delivery.
func memberMergeMode(cfg config.Config, name, remote string) string {
	if repository, ok := cfg.Repositories[name]; ok && repository.Delivery != "" {
		return repository.Delivery
	}
	if remote == "" || remote == noOriginHost {
		return "local"
	}
	return cfg.Defaults.Delivery
}

// projectMergeMode is how a Project Merges. A repo Project Merges locally
// until it has an origin to open pull requests against.
func projectMergeMode(ctx context.Context, project store.Project, cfg config.Config) string {
	if project.IsDirectory() {
		return "local"
	}
	if project.Kind == store.ProjectKindWorkspace {
		return cfg.Defaults.Delivery
	}
	return memberMergeMode(cfg, "", originHost(ctx, project.Root))
}

func mirrorDelivery(ctx context.Context, project store.Project, cfg config.Config, target repoTarget) string {
	if project.Kind == store.ProjectKindWorkspace {
		remote := target.OriginHost
		if remote == "" {
			remote = originHost(ctx, target.Root)
		}
		return memberMergeMode(cfg, target.Name, remote)
	}
	return cfg.Defaults.Delivery
}

func discoverWorkspaceMembers(ctx context.Context, db *store.DB, project store.Project, names ...string) error {
	repos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return err
	}
	names = slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		return slices.ContainsFunc(repos, func(repo store.ProjectRepo) bool { return repo.Name == name && repo.Status == store.RepoActive })
	})
	if len(names) == 0 {
		return nil
	}
	detected, err := scanWorkspace(ctx, project.Root, names...)
	if err != nil || len(detected) == 0 {
		return err
	}
	return db.AddProjectRepos(ctx, project.ID, storedWorkspaceMembers(detected))
}

func storedWorkspaceMembers(detected []detectedRepo) []store.ProjectRepo {
	repos := make([]store.ProjectRepo, 0, len(detected))
	for _, repo := range detected {
		repos = append(repos, store.ProjectRepo{Name: repo.Name, Path: repo.Path, DefaultBranch: repo.DefaultBranch, OriginHost: savedOriginHost(repo.Remote)})
	}
	return repos
}

func projectTargets(ctx context.Context, db *store.DB, project store.Project) ([]repoTarget, error) {
	if project.IsDirectory() {
		return nil, nil
	}
	repos, err := db.ProjectRepos(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	targets := make([]repoTarget, 0, len(repos))
	for _, repo := range repos {
		if repo.Status != store.RepoActive {
			continue
		}
		targets = append(targets, repoTarget{Name: repo.Name, Root: filepath.Join(project.Root, repo.Path), DefaultBranch: repo.DefaultBranch, OriginHost: repo.OriginHost})
	}
	return targets, nil
}

func projectTarget(ctx context.Context, db *store.DB, project store.Project, name string) (repoTarget, error) {
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return repoTarget{}, err
	}
	for _, target := range targets {
		if target.Name == name {
			return target, nil
		}
	}
	return repoTarget{}, cli.Fail("project_not_found", fmt.Sprintf("Project %s has no member repository %q", project.Name, name), "Run `posse --full` to list members")
}

// registeredProjectFor resolves the most specific registered Project that
// contains dir, or the Project of the Task whose Sandbox contains dir.
func registeredProjectFor(ctx context.Context, db *store.DB, dir string) (store.Project, bool, error) {
	projects, err := db.Projects(ctx)
	if err != nil {
		return store.Project{}, false, err
	}
	dir = filepath.Clean(resolvedPath(dir))
	var best store.Project
	for _, candidate := range projects {
		if pathWithin(candidate.Root, dir) && len(candidate.Root) > len(best.Root) {
			best = candidate
		}
	}
	if best.ID != 0 {
		return best, true, nil
	}
	if task, err := taskForPath(ctx, db, dir); err == nil {
		project, err := db.ProjectByID(ctx, task.ProjectID)
		return project, err == nil, err
	}
	return store.Project{}, false, nil
}

// taskForPath finds the live-or-finished Task whose Sandbox contains dir.
func taskForPath(ctx context.Context, db *store.DB, dir string) (store.Task, error) {
	top, err := gitTop(ctx, dir)
	if err == nil {
		task, taskErr := db.TaskByWorktree(ctx, top)
		if taskErr == nil {
			return task, nil
		}
		if !store.IsNotFound(taskErr) {
			return store.Task{}, taskErr
		}
	}
	projects, err := db.Projects(ctx)
	if err != nil {
		return store.Task{}, err
	}
	for _, project := range projects {
		if project.IsDirectory() && pathWithin(project.Root, dir) {
			task, taskErr := db.TaskByWorktree(ctx, project.Root)
			if taskErr == nil {
				return task, nil
			}
			if !store.IsNotFound(taskErr) {
				return store.Task{}, taskErr
			}
		}
	}
	paths, err := db.SandboxPaths(ctx)
	if err != nil {
		return store.Task{}, err
	}
	for _, path := range paths {
		if pathWithin(resolvedPath(path), dir) {
			return db.TaskByWorktree(ctx, path)
		}
	}
	return store.Task{}, errNoTask
}

var errNoTask = fmt.Errorf("no Task owns this path: %w", store.ErrNotFound)

func resolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(path)
}

// detectionObject prints what registration would save.
func detectionObject(detected detectedProject, cfg config.Config) axi.Object {
	repos := make([]any, 0, len(detected.Repos))
	for _, repo := range detected.Repos {
		remote := repo.Remote
		if remote == "" {
			remote = "none"
		}
		repos = append(repos, axi.Object{
			{Key: "name", Value: repo.Name}, {Key: "default_branch", Value: repo.DefaultBranch},
			{Key: "remote", Value: remote}, {Key: "delivery", Value: memberMergeMode(cfg, repo.Name, repo.Remote)},
		})
	}
	object := axi.Object{
		{Key: "detected", Value: axi.Object{{Key: "project", Value: detected.Name}, {Key: "kind", Value: detected.Kind}, {Key: "root", Value: detected.Root}}},
		{Key: "repos", Value: repos},
	}
	object = append(object, axi.Field{Key: "capabilities", Value: projectCapabilities(detected.Kind)})
	if detected.Hint != "" {
		object = append(object, axi.Field{Key: "hint", Value: detected.Hint})
	}
	return object
}

func savedOriginHost(host string) string {
	if host == "" {
		return noOriginHost
	}
	return host
}

// registerDetected saves a detected Project.
func registerDetected(ctx context.Context, db *store.DB, detected detectedProject) (store.Project, error) {
	var (
		project store.Project
		err     error
	)
	switch detected.Kind {
	case store.ProjectKindDirectory:
		project, err = db.CreateDirectoryProject(ctx, detected.Name, detected.Root)
	case store.ProjectKindWorkspace:
		project, err = db.CreateWorkspaceProject(ctx, detected.Name, detected.Root, storedWorkspaceMembers(detected.Repos))
	default:
		project, err = db.CreateProject(ctx, detected.Name, detected.Root, detected.DefaultBranch)
	}
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE constraint failed: projects.name") {
			return store.Project{}, cli.Fail("usage", fmt.Sprintf("Project name %q is already in use", detected.Name), "Retry with `--name <different-name>`")
		}
		return store.Project{}, err
	}
	return project, nil
}

// confirmFunc asks the User one yes/no question in the terminal. interactive is
// false when there is no terminal to ask in.
type confirmFunc func(out io.Writer, question string) (yes bool, interactive bool, err error)

func terminalConfirm(out io.Writer, question string) (bool, bool, error) {
	if !isatty.IsTerminal(os.Stdin.Fd()) {
		return false, false, nil
	}
	fmt.Fprint(out, question+" [Y/n] ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return false, true, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "" || answer == "y" || answer == "yes", true, nil
}

// confirmRegistration prints the detection and asks once before it is saved.
func (s *Service) confirmRegistration(ctx *axi.Context, detected detectedProject, cfg config.Config, assumeYes bool, retry string) error {
	if err := ctx.PrintWithoutHelp(detectionObject(detected, cfg)); err != nil {
		return err
	}
	if assumeYes {
		return nil
	}
	confirm := s.confirm
	if confirm == nil {
		confirm = terminalConfirm
	}
	question := fmt.Sprintf("Register %s as a %s Project?", detected.Root, detected.Kind)
	yes, interactive, err := confirm(ctx.ErrOut, question)
	if err != nil {
		return err
	}
	if !interactive {
		return cli.Fail("usage", "registering a new Project needs the User's confirmation", "Run `"+retry+" --yes` to register what was detected")
	}
	if !yes {
		return cli.Fail("usage", "the User declined to register this folder", "Run `posse up` in the folder you want to manage")
	}
	return nil
}
