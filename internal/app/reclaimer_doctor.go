package app

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) doctorReclaimerPlan(ctx context.Context) ([]map[string]any, error) {
	db, home, err := s.openDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx, db)
	if err != nil {
		return nil, nil
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return nil, err
	}
	sandboxes, err := db.Sandboxes(ctx, project.ID)
	if err != nil {
		return nil, err
	}
	tasks, err := db.Tasks(ctx, project.ID, true)
	if err != nil {
		return nil, err
	}
	clean := sandboxWorktreeClean
	if project.IsWorkspace() {
		clean = workspaceSandboxClean
	}
	items := []pruneItem{}
	prunableSandboxPaths := map[string]bool{}
	managed := make([]store.Sandbox, 0, len(sandboxes))
	for _, sandbox := range sandboxes {
		if safeManagedSandboxPath(home, project.Name, sandbox.Path) {
			managed = append(managed, sandbox)
		}
	}
	for _, sandbox := range pruneCandidates(ctx, managed, cfg.Pool.KeepIdle, clean) {
		prunableSandboxPaths[filepath.Clean(sandbox.Path)] = true
		size, err := pathBytes(sandbox.Path)
		if err != nil {
			return nil, err
		}
		reason := "idle Sandbox beyond keep_idle"
		if sandbox.State == "broken" {
			reason = "quarantined Sandbox is safe to remove"
		}
		items = append(items, pruneItem{kind: "sandbox", label: fmt.Sprintf("sandbox-%d", sandbox.Number), path: sandbox.Path, state: sandbox.State, reason: reason, bytes: size, sandbox: sandbox})
	}
	scratch, err := taskScratchPruneItems(ctx, db, home, project)
	if err != nil {
		return nil, err
	}
	items = append(items, scratch...)
	artifacts, err := expiredTaskArtifactItems(home, project, tasks, duration(cfg.Retention.TaskArtifacts), time.Now())
	if err != nil {
		return nil, err
	}
	items = append(items, artifacts...)
	branches, err := mergedOrDiscardedBranchItems(ctx, db, home, project, tasks)
	if err != nil {
		return nil, err
	}
	items = append(items, branches...)
	remote, err := mergedRemoteBranchItems(ctx, db, project, cfg, tasks)
	if err != nil {
		return nil, err
	}
	items = append(items, remote...)
	registrations, err := staleOwnedWorktreeItems(ctx, db, project, home, sandboxes)
	if err != nil {
		return nil, err
	}
	for _, registration := range registrations {
		if !prunableSandboxPaths[filepath.Clean(registration.path)] && !prunableSandboxPaths[filepath.Clean(registration.sandboxPath)] {
			items = append(items, registration)
		}
	}
	return reclaimerPlan(items, project), nil
}
