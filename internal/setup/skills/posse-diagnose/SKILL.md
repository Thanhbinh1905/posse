---
name: posse-diagnose
description: "Turns a reported bug into a reproduced root cause and a proposed fix for the User to approve. Use when the User says something is broken, failing, flaky, slow, stuck or wrong, before you start investigating."
---

# posse diagnose

Lead and Worker skill. Run `posse status --context` to find your role.

## Lead

1. Check whether an unmerged Task owns the bug with `posse --full`; if so, steer its Worker with `posse send` and stop.
2. Restate the symptom in the User's words. When known evidence or a few reads show the cause, use them. Otherwise start a Research Task at once through the `posse-research` skill and tell the User. Its Brief asks the Worker to reproduce the symptom on the User's path. Label findings seen, inferred or guess, and treat any suggested cause as an unverified hypothesis. If the Worker cannot reproduce, ask the User for exact steps and versions.
3. Close with the root cause, repro and proposed fix. Run a fix only after the User approves, through `posse-build`.

## Worker

For a bug-fixing Change, reproduce the symptom on the User's path with one red command before editing product code. Use evidence (`path:line`, logs, or output) to find the root cause; treat causes named in the Brief as hypotheses. Then make the fix within the Brief without asking. Cite evidence and ruled-out hypotheses in the PR. Ask the Lead only when you cannot reproduce the bug, the evidence does not identify a cause, or the fix needs a choice outside the Brief. For other Changes, skip diagnosis.
