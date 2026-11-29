package app

import (
	"fmt"

	"github.com/thanhbinh1905/posse/internal/store"
)

type reclaimerItem struct {
	Kind            string
	Owner           string
	Key             string
	Path            string
	ByteSize        int64
	SafetyPredicate string
}

func reclaimerPlan(items []pruneItem, project store.Project) []map[string]any {
	plan := make([]map[string]any, 0, len(items))
	for _, item := range items {
		owner := "project:" + project.Name
		if item.taskID != 0 || item.seq != 0 {
			owner = fmt.Sprintf("t%d", item.seq)
		} else if item.sandbox.ID != 0 {
			owner = fmt.Sprintf("sandbox-%d", item.sandbox.Number)
		}
		typed := reclaimerItem{Kind: item.kind, Owner: owner, Key: item.label, Path: item.path, ByteSize: item.bytes, SafetyPredicate: pruneSafetyPredicate(item.kind)}
		plan = append(plan, map[string]any{
			"kind": typed.Kind, "owner": typed.Owner, "item": typed.Key, "path": typed.Path,
			"size_bytes": typed.ByteSize, "safety_predicate": typed.SafetyPredicate,
			"state": item.state, "reason": item.reason, "applied": false,
		})
	}
	return plan
}

func pruneSafetyPredicate(kind string) string {
	switch kind {
	case "scratch":
		return "Task is terminal, has no active intent or held Sandbox, and owns this validated scratch path"
	case "sandbox":
		return "Sandbox is idle or safely quarantined and remains eligible under the prune lease"
	case "branch":
		return "Task is terminal, no Sandbox or intent is active, and ref tip is unchanged and not checked out"
	case "artifact", "artifacts":
		return "Task artifact is past retention and no live Git registration depends on the path"
	case "worktree", "worktree-registration":
		return "Git worktree registration is Posse-owned and remains stale under the prune lease"
	case "remote-branch":
		return "Remote branch remains at the recorded merged PR head"
	default:
		return "Resource remains Posse-owned and eligible under its apply-time lease check"
	}
}
