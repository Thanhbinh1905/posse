package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

func isGitMetadataPath(path string) bool {
	for _, component := range strings.Split(filepath.ToSlash(path), "/") {
		if component == ".git" {
			return true
		}
	}
	return false
}

func isWorkspaceControlPath(path string) bool {
	return oneOfString(path, "report.md", "brief.md", "admitted.md", "launch.md", "relaunch.md", "findings.toon")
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
			if isWorkspaceControlPath(attachmentPath) || attachmentPath == reportBundleManifestName || prefix == "" && taskMetadataPath(attachmentPath) {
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

func walkReportFiles(root string, visit func(path, relative string) error) error {
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		metadata := taskMetadataPath(relative)
		if metadata && entry.IsDir() {
			return filepath.SkipDir
		}
		if metadata || entry.IsDir() {
			return nil
		}
		return visit(path, filepath.ToSlash(relative))
	})
}

func taskMetadataPath(name string) bool {
	first, _, _ := strings.Cut(filepath.ToSlash(name), "/")
	return oneOfString(first, "harness-home", "events", "inputs", "agent-launch.sh", skillUseMarker, legacySkillHookMarker,
		"brief.md", "admitted.md", "launch.md", "relaunch.md", "findings.toon", "findings.json", "task.toml", "task.toml.lock")
}

func archivedTaskFiles(root string) (map[string][]byte, error) {
	files := map[string][]byte{}
	err := walkReportFiles(root, func(path, relative string) error {
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		files[relative] = contents
		return nil
	})
	if os.IsNotExist(err) {
		return files, nil
	}
	return files, err
}

func reportAttachments(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) ([]string, error) {
	files, err := db.TaskFiles(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		root := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
		files, err = archivedTaskFiles(root)
		if err != nil {
			return nil, err
		}
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		if path != "report.md" && path != reportBundleManifestName {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

func (s *Service) writeTaskFile(ctx *axi.Context, taskName, path string) error {
	db, home, _, err := s.openInspectionDB(ctx.Context)
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if !s.workerCaller(ctx.Context, home) {
		if err := s.requireLead(ctx.Context, db, project); err != nil {
			return err
		}
	}
	task, err := s.currentTask(ctx.Context, db, project, taskName)
	if err != nil {
		return err
	}
	files, err := db.TaskFiles(ctx.Context, task.ID)
	if err != nil {
		return err
	}
	contents, ok := files[path]
	if !ok {
		paths := slices.Sorted(maps.Keys(files))
		return cli.Fail("task_file_not_found", fmt.Sprintf("saved file %q is not listed for %s", path, taskIDString(task.Seq)), "Listed files: "+strings.Join(paths, ", "))
	}
	_, err = ctx.Out.Write(contents)
	return err
}

func briefSection(body, heading string) string {
	var section []string
	inside := false
	for _, line := range strings.Split(body, "\n") {
		if title, found := strings.CutPrefix(line, "## "); found {
			inside = strings.TrimSpace(title) == heading
			continue
		}
		if inside {
			section = append(section, line)
		}
	}
	return strings.TrimSpace(strings.Join(section, "\n"))
}
