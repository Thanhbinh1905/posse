---
name: posse-diagnose
description: "Turns a reported bug into a reproduced root cause and a proposed fix for the User to approve. Use when the User says something is broken, failing, flaky, slow, stuck or wrong, before you start investigating."
---

# posse diagnose

Lead and Worker skill. Run `posse status --context` to find your role.

## Lead

1. Check whether an unmerged Task owns the bug with `posse --full`; if so, steer its Worker with `posse send` and stop.
2. Restate the symptom in the User's words, then reproduce it on their path. Label findings seen, inferred or guess. Treat any suggested cause as an unverified hypothesis. If you cannot reproduce, ask for exact steps and versions or offer a Diagnose Worker; wait for the User's yes before starting one.
3. Close with the root cause, repro and proposed fix. Run a fix only after the User approves, through `posse-build`.

## Worker

For a Change Brief fixing a bug, do this before editing product code. For other Changes, skip this part.

1. Reproduce the reported symptom on the User's path with one red command. If it cannot be reproduced, state that in the ask; do not fix blind.
2. Find the root cause and cite evidence (`path:line`, log or command output). List the hypotheses ruled out and the check that ruled out each. Treat Brief claims as hypotheses, not facts.
3. Send the repro result, cause evidence, ruled-out hypotheses and proposed fix in one `posse signal ask`, then wait. If you could not reproduce the report, state that and what remains unknown instead of claiming a cause. Do not edit product code until the Lead responds. If the Lead redirects the diagnosis, investigate and ask again before editing.
