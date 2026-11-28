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
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

type reportAttachmentRepository struct {
	path     string
	relative string
	baseRef  string
}

type reportAttachmentSource struct {
	root string
	name string
}

type workspaceRootBaseline struct {
	Version int                                 `json:"version"`
	Files   map[string]workspaceRootFingerprint `json:"files"`
	Members map[string]string                   `json:"members,omitempty"`
}

type workspaceRootFingerprint struct {
	Mode          uint32 `json:"mode"`
	SHA256        string `json:"sha256,omitempty"`
	SymlinkTarget string `json:"symlink_target,omitempty"`
}

const (
	workspaceRootBaselineVersion = 1
	savedWorkManifestName        = "saved-work.json"
)

func workspaceRootBaselinePath(home string, project store.Project, task store.Task) string {
	return filepath.Join(home, "projects", project.Name, ".workspace-root-baselines", taskIDString(task.Seq)+".json")
}

func writeWorkspaceRootBaseline(ctx context.Context, home string, project store.Project, task store.Task, sandboxRoot string, targets []taskMember, rootContext string) error {
	members, err := workspaceMemberPaths(targets)
	if err != nil {
		return err
	}
	files, err := workspaceRootFileStatesMode(sandboxRoot, members, rootContext != "legacy")
	if err != nil {
		return err
	}
	memberRefs, err := workspaceMemberBaselineRefs(ctx, sandboxRoot, targets)
	if err != nil {
		return err
	}
	data, err := json.Marshal(workspaceRootBaseline{Version: workspaceRootBaselineVersion, Files: files, Members: memberRefs})
	if err != nil {
		return err
	}
	return writeFile(workspaceRootBaselinePath(home, project, task), data)
}

func workspaceMemberBaselineRefs(ctx context.Context, sandboxRoot string, targets []taskMember) (map[string]string, error) {
	refs := make(map[string]string, len(targets))
	for _, target := range targets {
		worktree := filepath.Join(sandboxRoot, target.Path)
		_, err := os.Stat(filepath.Join(worktree, ".git"))
		if os.IsNotExist(err) {
			refs[target.Path] = ""
			continue
		}
		if err != nil {
			return nil, err
		}
		ref, err := gitOutput(ctx, worktree, "rev-parse", "--verify", "HEAD")
		if err != nil {
			return nil, fmt.Errorf("capture workspace Member acquisition baseline for %s: %w", target.Name, err)
		}
		if !validGitObjectID(ref) {
			return nil, fmt.Errorf("capture workspace Member acquisition baseline for %s: invalid commit ID %q", target.Name, ref)
		}
		refs[target.Path] = ref
	}
	return refs, nil
}

func readWorkspaceRootBaseline(home string, project store.Project, task store.Task) (workspaceRootBaseline, error) {
	data, err := os.ReadFile(workspaceRootBaselinePath(home, project, task))
	if err != nil {
		return workspaceRootBaseline{}, fmt.Errorf("read workspace root acquisition baseline: %w", err)
	}
	var baseline workspaceRootBaseline
	if err := json.Unmarshal(data, &baseline); err != nil {
		return workspaceRootBaseline{}, fmt.Errorf("decode workspace root acquisition baseline: %w", err)
	}
	if baseline.Version != workspaceRootBaselineVersion || baseline.Files == nil {
		return workspaceRootBaseline{}, fmt.Errorf("unsupported or incomplete workspace root acquisition baseline")
	}
	for path := range baseline.Files {
		if !safeWorkspaceRootPath(path) || isGitMetadataPath(path) || isWorkspaceControlPath(path) {
			return workspaceRootBaseline{}, fmt.Errorf("unsafe path %q in workspace root acquisition baseline", path)
		}
	}
	for path, ref := range baseline.Members {
		if !safeWorkspaceRootPath(path) || isGitMetadataPath(path) || isWorkspaceControlPath(path) {
			return workspaceRootBaseline{}, fmt.Errorf("unsafe Member path %q in workspace root acquisition baseline", path)
		}
		if ref != "" && !validGitObjectID(ref) {
			return workspaceRootBaseline{}, fmt.Errorf("invalid Member commit ID %q in workspace root acquisition baseline", ref)
		}
	}
	return baseline, nil
}

func revisionIsCommit(ctx context.Context, root, revision string) (bool, error) {
	_, err := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", revision+"^{commit}")
	if err == nil {
		return true, nil
	}
	if gitRefMissing(err) {
		return false, nil
	}
	return false, err
}

func validGitObjectID(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func workspaceMemberPaths(targets []taskMember) (map[string]bool, error) {
	members := make(map[string]bool, len(targets))
	for _, target := range targets {
		if !safeWorkspaceRootPath(target.Path) {
			return nil, fmt.Errorf("unsafe workspace Member path %q", target.Path)
		}
		members[target.Path] = true
	}
	return members, nil
}

// reportAttachmentGitArgs lists changes without treating an absent base ref as
// an empty pathspec. The head diff includes staged and unstaged changes.
func reportAttachmentGitArgs(baseRef, head string, mergeBase bool) [][]string {
	args := make([][]string, 0, 3)
	if baseRef != "" {
		diffArgs := []string{"diff", "--name-only", "-z"}
		if mergeBase {
			diffArgs = append(diffArgs, "--merge-base")
		}
		args = append(args, append(diffArgs, baseRef, head))
	}
	return append(args,
		[]string{"diff", "--name-only", "-z", head},
		[]string{"ls-files", "--others", "--exclude-standard", "-z"},
	)
}

// preserveReportAttachments saves the Worker's non-ignored, unmerged files at
// their worktree-relative paths next to report.md before the Sandbox is reset.
func preserveReportAttachments(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) error {
	return preserveReportAttachmentsWithOptions(ctx, db, home, project, task, false)
}

// preserveBrokenSandboxAttachments also captures ignored files and records
// tracked deletions before pristine repair removes them from the Sandbox.
func preserveBrokenSandboxAttachments(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) error {
	return preserveReportAttachmentsWithOptions(ctx, db, home, project, task, true)
}

// A retry may encounter the same saved files but never removes or replaces them.
func preserveReportAttachmentsWithOptions(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, preserveIgnored bool) error {
	if task.WorktreePath == "" {
		return nil
	}
	repositories := []reportAttachmentRepository{{path: task.WorktreePath, baseRef: task.BaseRef}}
	workspaceMembers := map[string]bool{}
	workspaceBaseline := workspaceRootBaseline{}
	if project.IsWorkspace() {
		targets, err := workspaceSandboxTargets(ctx, db, project)
		if err != nil {
			return err
		}
		workspaceMembers, err = workspaceMemberPaths(targets)
		if err != nil {
			return err
		}
		workspaceBaseline, err = readWorkspaceRootBaseline(home, project, task)
		if err != nil {
			return err
		}
		taskRepos, err := db.TaskRepos(ctx, task.ID)
		if err != nil {
			return err
		}
		baseRefs := make(map[string]string, len(taskRepos))
		for _, repo := range taskRepos {
			baseRefs[repo.Repo] = repo.BaseRef
		}
		repositories = repositories[:0]
		for _, target := range targets {
			path := filepath.Join(task.WorktreePath, target.Path)
			if _, err := os.Stat(filepath.Join(path, ".git")); os.IsNotExist(err) {
				continue
			} else if err != nil {
				return err
			}
			baseRef, selected := baseRefs[target.Name]
			if !selected {
				var found bool
				baseRef, found = workspaceBaseline.Members[target.Path]
				if !found || baseRef == "" {
					return fmt.Errorf("workspace Member %s acquisition baseline is missing", target.Name)
				}
			}
			repositories = append(repositories, reportAttachmentRepository{path: path, relative: target.Path, baseRef: baseRef})
		}
	}

	paths := map[string]reportAttachmentSource{}
	ignoredFiles := []string{}
	deletedFiles := []string{}
	for _, repository := range repositories {
		head, err := revisionOrEmptyTree(ctx, repository.path, "HEAD")
		if err != nil {
			return fmt.Errorf("list Report attachments in %s: %w", repository.path, err)
		}
		baseRef := repository.baseRef
		if baseRef != "" {
			if baseRef, err = revisionOrEmptyTree(ctx, repository.path, baseRef); err != nil {
				return fmt.Errorf("list Report attachments in %s: %w", repository.path, err)
			}
		}
		mergeBase := false
		if baseRef != "" {
			baseIsCommit, err := revisionIsCommit(ctx, repository.path, baseRef)
			if err != nil {
				return fmt.Errorf("resolve Report attachment base in %s: %w", repository.path, err)
			}
			headIsCommit, err := revisionIsCommit(ctx, repository.path, head)
			if err != nil {
				return fmt.Errorf("resolve Report attachment HEAD in %s: %w", repository.path, err)
			}
			mergeBase = baseIsCommit && headIsCommit
		}
		attachmentArgs := reportAttachmentGitArgs(baseRef, head, mergeBase)
		if preserveIgnored {
			attachmentArgs = append(attachmentArgs, []string{"ls-files", "--others", "--ignored", "--exclude-standard", "-z"})
		}
		for _, args := range attachmentArgs {
			output, err := gitOutputRaw(ctx, repository.path, args...)
			if err != nil {
				return fmt.Errorf("list Report attachments in %s: %w", repository.path, err)
			}
			ignoredListing := len(args) > 2 && args[0] == "ls-files" && slices.Contains(args, "--ignored")
			for _, name := range nulPaths(output) {
				if repository.relative == "" && name == reportBundleManifestName {
					return fmt.Errorf("%s is reserved for the Posse Report bundle", reportBundleManifestName)
				}
				if preserveIgnored && repository.relative == "" && name == savedWorkManifestName {
					return fmt.Errorf("%s is reserved for Posse's repair manifest", savedWorkManifestName)
				}
				if err := validateReportAttachmentPath(name); err != nil {
					return err
				}
				relative := name
				if repository.relative != "" {
					relative = filepath.Join(repository.relative, name)
				}
				paths[relative] = reportAttachmentSource{root: repository.path, name: name}
				if ignoredListing {
					ignoredFiles = append(ignoredFiles, relative)
				}
			}
		}
		if preserveIgnored {
			for _, args := range reportDeletedGitArgs(baseRef, mergeBase) {
				output, err := gitOutputRaw(ctx, repository.path, args...)
				if err != nil {
					return fmt.Errorf("list tracked deletions in %s: %w", repository.path, err)
				}
				for _, name := range nulPaths(output) {
					if err := validateReportAttachmentPath(name); err != nil {
						return err
					}
					relative := name
					if repository.relative != "" {
						relative = filepath.Join(repository.relative, name)
					}
					deletedFiles = append(deletedFiles, relative)
				}
			}
		}
	}
	if project.IsWorkspace() {
		rootAttachments, err := workspaceRootReportAttachments(ctx, task.WorktreePath, workspaceMembers, workspaceBaseline)
		if err != nil {
			return err
		}
		for name, source := range rootAttachments {
			paths[name] = source
		}
	}

	names := make([]string, 0, len(paths))
	for path := range paths {
		names = append(names, path)
	}
	sort.Strings(names)
	destination := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
	for _, name := range names {
		sourcePath := paths[name]
		root, err := filepath.EvalSymlinks(sourcePath.root)
		if err != nil {
			return err
		}
		source := filepath.Join(root, sourcePath.name)
		resolved, err := filepath.EvalSymlinks(source)
		if os.IsNotExist(err) {
			continue
		} // A deleted file has no bytes to preserve.
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, resolved)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
			return fmt.Errorf("report attachment %q escapes its source tree", name)
		}
		info, err := os.Stat(source)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("report attachment %q is not a regular file", name)
		}
		contents, err := os.ReadFile(source)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, name)
		if err := safeAttachmentDestination(destination, target); err != nil {
			return err
		}
		if _, err := os.Lstat(target); err == nil { // Never replace an earlier saved artifact with a different file.
			existing, err := os.ReadFile(target)
			if err != nil {
				return err
			}
			if string(existing) != string(contents) {
				return fmt.Errorf("report attachment %q conflicts with an existing saved file", name)
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if err := writeFile(target, contents); err != nil {
			return err
		}
	}
	if preserveIgnored {
		if err := writeSavedWorkManifest(destination, ignoredFiles, deletedFiles); err != nil {
			return err
		}
	}
	return nil
}

func validateReportAttachmentPath(name string) error {
	if name == "" || filepath.IsAbs(name) || name == ".git" || strings.HasPrefix(name, ".git"+string(os.PathSeparator)) || filepath.Clean(name) != name || name == ".." || strings.HasPrefix(name, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("unsafe Report attachment path %q", name)
	}
	return nil
}

func reportDeletedGitArgs(baseRef string, mergeBase bool) [][]string {
	args := make([][]string, 0, 2)
	if baseRef != "" {
		diffArgs := []string{"diff", "--diff-filter=D", "--name-only", "-z"}
		if mergeBase {
			diffArgs = append(diffArgs, "--merge-base")
		}
		args = append(args, append(diffArgs, baseRef, "HEAD"))
	}
	return append(args, []string{"diff", "--diff-filter=D", "--name-only", "-z", "HEAD"})
}

func writeSavedWorkManifest(destination string, ignoredFiles, deletedFiles []string) error {
	manifest := struct {
		Version      int      `json:"version"`
		IgnoredFiles []string `json:"ignored_files,omitempty"`
		DeletedFiles []string `json:"deleted_files,omitempty"`
	}{Version: 1}
	manifestPath := filepath.Join(destination, savedWorkManifestName)
	if err := safeAttachmentDestination(destination, manifestPath); err != nil {
		return err
	}
	info, err := os.Lstat(manifestPath)
	if err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("saved-work manifest path is not a regular file")
		}
		data, err := os.ReadFile(manifestPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return fmt.Errorf("decode existing saved-work manifest: %w", err)
		}
		if manifest.Version != 1 {
			return fmt.Errorf("unsupported saved-work manifest version %d", manifest.Version)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	manifest.IgnoredFiles = append(manifest.IgnoredFiles, ignoredFiles...)
	manifest.DeletedFiles = append(manifest.DeletedFiles, deletedFiles...)
	manifest.IgnoredFiles = sortedUniqueStrings(manifest.IgnoredFiles)
	manifest.DeletedFiles = sortedUniqueStrings(manifest.DeletedFiles)
	data, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(manifestPath, data)
}

func sortedUniqueStrings(values []string) []string {
	sort.Strings(values)
	result := values[:0]
	for _, value := range values {
		if len(result) == 0 || result[len(result)-1] != value {
			result = append(result, value)
		}
	}
	return result
}

// workspaceRootReportAttachments finds new or changed files in a workspace
// Sandbox relative to the copy captured before the Worker started. Files inside
// nested repositories come from Git's tracked and non-ignored file listing.
func workspaceRootReportAttachments(ctx context.Context, sandboxRoot string, members map[string]bool, baseline workspaceRootBaseline) (map[string]reportAttachmentSource, error) {
	if err := validateWorkspaceSandboxRoot(sandboxRoot); err != nil {
		return nil, err
	}
	sandboxRoot, err := filepath.EvalSymlinks(sandboxRoot)
	if err != nil {
		return nil, err
	}
	var rootFiles []string
	var repositories []reportAttachmentRepository
	err = filepath.WalkDir(sandboxRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(sandboxRoot, path)
		if err != nil || relative == "." {
			return err
		}
		if entry.IsDir() {
			if members[relative] || entry.Name() == ".git" {
				return filepath.SkipDir
			}
			if _, err := os.Lstat(filepath.Join(path, ".git")); err == nil {
				repositories = append(repositories, reportAttachmentRepository{path: path, relative: relative})
			} else if !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		if isGitMetadataPath(relative) || isWorkspaceControlPath(relative) {
			return nil
		}
		if !safeWorkspaceRootPath(relative) {
			return fmt.Errorf("unsafe workspace-root Report attachment path %q", relative)
		}
		rootFiles = append(rootFiles, relative)
		return nil
	})
	if err != nil {
		return nil, err
	}

	attachments := map[string]reportAttachmentSource{}
	nestedRepositories := make(map[string]struct{}, len(repositories))
	for _, repository := range repositories {
		nestedRepositories[repository.relative] = struct{}{}
	}
	addIfChanged := func(relative, root, name string) error {
		if !safeWorkspaceRootPath(relative) || isGitMetadataPath(relative) || isWorkspaceControlPath(relative) || relative == reportBundleManifestName {
			return fmt.Errorf("unsafe workspace-root Report attachment path %q", relative)
		}
		current, err := fingerprintWorkspaceRootFile(filepath.Join(root, name))
		if err != nil {
			return err
		}
		previous, found := baseline.Files[relative]
		if !found || current != previous {
			attachments[relative] = reportAttachmentSource{root: root, name: name}
		}
		return nil
	}
	for _, relative := range rootFiles {
		insideRepository := false
		for _, repository := range repositories {
			if workspaceRelativePathWithin(repository.relative, relative) {
				insideRepository = true
				break
			}
		}
		if insideRepository {
			continue
		}
		if err := addIfChanged(relative, sandboxRoot, relative); err != nil {
			return nil, err
		}
	}
	for _, repository := range repositories {
		output, err := gitOutputRaw(ctx, repository.path, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
		if err != nil {
			return nil, fmt.Errorf("list workspace-root Report attachments in %s: %w", repository.path, err)
		}
		for _, listedName := range nulPaths(output) {
			name := listedName
			directoryEntry := strings.HasSuffix(name, "/")
			if directoryEntry {
				name = strings.TrimSuffix(name, "/")
			}
			if !safeWorkspaceRootPath(name) || isGitMetadataPath(name) {
				return nil, fmt.Errorf("unsafe nested Git Report attachment path %q", listedName)
			}
			source := filepath.Join(repository.path, name)
			info, err := os.Lstat(source)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			relative := filepath.Join(repository.relative, name)
			if info.IsDir() {
				if _, found := nestedRepositories[relative]; !found {
					return nil, fmt.Errorf("unexpected nested Git directory entry %q", listedName)
				}
				continue
			}
			if directoryEntry {
				return nil, fmt.Errorf("nested Git directory entry %q is not a directory", listedName)
			}
			if err := addIfChanged(relative, repository.path, name); err != nil {
				return nil, err
			}
		}
	}
	return attachments, nil
}

func workspaceRootFileStates(root string, members map[string]bool) (map[string]workspaceRootFingerprint, error) {
	return workspaceRootFileStatesMode(root, members, false)
}

func workspaceRootFileStatesMode(root string, members map[string]bool, includeControlFiles bool) (map[string]workspaceRootFingerprint, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	files := map[string]workspaceRootFingerprint{}
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == "." {
			return err
		}
		if entry.IsDir() {
			if members[relative] {
				return filepath.SkipDir
			}
			if entry.Name() == ".git" {
				if includeControlFiles {
					fingerprint, err := fingerprintWorkspaceRootFile(path)
					if err != nil {
						return err
					}
					files[relative] = fingerprint
				}
				return filepath.SkipDir
			}
			if includeControlFiles {
				fingerprint, err := fingerprintWorkspaceRootFile(path)
				if err != nil {
					return err
				}
				files[relative] = fingerprint
			}
			return nil
		}
		if isGitMetadataPath(relative) || !includeControlFiles && isWorkspaceControlPath(relative) {
			return nil
		}
		if !safeWorkspaceRootPath(relative) {
			return fmt.Errorf("unsafe workspace-root baseline path %q", relative)
		}
		fingerprint, err := fingerprintWorkspaceRootFile(path)
		if err != nil {
			return err
		}
		files[relative] = fingerprint
		return nil
	})
	return files, err
}

func validateWorkspaceRootContext(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, rootContext string) error {
	if err := validateWorkspaceSandboxRoot(task.WorktreePath); err != nil {
		return err
	}
	if rootContext == "legacy" || rootContext == "" {
		return nil
	}
	baseline, err := readWorkspaceRootBaseline(home, project, task)
	if err != nil {
		return err
	}
	targets, err := workspaceSandboxTargets(ctx, db, project)
	if err != nil {
		return err
	}
	members, err := workspaceMemberPaths(targets)
	if err != nil {
		return err
	}
	actual, err := workspaceRootFileStatesMode(task.WorktreePath, members, true)
	if err != nil {
		return err
	}
	if !maps.Equal(actual, baseline.Files) {
		return fmt.Errorf("shared workspace-root files changed; this Task's root context is read-only")
	}
	if rootContext == "read-only" {
		return verifyWorkspaceRootReadOnly(task.WorktreePath, members)
	}
	return nil
}

func verifyWorkspaceRootReadOnly(root string, members map[string]bool) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == "." {
			return err
		}
		if entry.IsDir() && (members[relative] || entry.Name() == ".git") {
			return filepath.SkipDir
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("read-only workspace root context contains symlink %s", relative)
		}
		if entry.IsDir() || entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o222 != 0 {
				return fmt.Errorf("read-only workspace root context permissions changed: %s", relative)
			}
		}
		return nil
	})
}

func fingerprintWorkspaceRootFile(path string) (workspaceRootFingerprint, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return workspaceRootFingerprint{}, err
	}
	fingerprint := workspaceRootFingerprint{Mode: uint32(info.Mode() & (fs.ModeType | 0o777))}
	if info.Mode().IsRegular() {
		file, err := os.Open(path)
		if err != nil {
			return workspaceRootFingerprint{}, err
		}
		hash := sha256.New()
		_, copyErr := io.Copy(hash, file)
		closeErr := file.Close()
		if copyErr != nil {
			return workspaceRootFingerprint{}, copyErr
		}
		if closeErr != nil {
			return workspaceRootFingerprint{}, closeErr
		}
		fingerprint.SHA256 = hex.EncodeToString(hash.Sum(nil))
	} else if info.Mode()&os.ModeSymlink != 0 {
		fingerprint.SymlinkTarget, err = os.Readlink(path)
		if err != nil {
			return workspaceRootFingerprint{}, err
		}
	}
	return fingerprint, nil
}

func safeWorkspaceRootPath(path string) bool {
	return path != "" && path != "." && path != ".." && !filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.HasPrefix(path, ".."+string(os.PathSeparator))
}

func isGitMetadataPath(path string) bool {
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		if component == ".git" {
			return true
		}
	}
	return false
}

func isWorkspaceControlPath(path string) bool {
	return oneOfString(path, "report.md", "brief.md", "launch.md", "relaunch.md", "findings.toon")
}

func workspaceRelativePathWithin(root, path string) bool {
	relative, err := filepath.Rel(root, path)
	return err == nil && relative != ".." && !filepath.IsAbs(relative) && !strings.HasPrefix(relative, ".."+string(os.PathSeparator))
}

func safeAttachmentDestination(root, path string) error {
	for parent := filepath.Dir(path); parent != root && parent != filepath.Dir(root); parent = filepath.Dir(parent) {
		info, err := os.Lstat(parent)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("report attachment directory %q is not a directory", parent)
		}
	}
	return nil
}

const explicitAttachmentMaxBytes = 10 << 20

// saveExplicitAttachment includes ignored evidence named by a Worker on its done Signal.
func saveExplicitAttachment(task store.Task, home string, project store.Project, supplied string) error {
	return saveExplicitAttachments(task, home, project, []string{supplied})
}

func saveExplicitAttachments(task store.Task, home string, project store.Project, supplied []string) error {
	worktree, err := filepath.Abs(task.WorktreePath)
	if err != nil {
		return err
	}
	scratch, err := validatedTaskScratchRoot(home, project, task)
	if err != nil {
		return fmt.Errorf("invalid Task scratch directory: %w", err)
	}
	destination := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
	type attachmentCopy struct {
		target   string
		contents []byte
	}
	var copies []attachmentCopy
	var totalBytes int64
	targets := map[string]bool{}
	for _, suppliedPath := range supplied {
		path, err := filepath.Abs(suppliedPath)
		if err != nil {
			return err
		}
		root, prefix := "", ""
		for _, candidate := range []struct{ path, prefix string }{{worktree, ""}, {scratch, "scratch"}} {
			if workspaceRelativePathWithin(candidate.path, path) {
				root, prefix = candidate.path, candidate.prefix
				break
			}
		}
		if root == "" {
			return fmt.Errorf("attachment must stay inside the Worker's worktree (Sandbox) or this Task's scratch directory")
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == "." || isGitMetadataPath(relative) {
			return fmt.Errorf("invalid attachment %q", suppliedPath)
		}
		err = filepath.WalkDir(path, func(source string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			name, err := filepath.Rel(path, source)
			if err != nil {
				return err
			}
			attachmentPath := filepath.Join(relative, name)
			if isGitMetadataPath(attachmentPath) {
				return fmt.Errorf("attachment %q contains reserved Git metadata", source)
			}
			if attachmentPath == "report.md" || attachmentPath == "brief.md" || attachmentPath == "launch.md" || attachmentPath == "relaunch.md" || attachmentPath == "findings.toon" || attachmentPath == reportBundleManifestName {
				return fmt.Errorf("invalid attachment %q", source)
			}
			name = filepath.Join(prefix, attachmentPath)
			resolvedSource, err := filepath.EvalSymlinks(source)
			if err != nil || !workspaceRelativePathWithin(root, resolvedSource) {
				return fmt.Errorf("attachment must stay inside the Worker's worktree (Sandbox) or this Task's scratch directory")
			}
			info, err := os.Stat(resolvedSource)
			if err != nil || !info.Mode().IsRegular() {
				return fmt.Errorf("attachment %q is not a regular file", source)
			}
			if info.Size() > explicitAttachmentMaxBytes-totalBytes {
				return fmt.Errorf("attachments exceed the %d-byte size limit", explicitAttachmentMaxBytes)
			}
			totalBytes += info.Size()
			target := filepath.Join(destination, name)
			if err := safeAttachmentDestination(destination, target); err != nil {
				return err
			}
			if targets[target] {
				return fmt.Errorf("attachment %q conflicts with another supplied attachment", name)
			}
			if _, err := os.Lstat(target); err == nil {
				return fmt.Errorf("attachment %q conflicts with an existing saved file", name)
			} else if !os.IsNotExist(err) {
				return err
			}
			contents, err := os.ReadFile(resolvedSource)
			if err != nil {
				return err
			}
			copies = append(copies, attachmentCopy{target: target, contents: contents})
			targets[target] = true
			return nil
		})
		if err != nil {
			return err
		}
	}
	var written []string
	for _, copy := range copies {
		if err := writeFile(copy.target, copy.contents); err != nil {
			for _, path := range written {
				if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
					err = errors.Join(err, removeErr)
				}
			}
			return err
		}
		written = append(written, copy.target)
	}
	return nil
}

func reportAttachments(home string, project store.Project, task store.Task) ([]string, error) {
	root := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if relative != "brief.md" && relative != "launch.md" && relative != "relaunch.md" && relative != "report.md" && relative != "findings.toon" && relative != "task.toml" && relative != reportBundleManifestName {
			paths = append(paths, filepath.ToSlash(relative))
		}
		return nil
	})
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	return paths, err
}
