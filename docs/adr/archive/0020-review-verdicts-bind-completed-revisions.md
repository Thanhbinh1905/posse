# Review verdicts bind completed revisions

## Context

A Review Task read a moving Change branch and its Report was prose, so nothing recorded which revision the review covered or whether it passed.

## Decision

Review remains one of three Task types: `change`, `research`, and `review`. The Lead starts a Review explicitly with a Brief containing `review_of`; Posse never starts one automatically.

A Change Review targets a completed Change Task. Posse pins the branch tip of each repository or changed Workspace Member in `review_targets`. The Reviewer reports `--verdict pass|changes_requested|inconclusive` with its done Signal. Posse records the target, Report digest, and Reviewer's Launch Identity Record in the Signal transaction. A verdict is current only while its targets equal the Change branch tips. The Reviewer starts a fresh session and may use the author's Profile and model.

The newest decisive verdict requesting changes blocks Merge until a later Review passes. This applies to every delivery mode: `greenhouse`, `pr`, and `local`. An inconclusive verdict does not clear the block. Review does not grant merge authority.

For remote delivery, Merge pins the forge head to `gated_sha` and requires a green observation at that commit. Greenhouse runs through the Worker, not through Review Tasks; see [spec section 25](../spec.md#25-delivery).

## Consequences

- A moved Change has no current pass; an old verdict is never rebound.
- Verdicts and targets survive snapshot rebuilds.
- Posse records launch configuration, not proof of the runtime model.
- Report Reviews bind a Report manifest digest instead of a Git revision; see [spec section 13](../spec.md#13-brief-and-worker-protocol).

## Alternatives

- Pin a branch name: rejected because the branch moves.
- Let the Reviewer supply the SHA: rejected because it could select an unrelated revision.
- Store a stale flag: rejected because comparing targets on read derives the answer.
