package app

import (
	"bytes"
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

const explicitAttachmentMaxBytes = 32 << 20

// A confined Worker may write only scratch/ in the Task directory, so worktree
// attachments are stored beneath it and listed without this prefix.
const worktreeAttachmentDir = "scratch/.worktree/"

func saveExplicitAttachments(task store.Task, home string, project store.Project, supplied []string) (undo func() error, err error) {
	worktree, err := filepath.EvalSymlinks(task.WorktreePath)
	if err != nil {
		return nil, err
	}
	scratch, err := validatedTaskScratchRoot(home, project, task)
	if err != nil {
		return nil, fmt.Errorf("invalid Task scratch directory: %w", err)
	}
	destination := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq))
	type attachmentCopy struct {
		target             string
		contents, previous []byte
	}
	var copies []attachmentCopy
	var totalBytes int64
	targets := map[string]bool{}
	for _, suppliedPath := range supplied {
		path, err := filepath.Abs(suppliedPath)
		if err != nil {
			return nil, err
		}
		if parent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			path = filepath.Join(parent, filepath.Base(path))
		}
		root, prefix := worktree, ""
		if !workspaceRelativePathWithin(root, path) {
			root, prefix = scratch, "scratch"
		}
		if !workspaceRelativePathWithin(root, path) {
			return nil, fmt.Errorf("attachment must stay inside the Worker's worktree (Sandbox) or this Task's scratch directory")
		}
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == "." || isGitMetadataPath(relative) {
			return nil, fmt.Errorf("invalid attachment %q", suppliedPath)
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
			if isWorkspaceControlPath(attachmentPath) || attachmentPath == reportBundleManifestName || prefix == "" && taskMetadataPath(attachmentPath) ||
				strings.HasPrefix(filepath.ToSlash(filepath.Join(prefix, attachmentPath)), worktreeAttachmentDir) {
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
			// An earlier release saved worktree attachments at their own name; keep replacing those there.
			if _, err := os.Lstat(target); os.IsNotExist(err) && !strings.HasPrefix(filepath.ToSlash(name), "scratch/") {
				target = filepath.Join(destination, worktreeAttachmentDir, name)
			}
			if err := safeAttachmentDestination(destination, target); err != nil {
				return err
			}
			if targets[target] {
				return fmt.Errorf("attachment %q conflicts with another supplied attachment", name)
			}
			contents, err := os.ReadFile(resolvedSource)
			if err != nil {
				return err
			}
			var previous []byte
			if saved, err := os.Lstat(target); err == nil {
				if !saved.Mode().IsRegular() {
					return fmt.Errorf("attachment %q conflicts with an existing saved file", name)
				}
				if previous, err = os.ReadFile(target); err != nil {
					return err
				}
				if bytes.Equal(previous, contents) {
					return nil
				}
			} else if !os.IsNotExist(err) {
				return err
			}
			copies = append(copies, attachmentCopy{target, contents, previous})
			targets[target] = true
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var written []attachmentCopy
	undo = func() (err error) {
		for _, copy := range written {
			if copy.previous == nil {
				err = errors.Join(err, os.Remove(copy.target))
			} else {
				err = errors.Join(err, writeFile(copy.target, copy.previous))
			}
		}
		return err
	}
	for _, copy := range copies {
		if err := writeFile(copy.target, copy.contents); err != nil {
			return nil, errors.Join(err, undo())
		}
		written = append(written, copy)
	}
	return undo, nil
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
		name, stored := strings.CutPrefix(filepath.ToSlash(relative), worktreeAttachmentDir)
		metadata := taskMetadataPath(name)
		if metadata && entry.IsDir() {
			return filepath.SkipDir
		}
		// The Worker writes there directly, so it must not stand in for the Report or its manifest.
		if metadata || entry.IsDir() || stored && (isWorkspaceControlPath(name) || name == reportBundleManifestName) {
			return nil
		}
		return visit(path, name)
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

// savedTaskFiles reads a closed Task's files from the store and an open Task's from its directory.
func savedTaskFiles(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) (map[string][]byte, error) {
	files, err := db.TaskFiles(ctx, task.ID)
	if err != nil || len(files) > 0 {
		return files, err
	}
	return archivedTaskFiles(filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq)))
}

func reportAttachments(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) ([]string, error) {
	files, err := savedTaskFiles(ctx, db, home, project, task)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		leadInstruction := task.Type == "change" && strings.HasPrefix(path, "instructions/")
		if path != "report.md" && path != reportBundleManifestName && !leadInstruction {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

func writeTaskFile(ctx *axi.Context, db *store.DB, home string, project store.Project, task store.Task, path string) error {
	files, err := savedTaskFiles(ctx.Context, db, home, project, task)
	if err != nil {
		return err
	}
	contents, ok := files[path]
	if !ok {
		return axi.Usage(fmt.Sprintf("saved file %q is not listed for %s", path, taskIDString(task.Seq)), "Listed files: "+strings.Join(slices.Sorted(maps.Keys(files)), ", "))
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
