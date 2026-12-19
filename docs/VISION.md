# Posse vision

Posse runs many coding agents from one Lead conversation. You talk to the Lead. The Lead writes a Brief for each Task, a Worker does the Task in its own Sandbox and opens a PR, and the PR merges with your approval or under autonomy you granted. That loop is what Posse is for: 1,001 of 1,315 Change Tasks landed in 11 weeks.

Epic #1618 rebuilds Posse around that loop with at least 50% less production Go, and a target of 42,000 lines. This page holds the rules every rebuild PR follows; each slice's Brief links it. [`docs/rebuild/architecture.md`](rebuild/architecture.md) holds the detailed design.

## Three principles

1. **Store facts, derive posture.** The database records what happened. A Task is stored as `queued`, `active` or `closed` with a reason. Posse computes "blocked", "stalled", "waiting for the User" and "checks red" when something reads the Task. One SQLite database is the source of truth; files hold only file-shaped content such as the Brief, the Report and transcripts.
2. **Listen, do not guess.** Harness hooks report when an agent's turn ends. Herdr reports only whether a pane is alive. Posse writes an action row before each deliberate action (teardown, relaunch, interrupt, merge), so a pane exit it observes matches its cause instead of raising a Notice.
3. **Open by default.** Only the five invariants below refuse. A `done` Signal is a declaration: Posse records what is missing, such as "no PR yet", for the Lead to see. Every failure code lives in one registry with its reason and its way out.

## Five invariants

These are the only refusals.

- **I1:** Posse merges exactly the head that was declared done and passed delivery.
- **I2:** Posse never deletes unmerged work without a recorded User quote.
- **I3:** one Sandbox per Task, one Lead per Project.
- **I4:** a skill configured in `[skills]` is used before `done`.
- **I5:** a merge needs `autonomy.merge = auto` or a recorded User approval.

## Each PR removes more production lines than it adds

Production lines are the non-test `.go` lines in Git, generated code included. Test lines are the `_test.go` lines. CI runs `scripts/rebuild-metrics.sh --check HEAD^1` on the PR merge commit. Neither count may exceed its value on main. Leave `scripts/production-lines-ceiling` and `scripts/test-lines-ceiling` unchanged unless the Brief permits growth. In that case, raise only the corresponding ceiling. The exception applies to that PR alone. A PR that deletes code deletes that code's tests too. The #1618 targets are 42,000 production lines and 35,000 test lines.

## Prove a change on the real user path

- Run the change the way a user meets it: the relevant E2E or contract test, or a reproduction end to end. A fix shows the check failing before the change and passing after it, and the PR states both results.
- Add a test only for user-visible behaviour that no existing E2E or contract test covers, or for a pure function with non-obvious logic. Prefer extending an existing E2E scenario.
- Never edit an existing test to make a change pass, except the tests of code the PR deletes.

Why: agent-written tests of an agent's own change cost tokens without a measured gain (#1618, decision of 2026-12-12). In Posse's own CI, 6 of 24 failures on tests added in the same PR were real defects, while the accumulated suite, mostly E2E, caught about 70. Tests were 58% of code lines and 97% of CI job-minutes.
