---
name: posse-build
description: "Turns approved tickets or an approved diagnose fix into thin Change Briefs the User approves as one set, starts them, then proves the spec end to end once they merge. Use when the User wants to build, implement or start Workers on approved tickets or a fix."
---

# posse build

Lead skill. If `posse status --context` says you are a Worker, follow your Brief instead.

The input is the approved `ready-for-agent` sub-issues of a spec issue from `posse-tickets`, a one-ticket spec issue from `posse-spec`, the approved groups from `posse-triage`, or one fix the User approved after `posse-diagnose`. Without any of these, offer the `posse-tickets` or `posse-diagnose` skill and stop. For an issue older than a few weeks, first check it is still real with the Verify step of the `posse-triage` skill.

1. **Brief** each ticket thinly; point to the ticket and parent spec issue instead of copying them.
   - A conventional title, `type: change`, and `ticket: <n>`. Use the configured delivery unless the User selects another: `greenhouse`, `pr`, or `local`.
   - `done_when`: the ticket's acceptance criteria (a diagnose fix: the repro turning green), plus "Lines added or changed in this branch carry no AI slop or needless comments, and no code or comment outside the touched hunks was changed for cleanup."
   - `after: [tN:landed]` for each `Blocked by: #n`.
   - The Profile its Dispatch Rules select, and a `--name` of 2-4 words, at most 24 characters.
   - For a fix, a body with the reported symptom and the Lead's hypotheses, clearly marked unverified.
   - A `## Intent` block in the body: the User words that triggered the dispatch, verbatim in their original language, the goal in one sentence, and a separate `Lead hypotheses (unverified; the Worker confirms or disproves them):` line for anything you added.
   Done when every ticket has a Brief.
2. **Approve.** Show all Briefs as one table: name, Profile, blocked by. One User approval covers every ticket in it.
   Done when the User approves the set.
3. **Start** each with `posse start --queue` in dependency order, so blockers have Task IDs before their dependants name them in `after:`. Posse admits each when its prerequisites land and a Worker slot opens; add no concurrency limit of your own.
   Done when every Brief has a Task.
4. **Deliver** when every ticket's PR merged: run the spec's done_when (a fix: the repro) end to end on the updated target branch, on the User's surface, and show the evidence. Only then close the parent spec issue, if any, with a short outcome comment.
   Done when the User has the evidence and the spec issue is closed.

A Worker that finds the spec wrong asks instead of changing direction: raise its question with `posse signal ask "<question>"`. The User decides; a direction change goes back to `posse-spec`.

For `greenhouse`, the Worker runs the Greenhouse pipeline and returns its green PR. For `pr`, the Worker publishes through Posse and forge CI checks the head. Local delivery has no automated verification. Posse handles Merge authority in every mode.

After Deliver, offer a release when the repository has its own release skill, and the `posse-better-each-day` skill when friction was recorded.
