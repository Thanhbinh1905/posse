# Posse rebuild architecture

This document settles the design of the Posse rebuild in epic #1618 and splits waves W2 to W5 into slices, one Worker and one PR each.
It assumes that W0 (contract tests and the line ceiling) and W1 (the `delivery` setting, removal of built-in review and of Posse-side Greenhouse orchestration) land first.

Measurements are taken at `2ba504b6` (2026-12-11) unless a line says otherwise.
"Production lines" means every non-test `.go` line under `cmd/` and `internal/`, generated sqlc code included: 120,573 lines, 4,497 of them generated.
The target is 42,000 production lines or fewer.

## Ground rules

- **Five invariants refuse; nothing else does.** I1 to I4 are the invariants of #1618. This document calls the fifth #1618 rule "I5":
  - I1: merge exactly the head that was declared done and passed delivery.
  - I2: never delete unmerged work without a recorded User quote.
  - I3: one Sandbox per Task, one Lead per Project.
  - I4: a skill configured in `[skills]` is used before done.
  - I5: a merge needs `autonomy.merge = auto` or a recorded User approval.
- **Store facts, derive posture.** The DB stores what happened. Posse computes "stalled" or "waiting for the User" when something reads the Task.
- **Listen, do not guess.** Turn boundaries come from harness hooks. Herdr reports only that a pane exited.
- **Everything Posse creates has an owner.** Closing a Task deletes its entire per-Task directory. The Brief, Report, listed files and discard bundle stay in the database until retention expires.
- **Every PR in W2 to W5 removes more production lines than it adds.** Each slice below states both figures.

## 1. Task state model

**Decision.** A Task stores one of three states and, once closed, one close reason:

| State | Meaning | Enters from | Leaves to |
|---|---|---|---|
| `queued` | Admitted, no Sandbox yet | `posse start`, `active` (a launch that timed out on a file lock before its pane opened) | `active` (launch action), `closed` (discarded before launch) |
| `active` | Holds a Sandbox and usually a Worker pane | `queued` | `closed`, `queued` (a launch that timed out on a file lock before its pane opened) |
| `closed` | Sandbox and per-Task state deleted | `active` or `queued` | nothing; a closed Task never reopens |

A launch that times out on a file lock before its pane opens returns to `queued`. It retries after 2, 4, 8 and up to 60 seconds, and raises one `task_stuck` Notice after 5 failed starts.

`close_reason` is `merged`, `reported` or `discarded`. A Change Task closes `merged` automatically when its last delivery merges. A Research or Review Task closes `reported` when the Lead runs `posse close`. Any Task closes `discarded` through the discard rule of section 8.

"Reopen" is not a state change. When a new Lead instruction arrives after a done declaration, that declaration stops being current (section 2) and the Task is still `active`.

A Task whose done is current uses no Worker slot. A follow-up is never refused for capacity, so the count can exceed `max_workers`; new Tasks wait until it is below the limit. Posse keeps the pane of a done Change. If the User closes it, the next queued message starts a `relaunch` action with the same Profile and conversation. After three failed attempts, the message stays queued, the done stays current and the Lead gets one `task_stuck` Notice with the cause.

Postures are computed on read by one pure function, `task.Postures(facts, now)`, from these facts:

- `L`: the latest finished `launch` or `relaunch` action.
- `T`: the latest turn boundary of the current session: a `turn_start` or `turn_end` event, or a finished `interrupt` action, which counts as a turn end.
- `M`: the latest Lead message with `delivered_at` set.
- `W`: `tasks.worktree_changed_at`, set by the daemon when `git status --porcelain` plus `HEAD` changes.

| Posture | Exact rule |
|---|---|
| `waiting_on_dependency` | `state = queued` and the Brief's `after:` Task is not `closed(merged)` |
| `dependency_closed` | `state = queued` and the `after:` Task is `closed` with a reason other than `merged` |
| `waiting_for_user` | an unanswered Decision exists for the Task, or the last harness event is `approval_wait` with no later `turn_start`, `turn_end` or `exit` |
| `usage_limited` | the last harness event is `usage_limit` with no later `turn_start` |
| `stalled` | `state = active`, `T` is a `turn_start`, no `pending` action, and `now - max(T.at, latest event at, W) > stall_after` (default 20 min). A turn end with a running background job does not stall. |
| `idle_without_report` | `state = active`, `T` is a turn end without a running background job, no `done`, `ask`, `fail` or `paused` since `max(L, M.delivered_at)`, and `now - T.at > idle_after` (default 3 min) |
| `exited` | a `pane_exit` event after `L` that no action claims (section 4) and no later launch |
| `done` | a current done exists (section 2) |
| `checks_red` | the delivery of the current done head reports a failed required check |
| `behind_target` | the delivery of the current done head reports `mergeStateStatus = BEHIND` or `mergeable = CONFLICTING` |

A Task can show several postures at once. `posse status` lists them in the order of the table.

**Nudge.** Once per silent stretch, `posse _event` answers a Worker's turn end that `idle_without_report` would catch with the harness's own continue mechanism and records it as a `nudge` event, not a `turn_end`: a Claude or Codex `Stop` hook prints a `block` decision, and the Pi extension sends the text as a user message on `agent_settled`. A silent stretch starts at the latest `done`, `ask` or `fail`, delivered message or launch. No nudge goes to a Task with a current declaration, a queued message, a pending interrupt, a usage limit in the turn, an aborted turn or a running background job. The next silent turn end is a `turn_end` and raises `idle_without_report`.

**Pause.** `posse send tN <text> --pause` records a `paused` event when the message is delivered. It is the Task's current declaration until the next delivered message, Signal or launch. A paused Task gets no nudge, no `stalled` or `idle_without_report` Notice and no quota fallback; it keeps its Worker slot, and `posse status` shows `declared: paused`.

**Rejected.**
- Keep the 13 states and 47 edges: each new situation needs a new state, edge and source rule, which is the gate pattern behind 49 fixes and 52 open issues (t1455).
- Store postures as states: a stored `stalled` must be cleared by someone, which is the "next step lost" pattern behind 47 fixes (t1455).
- `open | active | done | dropped` as in infinitary-apps: a separate `done` state would need an edge back to `active` when an instruction arrives after done.

**Evidence.**
- Live DB on 2026-12-11: 2,156 `torn-down`, 5 `failed`, 4 `working`, 4 `reported`, 3 `queued`. The other 8 states hold no row.
- `transitionTx` (`internal/store/store.go:832-859`) bypasses the transition map on six paths (t1456 section 1.1).
- infinitary-apps stores four statuses and derives "blocked", "held" and "needs you" on each tick (t1458 point 1).

**Deletes.** The transition map and sources (`internal/store/store.go:406-893`), the `transitions` table (20,636 rows), `signal_state_invalid` and the other state refusals, `internal/runtime/reconcile.go` state inference (1,263 lines for the package), and the dependency wait (`task_dependency_waits`).

**Budget.** Part of `internal/task`: states and postures 600 lines.

## 2. Signals

**Decision.** A Worker has three declarations: `posse signal done`, `posse signal ask "<question>"` and `posse signal fail "<why>"`. Each one writes one `events` row and, for `done` and `fail`, one inbox row. `ask` creates a `question` Decision (section 8). Hooks report turn starts. Workers do not declare dependency waits (#1617).

`posse signal done "<summary>" [--pr <url>|--pr <member>=<url>]... [--verdict pass|changes_requested|inconclusive] [--file <path>]...` records:

- the summary;
- the head of every member branch, read from the Sandbox;
- the PR URL of every member delivery, from `--pr` or the `deliveries` row;
- the Review verdict, for a Review Task;
- the files to keep after the Task closes: `report.md` plus each `--file`, for a Change Task too.

Posse attaches facts to the declaration and does not refuse because of them. It reads a base branch name in the Sandbox as the local branch, or `origin/<base>` when the local branch is missing:

| Fact | Rule |
|---|---|
| `no_commits` | Change Task and every member head equals its base |
| `base_unknown` | the Sandbox has neither the base branch nor `origin/<base>`; `posse status` reports it too, and Posse keeps the Task as possibly holding work |
| `uncommitted_changes` | a member worktree has changes outside `.gitignore` |
| `no_pr` | `pr` or `greenhouse` delivery and a member with commits has no open PR |
| `pr_head_differs` | an open PR head differs from the declared head |
| `no_report` | Research or Review Task without a non-empty `report.md` |
| `skills_unverified` | a configured skill whose use the harness cannot report (section 3) |
| `greenhouse_not_ready` | a Greenhouse run fails the merge check and the Worker has no step that fixes it |

The `task_done` inbox row shows these facts, so the Lead sees "done, no PR yet" and acts on it.

Waiting Lead instructions refuse every Signal (below). Three checks refuse `done`: a Review Task without `--verdict`, I4 and the Greenhouse merge check. The verdict check records nothing. Posse refuses with `skills_unused` when both hold:

1. a skill in the Task's frozen `[skills]` list applies (a "when this Task changes code" skill applies only when a member has commits);
2. the harness reports skill use (section 3) and no launch of this Task recorded that skill.

For `greenhouse` delivery, Posse reads the run with the merge gate's check. It refuses with `gh_failed` when the Worker has a step that can make the run ready, and prints that command.

An attempt refused by the other two checks still writes a `done_refused` event, which `posse status` shows, so a refusal is never silent.

I1, I2 and I3 guard later steps: merge, close and start. A `done` that names a wrong or unpushed head is harmless, because the merge checks the head again. Refusing it early writes nothing and leaves the Lead with no signal at all, the failure point #7 of t1456.

**What replaces turn tokens and `queued_instructions_pending`.** One rule: a done is *current* when it is later than `L` and later than `M.delivered_at`. The merge uses only a current done. A queued message is delivered when the Worker's turn ends, or through the Worker's next Signal: a `done`, `ask` or `fail` sent while an instruction waits is not recorded, prints every waiting instruction and marks them delivered in one transaction. `posse status` delivers nothing; for the Worker it lists `recent_instructions`, delivered since its last recorded Signal. No token is passed around.

**Rejected.**
- Keep turn tokens: 18 fixes and open #1475 show a token check that refused a current token.
- Keep `queued_instructions_pending`: it refused done with no queued instruction (#1475) and forces "end the turn and retry".
- Signals as append-only files (t1456 option C): two writers again; the DB inbox in section 5 removes the receipt problems that motivated it.

**Evidence.** 46 or more Signal refusal codes and about 25 publish refusal sites (t1456 section 1.2); `tasks.go:signal` changed by 25 fixes in 60 days (t1455); I4 false refusals #1523 and #1575 came from skill uses that were not recorded, not from skills that were not used.

**Deletes.** `task_turn_tokens`, the candidate, head-continuity, PR-head, review-binding and workspace-scope gates in `signal`, and the separate skill hooks (replaced by `posse _event`).

**Budget.** `internal/task` signal handling: 500 lines.

## 3. Events from harnesses

**Decision.** Every harness hook, harness plugin and Herdr plugin calls one hidden command:

```
posse _event <source> <name>        # JSON payload on stdin, or Codex notify JSON as the last argument
```

`<source>` is `claude`, `codex`, `pi`, `opencode` or `herdr`. The launch environment carries `POSSE_HOME`, `POSSE_PROJECT` and `POSSE_TASK` (absent for the Lead). `posse _event` maps the payload to one Posse event, inserts one `events` row and exits 0 in every case, so a failing hook can never block a harness. Its only output is the nudge of section 1. A malformed payload gets kind `unknown`. `data_json` keeps the payload only for `turn_end`, `usage_limit` and `skill`, the error text for `provider_error` (for Claude Code also its `ANTHROPIC_BASE_URL`), and `session_id` for every event of a Codex Lead; other hook events store `{}`.

The event set:

| Posse event | Claude Code 2.1.345 | Codex 0.169.0 | Pi 1.7.0 | OpenCode 1.18.35 |
|---|---|---|---|---|
| `turn_start` | `UserPromptSubmit` | `UserPromptSubmit` hook | `agent_start`, or `after_provider_response` with another status after a 429 | `session.status` = `busy` |
| `turn_end` | `Stop` | `Stop` hook, or `notify` `agent-turn-complete` | `agent_settled` (`aborted` flag) | `session.idle` |
| `approval_wait` | `Notification` `permission_prompt`; `StopFailure` with `authentication_failed` or `oauth_org_not_allowed` | `PermissionRequest` hook | `ui_prompt_start` (Pi has no tool approval) | `permission.asked`, `question.asked` |
| `usage_limit` | `StopFailure` (matcher `rate_limit`, `billing_error`) | none | `agent_end` with `stopReason = error`, or `after_provider_response` status 429 | `session.status` = `retry` with `message`, or `session.error`, when the text names a usage limit |
| `provider_error` | `StopFailure` with `server_error`, which covers a lost connection and an HTTP 5xx response | none | `agent_end` with `stopReason = error` and another text | none |
| `exit` | `SessionEnd` with `reason` | `SessionEnd` hook | `session_shutdown` with `reason` | `server.instance.disposed` |
| `skill` | `PostToolUse`, tool `Skill`, or `Read` of a `SKILL.md` | `PostToolUse` whose command reads a `SKILL.md` | `tool_call` reading a `SKILL.md` | `tool.execute.after`, tool `skill` or a read of a `SKILL.md` |

Herdr reports liveness only: its plugin sends `pane.exited`, `pane.closed` and `workspace.closed` to `posse _event herdr`, which records `pane_exit`, and its `startup` hook starts the daemon (section 5). Posse stops subscribing to `pane.agent_status_changed` and `pane.focused`. The Lead fallback of section 5 reads focus with one `herdr pane get` call when it needs it.

**Verification on this machine (2026-12-11).**

Claude Code 2.1.345 ran as a TUI in a pane of an isolated Herdr 0.9.1 server, with a recorder hook on every event. Observed:

| Time | Action | Hook fired |
|---|---|---|
| 16:56:48 | start, folder trusted | `SessionStart` |
| 16:56:59 to 16:57:00 | prompt answered | `UserPromptSubmit`, `Stop` |
| 16:57:21 | Bash call in manual mode | `PermissionRequest` |
| 16:57:27 | dialog still open | `Notification`, `notification_type = permission_prompt` |
| 16:57:40 | Escape at the dialog | nothing: an interrupt fires no `Stop` |
| 16:58:46 | prompt answered | `UserPromptSubmit`, `Stop` |
| 16:59:46 | 60 s idle | `Notification`, `notification_type = idle_prompt` |
| 17:00:16 | `/exit` | `SessionEnd`, `reason = prompt_input_exit` |

`StopFailure` was not triggered live. Its name and the values `authentication_failed` and `billing_error` are present in the installed binary.

The other harnesses were checked against their installed code, not live:

- **Codex 0.169.0.** The binary embeds hook input schemas for `SessionStart`, `SessionEnd`, `UserPromptSubmit`, `PreToolUse`, `PostToolUse`, `PermissionRequest`, `Stop` (with `last_assistant_message`), `SubagentStart`, `SubagentStop`, `PreCompact` and `PostCompact`, plus `notify` with `agent-turn-complete`. The User's `~/.codex/hooks.json` runs `Stop` and `PermissionRequest` hooks today. A live run was not possible: an isolated `CODEX_HOME` asks for a sign-in, and this Task did not copy credentials.
- **Pi 1.7.0.** `dist/core/extensions/types.d.ts` defines the events in the table. Herdr's own Pi integration (v9) and Posse's Lead extension subscribe to `agent_start` and `agent_settled` on this machine. Pi did not start inside this Worker's Landlock, because it takes a lock on `~/.pi/agent/trust.json`. Herdr reports a starting Pi as `idle` before Pi reads its input. Posse types the first prompt once Pi's Herdr integration reports a state, which `agent.get` shows as `screen_detection_skipped`. If no report arrives within 90 seconds, or 30 seconds without the integration, Posse types the prompt anyway. If Pi then does not start working, `harness_unavailable` says that Pi never reported ready.
- **OpenCode 1.18.35.** The binary defines `session.status` as `idle | busy | retry{attempt, message, next}`, plus `session.idle`, `session.error`, `permission.asked`, `question.asked`, `server.instance.disposed`, and the plugin hooks `tool.execute.before` and `tool.execute.after`.

W3.2 must repeat the live check for Codex, Pi and OpenCode inside its E2E test, and confirm the `skill` row for those three, which is a design choice and was not observed.

**How a missing event degrades.** Nothing refuses because an event is missing:

| Missing event | Effect |
|---|---|
| `turn_end` | No `idle_without_report`. `stalled` uses worktree progress only. `posse status` marks the Task `events: partial`. |
| `approval_wait` | The wait shows as `stalled` after `stall_after`. Workers run with their harness's auto-approve arguments, so this is rare. |
| `usage_limit` (Codex) | The limit shows as `idle_without_report`, and no quota fallback starts on its own. The Lead reads the pane and relaunches on another Profile. |
| `exit` | Herdr `pane_exit` covers every harness, because the harness is the pane's command. |
| `skill` | I4 cannot be checked. `done` records `skills_unverified` instead of refusing. |
| interrupt `turn_end` (Claude) | The `interrupt` action row counts as the turn end (section 4). |

**Rejected.**
- Herdr agent status as the turn signal: it is screen inference. In this test Herdr listed no agent for a Claude Code started through its versioned path.
- Structured non-TUI sessions (Agent SDK, ACP) as in infinitary-apps: the User keeps Herdr TUI panes, and a headless host is out of scope.
- One hook command per harness: four entry points for one mapping table.

**Deletes.** `internal/app/ingest.go` status handling and `agent_observation.go` (923 lines together), `lead_claude_stop.go`, the output-hash stall detector (`tasks.last_output_hash`), and separate skill and ingestion commands.

**Budget.** `internal/harness`: event mapping 600 lines, hook and plugin installation 900 lines, launch arguments 500 lines.

## 4. Action rows

**Decision.** Every deliberate action writes an `actions` row with `state = pending` in the same transaction that checks its precondition, before any side effect. The kinds are `launch`, `relaunch`, `interrupt`, `merge` and `close`. `close` covers teardown and discard.

Each action is a fixed list of idempotent steps. A step first checks whether its effect already exists, then acts. The row records the process that runs it (`owner_pid`, `owner_boot_id`), and ends `done`, `failed` or `partial` (a workspace merge that merged some members).

**Matching an observed exit.** When the daemon applies a `pane_exit` or harness `exit` event for a Task pane, it sets `events.action_id` to the first match of:

1. an action of the Task with kind `close`, `relaunch` or `interrupt` that is `pending`;
2. such an action that finished within 60 s before the event.

A matched exit raises nothing. An unmatched exit after a current done raises nothing either: the Worker quit after finishing. Any other unmatched exit raises one `task_exited` Notice, keyed by the event id.

An interrupt sends Escape through Herdr. It finishes when a `turn_end` arrives or 10 s pass, because Claude Code fires no `Stop` on an interrupt (section 3).

**Crash recovery.** The daemon runs a `pending` action whose owner process is gone (checked by PID and boot id):

- on daemon start;
- on each tick, for an action older than 2 min.

It restarts the step list from the first step. Steps are idempotent, so a repeat is safe:

- `merge` first reads the PR. Merged means the action finishes. Open at the same head means it merges again with `--match-head-commit`.
- `close` stops the scope, removes the worktree and deletes the Task directory; each step is a no-op when already done.
- `relaunch` checks for a live pane with a new session before launching.

An action that fails three times ends `failed` and raises one `posse_error` Notice.

**Rejected.**
- Exemptions in the observer, one per deliberate stop: four `worker_exited` fixes in three days (t1455 chain 1) show where that leads.
- The `intents` table, one intent per Task: it refuses a second action (`task_intent_active`) instead of ordering it, and it has no attribution.

**Evidence.** `worker_exited` raised for suspend, teardown and release in turn (`a58a5df7`, `ba12f413`, `6c37b50e`, `ba16a04f`); 6,451 `teardown_blocked` and 1,734 `teardown_incomplete` Notices in the live DB; open #1443 (recovery resumed a Worker the User interrupted).

**Deletes.** `intent*.go`, `recovery.go`, `orphan*.go` (2,008 lines together), the `intents`, `interventions`, `task_recovery` and `task_adoptions` tables, and the teardown Notices.

**Budget.** `internal/task` actions and recovery: 700 lines.

## 5. Daemon and inbox

**Decision: one daemon per Posse home.** A machine runs one production home, so this is one daemon per machine.

- `posse _daemon` takes an exclusive `flock` on `<home>/daemon.lock` and exits at once if another daemon holds it.
- Only `posse up`, `posse update` and the startup hook of the Herdr plugin start it. The hook runs in every Herdr session, so it starts the daemon only when a Project is up and that session holds its Lead pane. They run `systemd-run --user --unit posse-daemon-<sha(home)[:12]> -p Restart=on-failure -p RestartSec=5s posse _daemon`. No other command starts it, and each start waits for the daemon lock, so #1613's revival race has no actor.
- The daemon exits 0 when no Project is up. `Restart=on-failure` does not restart a clean exit, so a stopped home stays stopped.
- `posse down` marks the Project down *before* it stops anything.
- Tests run `posse _daemon --foreground` in-process and never create a systemd unit (t1457 counted 158 test units on the User's manager).
- Without a `systemd --user` manager (macOS, containers), `posse up` starts the daemon with `setsid` and no restart.

**One ticker.** The daemon starts one pass every 2 s. A pass serves the Projects one after another and waits at most 30 s for each. A Project that needs longer, such as for a Teardown, continues beside the others, and its next pass starts only after it ends. A program that a pass starts is killed after 10 minutes, unless it has a shorter limit of its own. A detached launch is not killed; the pass stops waiting for it. For each Project, a pass does this, in this order:

1. Read `events` rows after the last applied id: attribute exits (section 4), mark inbox rows seen, note turn ends.
2. Deliver queued `messages` to Workers whose last turn boundary is a turn end, through `herdr agent prompt` (Codex Workers: `codex queue`). Set `delivered_at`. A `turn_start` within 60 s sets `taken_at`. Otherwise the daemon delivers once more, then raises `task_stuck`.
3. Every 60 s: poll the PRs of open deliveries, one GraphQL request per repository (section 7); refresh `worktree_changed_at` for active Tasks; evaluate postures and merge readiness, and insert once-keyed Notices.
4. Every 5 min: fetch the mirrors of repositories with active Tasks.
5. Every 10 min: run unfinished actions (section 4), trim shared caches and delete expired discard bundles (section 6).

An idle home (no active Task, no open PR) does steps 1 and 2 only, one indexed SQLite read every 2 s.

**The Lead inbox.** `inbox` rows hold Notices for the Lead. Each row carries a `once_key`, unique per Project, so a fact produces one row across restarts. The body is TOON text, rendered once at insert.

- **Claim.** `posse inbox [--wait]` claims every unclaimed row of the caller's Project in one `UPDATE ... RETURNING`, sets `claimed_at` and `claim_session`, and prints the batch. `--wait` blocks until a row exists. Two concurrent waiters never print the same row. On SIGTERM, SIGINT or SIGHUP, `--wait` finishes a started claim and prints its batch, or prints the signal that stopped it and the next command, and exits 0.
- **Seen.** A Lead `turn_end` whose turn started after `claimed_at` marks the claimed rows `seen_at`. That turn is the one that read them.
- **Redeliver.** Claimed rows without `seen_at` go back to unclaimed on daemon start, on a Lead `exit` or `pane_exit`, and on a new Lead `SessionStart`.
- There is no receipt, lease, `uncertain` state or explicit acknowledgement.

**Wake per Lead harness.** Each harness keeps the mechanism ADR 0005 proved, minus receipts:

| Lead harness | Wake |
|---|---|
| Claude Code | `SessionStart` and `Stop` hooks with `asyncRewake` run `posse inbox --hook`. One waiter per Project exits 2 with the batch, and Claude Code wakes the Lead without typing into its pane. |
| Codex | The daemon claims the rows and runs `codex queue --thread <session> --message <batch>`. If that fails, it releases the rows and types the prompt that other Leads get for unclaimed rows. |
| Pi | The Lead extension runs a `posse inbox --wait` child and forwards its output verbatim with `pi.sendMessage(..., {triggerTurn: true, deliverAs: "followUp"})`. |
| OpenCode | The Lead plugin runs `posse inbox --wait` on `session.idle` and forwards the output with `session.prompt`. |
| Any, as fallback | When a row is unclaimed for 30 s, the Lead's last turn boundary is a turn end and its pane is not focused, the daemon types `[posse] <n> items: run posse inbox` once per batch. |

**Notice kinds (16).** Only outcomes and questions:

| Kind | Raised when | `once_key` |
|---|---|---|
| `task_done` | a done is recorded | done event id |
| `task_question` | a Worker asks | Decision id |
| `task_failed` | a Worker declares failure | event id |
| `task_exited` | a pane exit matches no action and follows no current done | event id |
| `task_stuck` | `stalled`, `idle_without_report` or `dependency_closed` starts, a command whose process is alive completes no step for `stall_after`, a message was not taken, a done Task's settled Greenhouse run cannot pass the merge check, its Greenhouse run stays unreadable for 10 minutes, a done Change passes checks 1 to 4 of section 7 but fails check 5, or the Greenhouse daemon did not start before a launch | Task, posture, last event id; declared heads for the merge check; declared heads and targets for check 5; launch number for the daemon; action id and time of its last step for the command |
| `task_approval_wait` | `approval_wait` holds for 60 s, unless the pane reads `working`; a Codex hook review holds while its screen shows it or cannot be read. A Claude login failure or account prompt raises it at once; while the account prompt shows, messages wait | event id |
| `task_quota` | `usage_limit`; the body says whether a fallback relaunch started | event id |
| `merge_ready` | a current done first passes checks 1 to 4 of section 7, under either `autonomy.merge` value; under `ask` the body names the `merge` Decision | Task, declared heads and targets |
| `merged` | a Task's last delivery merged, through Posse or outside it | Task id |
| `pr_checks_failed` | a required check fails on a PR head | PR, head |
| `pr_review_comments` | new review comments on a PR | PR, last comment timestamp and IDs at that timestamp |
| `pr_closed` | a PR closes unmerged outside Posse | PR |
| `recovery` | the daemon restored Workers after a restart, or continues a Lead turn that a provider error ended (section 8) | none: raised once per Herdr server or retry |
| `posse_error` | a daemon step fails 3 times in a row (`gh` auth, fetch, disk, action) | step, first failure id |
| `sync_lock_held` | Project sync skips a repository lock continuously for 1 min | lock file and first skip time |

**Rejected.**
- A watch per Project: 7 idle units used 82 h 53 min of CPU in about 102 h (t1457).
- File inboxes (t1456 option C): they still need a wake and a "handled" marker, which the DB already provides atomically.
- Explicit receipts: the protocol had 21 failure points (t1456 section 2) and could mark undelivered Notices as read (#1615).

**Evidence.** #1618 counts 36,184 Notices of 68 kinds, 64% of them system self-talk; the live DB holds 9,010 `pr_watch_failing` and 6,451 `teardown_blocked`. Once-keys and redelivery on boot work in infinitary-apps (`inbox_once`, `resetInFlight`, t1458 point 3).

**Deletes.** The watch fleet (`watch_runtime.go`, `watch_process.go`, `watch_systemd_*.go`, `watch_repair.go`, `watch_pass.go`, `parked.go`: 2,451 lines), Notice delivery (`notice*.go`, `notify*.go`, `lead_delivery.go`, `handoff*.go`, `ops.go`, `lead_claude_stop.go` and notification filters), the store's delivery code (950 lines), the `notice_delivery_receipts`, `notice_notifications`, `project_lookout_pollers`, `project_watch_state` and `repo_watch_state` tables, and `superviseWatchRuntimes` after every command.

**Budget.** `internal/daemon`: 3,000 lines (lock and unit 300, ticker 400, inbox and wake 900, message delivery 400, Notice rules 600, allowance 400).

## 6. Sandbox and close sweep

**Decision.**

- **Mirror.** Posse keeps one bare clone per repository at `<home>/mirrors/<project>/<member>.git`. Its `origin` is the forge URL, or the Project root path for a repository without a remote. `posse up` creates it. `posse start` and the daemon fetch it.
- **Fresh worktree.** `git worktree add` from the mirror puts each Task in `<home>/tasks/<project>/t<seq>/<member>/`. Nothing is reused. A Workspace Task gets one worktree per member it selects, each from its own mirror. A `base` that names an unmerged Task (`tN` or `posse/tN`) resolves at `posse start` to the head of its current done, which the mirror already holds; without one, start refuses the Brief. The Worker never writes the User's repository: its refs, `packed-refs` and index stay untouched. A submodule that cannot be cloned stays empty; `posse start` and `launch.md` name it in a warning.
- **Task directory.** `<home>/tasks/<project>/t<seq>/` holds the worktrees, `harness/` (the harness's own state: `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `PI_CODING_AGENT_DIR`, OpenCode data), and `tmp/` (`TMPDIR`).
- **Task files.** While a Task runs, `<home>/projects/<project>/tasks/t<seq>/` holds `launch.md` (Worker launch and relaunch), `events/` (harness event collection), `inputs/` (paths referenced by the launch instructions), and `agent-launch.sh` (Herdr launch). `tasks.plan_json` stores the admitted Brief and inputs; `posse status tN` and `posse brief` read the Brief there. On close, `task_files` stores `report.md`, listed files and discard bundles. `posse status tN` reads the Report and lists attachments; Report Review admission reads the sealed Report and attachments. After `retention` (default 90 days) the daemon deletes the archived files and the closed Task's events, except `done`, `ask`, `fail`, `skill`, `review_started`, `usage`, `greenhouse_usage` and `changed_lines`.
- **Get a saved file back.** `posse status tN --file <path> > <file>` writes one `task_files` entry byte for byte, or the saved file of an open Task, and refuses a path that is not listed, naming the listed ones. After a discard, the close output and `posse status tN` print one command per saved bundle, labelled with its repository. Each command saves the bundle, fetches it in that repository and creates the Task branch; it refuses when the branch already exists. A bundle that matches no repository gets the save command only. Saved bundles use `discard/<repository>-<repository-hash>-<commit-prefix>.bundle`: the repository name is sanitized, the hash is the first 8 hex characters of SHA-256, and the commit prefix is 12 characters.
- **Landlock is the only confinement.** `posse _confine` applies Landlock and then executes the harness. Writable paths: the Task directory, the Task's kept-files directory, the mirrors the Task uses, `<home>/cache/`, the `posse.db` files, `/dev/null`, `/dev/tty`, `/dev/ptmx` and `/dev/pts`. Everything outside `/tmp` stays readable, and the network is open. Posse has no command guard. A push to the Task branch is harmless, because I1 merges only the declared head. Posse holds messages for a Worker running outside the confinement it was started with and raises one Notice naming `posse relaunch tN`; after a Herdr restart, Posse relaunches it itself. This finds a harness started without the wrapper; it does not authenticate a process that forges its environment.
- **Private `/tmp`.** Landlock cannot replace a directory, so the launch runs `bwrap` before `posse _confine` and mounts `harness-home/tmp` as `/tmp`. `_confine` makes `/tmp` writable only when `/tmp` is that directory. In the namespace root's files belong to `nobody`, which `ssh` refuses for its configuration, so each launch mounts fresh copies over them. If `SSH_AUTH_SOCK` leads to a socket under `/tmp`, directly or through Herdr's symlink, the launch mounts that socket at the same path; a Worker reaches a new socket after `posse relaunch tN`. `bwrap` leads the pane's process group and ignores `SIGHUP`, `SIGINT` and `SIGTERM`, so it ends when the harness ends. Without a working `bwrap`, or with Posse or Project files under `/tmp`, `strict` refuses the launch; `auto` leaves `/tmp` shared and read-only and raises one Notice per Project. `posse start` refuses a Brief that names an existing file under `/tmp`. X11 sockets in the abstract namespace, Docker and the network stay shared.
- **Browser.** `bwrap`'s AppArmor profile denies Chrome its own sandbox, so a confined launch with a private `/tmp` passes `--no-sandbox` to `chrome-devtools-axi`: a renderer exploit gets the Worker's permissions. The launch also mounts Task directories as `~/.chrome-devtools-axi` and `~/.config/google-chrome`, and the harness npm cache as `~/.npm` because the tool starts `npx` without `npm_config_cache`. A session name per Task gives each its own bridge port.
- **The User's session.** `posse _confine` gives the harness a private `XDG_RUNTIME_DIR` (`<scratch>/.run`) and points `DBUS_SYSTEM_BUS_ADDRESS` at a missing socket. `systemctl --user`, `systemd-run --user`, `loginctl` and `systemctl poweroff` therefore fail in a Worker instead of reaching the User's service manager or logind. The session bus stays reachable, because `gh` reads its token from the keyring there. This stops accidents only. A direct D-Bus call on the session bus (`busctl --user`, `gdbus`, `gnome-session-quit`) and a command that names `/run/user/<uid>` or the system bus socket still reach them: Landlock restricts connections to path sockets from ABI 9.
- **Push hook.** Each mirror gets a `pre-push` hook that Posse writes, about 30 lines, in `posse-hooks/`. It refuses a push to the member's target branch or default branch. The worktree of each Worker that does not run Greenhouse selects it with a per-worktree `core.hooksPath`, and so does the mirror once it has such a worktree. A Greenhouse Change worktree selects none, because Greenhouse refuses an executable hook. `posse-hooks/` forwards each client hook except `reference-transaction`, which would slow every ref update, and runs `pre-push` after the refusal. It forwards to the repository's own `core.hooksPath` or `hooks/`. `pre-commit install` refuses to run in such a worktree, because `core.hooksPath` is set. Daemon startup moves a mirror from an older build, and its open Sandboxes, to this layout. It guards against accidents, not intent: `git push --no-verify` bypasses it, and the Worker can write the mirror. Forge branch protection is the real control. `posse up` prints one warning line when the default branch is unprotected and the forge can report it.
- **One scope per Task.** The pane command is `systemd-run --user --scope --unit posse-<sha(home)[:12]>-<project>-t<seq> --collect -- posse _confine <spec> <harness> <args>`. Close runs `systemctl --user stop` on that unit, so every process the Worker started dies with it, daemons included. Without a user manager, Posse kills the pane's process group instead.
- **Shared caches.** Caches are shared per harness: `<home>/cache/<harness>/` for `XDG_CACHE_HOME`, `npm_config_cache`, `UV_CACHE_DIR` and plugin downloads, and `<home>/cache/go-build` for `GOCACHE`. The daemon trims each cache to a fixed cap (10 GB for Go, 2 GB per harness) by deleting the oldest files of the Go cache and the oldest top-level directories of each harness cache. It keeps anything written in the last 2 hours, so a harness cache in constant use can stay above its cap.

**Close sweep.** A `close` action runs these steps in order. Each step is idempotent.

1. Check the close precondition: the Task merged, or reported, or the discard rule of section 8 holds (I2).
2. For a discard, write `discard/<repository>-<repository-hash>-<commit-prefix>.bundle` for each approved branch tip that the target does not contain.
3. Stop the Task's scope.
4. Close the Worker's Herdr sub-workspace.
5. `git worktree remove --force` each worktree, then delete `<home>/tasks/<project>/t<seq>/`.
6. Delete the remote Task branch when the Task merged and `delete_branch_on_merge` is on.
7. Copy the Report and listed files to `task_files`, then set `state = closed` and remove `<home>/projects/<project>/tasks/t<seq>/`.

The daemon also removes Task directories with no matching Task row and removes the unused top-level `<home>/pool/` directory when no active Task uses it.

**Rejected.**
- Sandbox pool reuse: Sandbox identity bugs (33 fixes) for a setup cost that a worktree from a local mirror does not have. Bring back a bounded pool only if p50 setup exceeds 60 s.
- Worktrees from the User's repository: Landlock must then open the User's `.git`, and the `packed-refs.lock` denial was filed 8 times (#1498 and others).
- Keep the guard next to Landlock: 22 fixes and 23 open issues (t1455). This Task's own Herdr test was refused twice by `herdr-unknown-server` and `herdr-dynamic-args` with an isolated server.
- cgroup containment written by Posse: `systemd --user` scopes already own process lifetime.

**Evidence.** 32.3 GB of 54.7 GB in `~/.posse` was `harness-home` of torn-down Tasks, kept 90 days (t1457); one `harness-home` held 248 MB of `uv` cache and 80 MB of `npm` (t1457); the reclaimer stopped at its first error, 12 to 19 times in a row in three Projects (t1457).

**Deletes.**

| File set | Production lines |
|---|---|
| Guard: `guard*.go`, `worker_mode*`, `external_commands*`, `branch_author*`, `pi-worker-guard.ts` | 3,969 |
| Containment: `task_containment*`, `task_cgroup*`, `teardown_authorized*`, `sandbox_process*`, `process_identity*`, `task_shared_daemon*` | 2,929 |
| Pool: `pool*`, `sandbox_locks*`, `sandbox_state_lock*`, `resource_leases*`, `restore*` | 3,034 |
| Cleanup: `prune*`, `watch_reclaimer*`, `reclaimer*`, `clean*`, `task_storage*`, `go_cache*`, `teardown_panes*`, `teardown_blocked*`, `remote_branch_cleanup*`, `discard_*`, `unmerged_work*` | 6,441 |

`worker_confinement.go` (1,004 lines) shrinks into `internal/sandbox`. The `mounts`, `resource_leases`, `reclaimer_applied_items` and `remote_branch_cleanups` tables go too.

**Budget.** `internal/sandbox`: 4,000 lines (mirror, worktree and push hook 850, Landlock and `_confine` 600, scope 300, close sweep 700, caches 200, workspace members 400, allowance 950).

## 7. Delivery core after W1

**Decision.** `delivery` is `greenhouse`, `pr` or `local`, per Project or per member (W1). After W1, Posse owns publishing for `pr`, the PR watch for `pr` and `greenhouse`, and the merge for all three.

- **Publish (`pr`).** `posse publish [--title <t>] [--body-file <f>]` pushes the Task branch from the Sandbox and opens or reuses its PR with `gh`. It writes or updates the `deliveries` row with the URL and head. It has no gates. A failure is a `git_failed` or `gh_failed` error that names the command to retry.
- **Greenhouse.** The Worker runs the Greenhouse pipeline, which pushes and opens the PR (W1). `posse signal done --pr <url>` records it.
- **Local.** No PR is opened. The done names the branch head.
- **PR watch.** Every 60 s, the daemon sends one `gh api graphql` request per repository for its open deliveries. The request also reads general comments, review bodies and inline review comments, so GitHub keeps the same one-request count per repository. GitLab adds a paginated discussions request per MR; an open MR therefore takes three requests, up from two. The daemon stores the latest comment timestamp and comment IDs at that timestamp in the existing `deliveries` observation. New comments from another person raise one `pr_review_comments` Notice per poll with the author, a shortened excerpt and a link. GitHub inline comments use their review submission time, and empty review bodies advance the cursor without raising a Notice. GitLab filters resource-token bots named `project_<id>_bot[_<hash>]` or `group_<id>_bot[_<hash>]`; other GitLab bots cannot be identified because the discussions response has no bot field. The PR author's own comments, bots, system notes and comments present at the first observation raise no Notice. A failed comment request leaves the existing cursor intact and does not stop the PR watch. The watch also reads `state`, `headRefOid`, `mergeable`, `mergeStateStatus`, `statusCheckRollup` and `mergeCommit`. It updates the `deliveries` row in place and inserts once-keyed Notices: `merged`, `pr_closed`, `pr_checks_failed` and `pr_review_comments`. For `pr` delivery it also queues one message to the Worker per failing head: "Required checks failed on `<sha>`: `<names>`. Fix them, run `posse publish`, then `posse signal done`." Posse runs no CI fix round and no rerun.
- **Merge.** `posse merge tN` writes a `merge` action, then checks, for each member that has commits:
  1. an unmerged PR targets the Task's frozen target branch; a missing target is a retryable forge error, and a changed target names both branches and stops before the forge merge;
  2. a current done exists (I1);
  3. the PR head equals the declared head (I1);
  4. for `pr` and `greenhouse`, required checks are green at that head; for `greenhouse`, the Greenhouse run of that head also reached ci-ready, read through Greenhouse's AXI interface (I1, "passed delivery"). A settled or parked run that did not reach ci-ready can be bypassed only by a `merge` Decision that names the run's status and open P0/P1 findings. The User answers it under both `autonomy.merge` values, for the declared heads, their targets and that exact text. When Greenhouse answers but has no run for the Task, the Decision says that Greenhouse did not review the PR. When Posse cannot read Greenhouse, the merge is refused and can be retried. A PR without CI cannot bypass Greenhouse;
  5. the latest verdict of a Review Task with `review_of: tN` is not `changes_requested` (I1);
  6. `autonomy.merge = auto`, or an answered `merge` Decision approves these exact heads and targets (I5).

  It then runs `gh pr merge --match-head-commit <sha> --<merge_method>`, so the forge itself refuses a head that moved in between.
- **Ready.** When a current done first passes checks 1 to 5, the daemon raises `merge_ready`, keyed by Task, declared heads and targets, under both `autonomy.merge` values. Under `ask` it also creates the `merge` Decision, and the Notice names it. The Lead runs `posse merge` on that Notice, so `auto` needs no other trigger. When only check 5 fails, the daemon raises `task_stuck` instead, `posse status <task>` shows `merge_blocked`, and `posse merge <task> --execute` answers `merge_review_blocks`. Each names the Review Task and the next step.
- **Refresh.** When a PR is behind its target or conflicts, `posse merge` merges nothing and queues one message to the Worker, repeated only after its next `done`: "Your branch is behind `<target>` or conflicts. Update it, run `posse publish`, then `posse signal done`." The action ends `done` with outcome `deferred`; the `posse merge` output names the cause. This is an outcome, not a refusal.
- **Local merge.** Posse fetches the Task branch from the mirror into the Project root repository and checks that its head equals the declared head (I1). It merges with `git merge --no-ff` in the root checkout when the target is checked out there and clean, and otherwise in a temporary worktree of the root followed by a compare-and-swap `git update-ref`. A dirty root checkout ends the action with the cause in the `posse merge` output.
- **Workspace members.** Each changed member has its own delivery. Posse merges members in the order the Brief lists them. When one fails, the action ends `partial` with the merged members recorded, and the next `posse merge` merges the rest.
- **Merged outside Posse.** The watch sees a merged PR and closes the Task `merged`. A merged head that differs from the declared head is a fact in the `merged` Notice (`merged_head_differs`). Commits beyond the merged head lead to the orphan case of section 8.

**Rejected.**
- Merge queue and target freshness: the queue is off by default since 2026-10-24, and the target refresh instruction has 9 fixes with #1398 still open.
- Automatic CI fix rounds: 9 fixes, and #1462 and #1487 are still open.
- Verifying the Greenhouse run at done, as #1045 specifies: done is a declaration, so the check moves to merge, where I1 lives.
- Wrapping forge operations: the Lead uses `gh-axi`.

**Evidence.** The merge queue, PR watch, CI loop and publish account for 52 of 300 fixes (t1455); `pollProjectPullRequestsPass` changed in 14 fixes; 9,010 `pr_watch_failing` Notices.

**Deletes.** `merge_queue.go`, `pr_freshness.go`, `stacked_targets.go`, `branch_targets.go`, `pr_stewardship.go`, `pr_release.go`, `ci_loop.go`, `ci_flakes.go`, most of `pull_request.go` (2,367 lines) and `workspace_merge.go` (1,283 lines), and the `merge_queue_entries`, `pr_observations`, `pr_task_watch_failures`, `member_pr_poll_state`, `member_watch_errors`, `ci_reruns`, `ci_test_failures`, `verified_pr_heads`, `publish_pre_push_heads`, `pr_body_markers`, `delivery_operations` and `task_target_changes` tables. The PR, merge and publish file sets hold 11,402 production lines today.

**Budget.** `internal/delivery`: 5,500 lines (publish 500, PR watch 900, merge and I1 1,000, local merge 500, members 500, Greenhouse reader 400, forge helpers 700, allowance 1,000).

## 8. Decisions

**Decision.** A Decision is a question answered once and recorded with its authority. Exactly three kinds exist:

| Kind | Raised by | Answer | Effect |
|---|---|---|---|
| `merge` | the daemon, with the `merge_ready` Notice, when a current done passes checks 1 to 4 of section 7 and `autonomy.merge = ask` | approve or decline, with the User's quote | The Lead runs `posse merge`; the approval binds the declared heads and their targets: it survives another done of the same heads, and a new head or target needs a new Decision |
| `discard` | `posse close tN --discard` without `--quote`, when unmerged work exists | approve, with the User's quote, or keep | Approval runs the close sweep with a bundle (I2) |
| `question` | `posse signal ask` | free text | `posse decide` queues the answer to the Worker as a message |

`posse close tN --discard --quote "<User words>"` records the quote and skips the Decision. Unmerged work means commits the target does not contain, uncommitted changes, a stash made on the Task branch, or a Research Task without a kept Report; for a Workspace Project, every member and Task-root files count, and Posse names the first place that holds work. Anything Posse cannot check counts as work; with none of these, a discard needs no quote.

Other cases go elsewhere:

- **Quota.** A `usage_limit` event relaunches on the Profile's `fallback` through a `relaunch` action, in the same Sandbox. The `task_quota` Notice reports it. Without a fallback, only the Notice is raised, and the Lead chooses with `posse relaunch --profile`. While a Pi or OpenCode turn is open, both wait for its end, or for `stall_after` without an event, because the harness may still retry. An OpenCode retry planned later than `stall_after` is not waited for. Both also wait up to 10 minutes for another command on the Task. After that, the Notice names the command, and only the Lead can start the fallback.
- **Recovery.** The daemon relaunches the active Tasks that a Herdr or machine restart stopped, one `relaunch` action each and once per Herdr server. `projects/<project>/recovered` names the last server and boot id it served. It waits until that server shows the Lead pane, and it leaves Workers that survived a live handoff running. One `recovery` Notice states the cause, its time, and each Worker that runs again or did not start:

  | Boot id | Herdr server | Clean daemon stop recorded in `daemon-stopped` | Cause |
  |---|---|---|---|
  | changed | new | yes | Machine restarted |
  | changed | new | no | Machine lost power or crashed |
  | same | new | any | Herdr restarted |
  | same | same | any | none: nothing is relaunched |

  A failed relaunch is not retried. `recovered.progress` keeps each result, so a daemon that stops during a restore continues it and still reports every Worker. Without `/proc`, such as on macOS, Posse cannot tell Herdr servers apart and relaunches nothing. Relaunch keeps the reusable pane shell and stops old Worker processes in the Task scope or carrying the Task's unique `POSSE_TASK_ID` marker. Without a systemd user manager, detached processes that clear the marker may survive because Posse cannot identify them safely. Nothing asks.
- **Failed turn.** A Claude turn that ends on a `provider_error` starts no other turn by itself. The daemon sends a HEAD request to the recorded `ANTHROPIC_BASE_URL`, or to `https://api.anthropic.com`, and takes any HTTP response as an answer. It then prompts the agent to continue: a Worker through a queued message, the Lead through a `recovery` Notice, and records a `turn_retry` event. The first prompt comes 1 minute after the failure, and each further one waits twice as long. After 5 prompts without a turn that ends well it stops, and `stalled` reports a Worker with the error. A Task with a current declaration is left alone.
- **Orphan.** When a merged Task has commits beyond the merged head or uncommitted changes, its close stops at step 1 and raises a `discard` Decision that lists them. The Lead starts a new Task from the branch, or the User approves the discard.
- **Removed kinds.** `review_cap`, `review`, `review_dispute` and `greenhouse_coverage` go with W1. Dependency waits no longer need a Decision. `worker_exited` and `pr_closed` become Notices. `teardown_dependants` goes with dependency waits.

**Rejected.**
- Decisions as the channel for every exceptional case: 13 kinds and 1,722 rows. The 989 `merge_ready` rows are the only high-volume kind that needs a human.
- Auto-discard of orphans after a delay: it breaks I2.

**Deletes.** `decision_actions.go` and most of `decisions.go` (1,315 lines together), `decision_evidence`, `decision_notice_cursors`, `queued_task_declines`, `review_cap_grants` and `approvals`.

**Budget.** `internal/decision`: 900 lines.

## 9. Schema and cutover

**Decision.** The database has 12 tables, `goose_db_version` included. The baseline migration (`20261219234227_baseline.sql`) and timestamped migrations create the schema. Every state column has a `CHECK`. Old rows live only in the archive file.

| Table | Holds | State columns and keys |
|---|---|---|
| `projects` | Project registry, Lead pane and session (`lead_harness`, `lead_session`), `next_seq` | `kind` (`repo`, `workspace`, `directory`), `status` (`active`, `parked`, `missing`); `name`, `root` unique |
| `members` | repository members of each Project | `status` (`active`, `missing`); unique (`project_id`, `name`) |
| `tasks` | Task state, admitted plan, pane and Sandbox identity | `type` (`change`, `research`, `review`), `state` (`queued`, `active`, `closed`), `close_reason` set exactly when closed; `plan_json` holds the frozen Brief and inputs; unique (`project_id`, `seq`) |
| `task_files` | Reports, listed attachments and discard bundles after close | unique (`task_id`, `path`) |
| `task_members` | per-member worktree, base and merge progress of a Task | `state` (`open`, `unchanged`, `gated`, `merging`, `merged`); unique (`task_id`, `repo`) |
| `events` | harness events, Signals (`done`, `ask`, `fail` with the note in `data_json.note`), `paused`, `skill`, `review_started`, `config_set`, `nudge`, `done_refused`, `lead_session`, `usage` (tokens per model: of a Task at close, of the Lead once a day without `task_id`), `greenhouse_usage` (tokens per model attempt of the latest Greenhouse run, at close), `changed_lines` (of a merged Task at close) | `received_at`, `action_id`, `applied_at` |
| `messages` | Lead instructions to Workers | `status` (`queued`, `claimed`, `interrupting`, `submitting`, `delivered`, `undeliverable`, `withdrawn`, `abandoned_at_teardown`); `pause` marks a `--pause` message |
| `inbox` | Notices to the Lead | `claim_session`, `delivered_at`, `acked_at` |
| `decisions` | Decisions waiting on or answered by the User, Lead or autonomy, and recorded User authority | `answer_actor` (`user`, `lead`, `autonomy`); unique (`project_id`, `origin`) |
| `actions` | crash-recoverable commands; `kind` is generated from `command` | `state` (`pending`, `done`, `failed`, `partial`) |
| `deliveries` | the latest PR observation per Task and member | unique (`task_id`, `repo`) |
| `goose_db_version` | goose's own | |

Every Project has a `members` row for each repository. Every Task has a `task_members` row for each selected repository. A repository Project uses a member whose path is `.`. `posse start` numbers a Task from `projects.next_seq` and stores the next value; an `after` prerequisite on a missing earlier Task counts as met. A Task whose teardown failed 10 times in 10 minutes starts no new teardown until the oldest failure ages out (#1775).

Filesystem paths hold config, preferences, knowledge and transient Task files. The database stores admitted Briefs, Reports and kept files. Profiles and Dispatch Rules stay in `config.toml`.

**Migrations.** Goose applies timestamped migrations to the existing `posse.db`. The C1 import ran once on 2026-12-20 and is no longer part of setup. A binary refuses a database from before the baseline, names its schema version, and lists the steps to start with an empty home. `posse update` refuses before it replaces the binary. When the daemon starts, it removes hook payloads that nothing reads from old `events` rows, then runs `VACUUM` if free pages are more than 16 MB and a quarter of the file.

**Rollback** to the release before the cutover. Activity after the cutover is lost:

    systemctl --user stop posse-daemon-<sha(home)[:12]>
    cp ~/.local/bin/posse.prev ~/.local/bin/posse
    rm -f <home>/posse.db <home>/posse.db-wal <home>/posse.db-shm
    cp <home>/archive/posse-<ts>.db <home>/posse.db && chmod 600 <home>/posse.db
    posse up    # in each Project folder

**C1 deletions.** The cutover removed 51 legacy tables, 25 old migrations, 8 upgrade files, the schema guard, migration checksums, and the old migration gate with its `posse update --force` flag.

## 10. Surface

**Commands.** `posse --help` lists 18 commands. The last three rows below are hidden integration commands and do not count toward those 18.

| Audience | Command | Purpose |
|---|---|---|
| User | `posse up` | Register a Project on first use and open its agent |
| Lead | `posse up --instructions [--replace --quote <text>]` | Set up the Lead in this agent and print its instructions |
| User | `posse down [--forget]` | Stop a Project; `--forget` also removes it from the registry |
| User | `posse update` | Install a release and refresh hooks and skills |
| Lead | `posse start <brief.md|->` | Admit a Task; use `-` to read the Brief from stdin |
| Lead | `posse send tN [--interrupt] <text> [--pause]` | Queue an instruction; `--interrupt` first stops the current turn, `--pause` keeps the Worker quiet until the next instruction |
| Lead | `posse status [tN]` | Tasks with postures, deliveries and open Decisions; with `tN`, one Task and its Brief, and with `--full` also the frozen plan |
| Lead | `posse inbox [--wait]` | Claim and print Notices |
| Lead | `posse decide <id> <answer> [--quote <text>] [--pause]` | Answer a Decision; `--pause` keeps a Worker told to stay parked quiet until the next instruction |
| Lead | `posse merge tN` | Merge under I1 and I5 |
| Lead | `posse close tN [--discard] [--quote <text>]` | Close a Task under I2 |
| Lead | `posse relaunch tN [--profile <p>]` | Restart the Worker in the same Sandbox |
| Lead | `posse config [show\|set\|unset] [preferences\|knowledge]` | Config keys, preferences and knowledge |
| Worker | `posse brief` | Print the Brief and the Worker protocol |
| Worker | `posse signal done\|ask\|fail` | Declarations (section 2) |
| Worker | `posse publish` | Push and open or reuse the PR (`pr` delivery) |
| Integration | `posse _event <source> <name>` | Hook, plugin and Herdr entry point |
| Integration | `posse _daemon` | The daemon |
| Integration | `posse _confine <spec> <command>` | Check the private `/tmp`, apply Landlock, then exec |
| Hidden | `posse _home [--set <path>]` | `install.sh` reads or saves the Posse data directory |
| Hidden | `posse _update-preflight` | `posse update` checks the downloaded binary before installation |
| Hidden | `posse _pi-lead --launched` | The Pi Lead loader gets the path to the Notice receiver |

`posse status` help names only commands the caller can run; Worker help may name `posse signal` or `posse brief`, never Lead commands.

Every agent-facing command prints TOON only. Human output exists only on `up`, `down` and `update`.

**Config keys (33).** Keys under `profiles.<name>`, `harness.<kind>` and `repositories.<member>` count once per key name.

| Area | Keys |
|---|---|
| Lead | `lead.harness`, `identity.name`, `identity.language`, `knowledge.enabled` |
| Skills (I4) | `skills.lead`, `skills.change`, `skills.review`, `skills.research` |
| Delivery | `delivery`, `target_branch`, `merge_method`, `delete_branch_on_merge`, `autonomy.merge` |
| Workspace Members | `repositories.<member>.forge`, `.target_branch`, `.delivery`, `.delete_branch_on_merge` |
| Workers | `max_workers`, `stall_after`, `idle_after`, `sandbox.setup`, `retention` |
| Profiles | `profiles.<name>.harness`, `.model`, `.effort`, `.args`, `.fallback` |
| Dispatch and harnesses | `dispatch_rules`, `dispatch.default`, `harness.<kind>.args` |

`posse up` lists obsolete keys in one warning and ignores them.

**Failure-code registry.** `internal/cli/failures.go` holds one table: code, invariant (`I1` to `I5`, or empty for a non-refusal), reason and way out. `cli.Fail(code, detail)` is the only constructor. A test in `internal/cli` walks the module's syntax trees and fails on an unregistered code, an unused code, or a refusal row without an invariant. The initial registry has 26 codes. The limit is 60.

| Code | Invariant | Way out |
|---|---|---|
| `merge_not_current` | I1 | Wait for the Worker's next `posse signal done` |
| `merge_head_mismatch` | I1 | The Worker runs `posse publish`, then `posse signal done` |
| `merge_checks_not_green` | I1 | Wait for checks, or send the Worker the failure |
| `merge_review_blocks` | I1 | Start a new Review Task after the fix |
| `merge_needs_approval` | I5 | Ask the User, then `posse decide <id> approve --quote` |
| `discard_needs_quote` | I2 | Ask the User, then repeat with `--quote` |
| `sandbox_exists` | I3 | Use the Task's existing Sandbox |
| `lead_exists` | I3 | Use the agent already open in this pane |
| `skills_unused` | I4 | Invoke the named skills, then repeat `posse signal done` |
| `usage`, `brief_invalid`, `config_invalid` | | Fix the named argument, field or key |
| `task_not_found`, `project_not_found`, `decision_not_found`, `decision_answered` | | Use the id `posse status` lists |
| `not_in_task`, `not_in_project` | | Run the command from a Worker pane or the Project root |
| `store_busy` | | Retry; another command holds the DB |
| `git_failed`, `gh_failed`, `herdr_unavailable`, `harness_unavailable` | | Fix the tool error quoted in the message, then retry |
| `systemd_unavailable`, `landlock_unavailable` | | Run on Linux with a user manager, or accept the degraded mode `posse up` reports |
| `update_failed` | | Follow the step `posse update` names; the archive is kept |

**Lead setup.** `posse up` checks only what the agent needs to open: a Herdr pane that is not a Worker's or another Project's Lead, and an installed agent. It uses no network and waits for no lock. The agent it opens then runs `posse up --instructions`, which prints one state:

| State | Meaning | Leaves when |
|---|---|---|
| `setting_up` | The agent is open and has not run the setup. `posse _context` prints it | The setup runs |
| `lead` | The agent holds the Project. An unreachable git server stays in this state and is listed under `unreachable` | The agent ends, `posse down`, or a takeover |
| `observer` | Another Lead is running. The agent can only read | That Lead ends, or a takeover |
| `blocked` | A named cause, such as a locked database or a broken config, stops the setup | The cause is gone and the setup runs again |

- **Rerun.** Running the setup again gives the same result, so it also serves a compaction and a fixed cause.
- **One Lead.** The setup holds the Lead lock, and one transaction writes the pane, workspace, session and takeover quote. Two agents that run it together leave one Lead and one observer.
- **Read-only.** The CLI refuses every changing command from an agent that is not the Lead. The instructions only explain it.
- **Takeover.** `--replace --quote "<User's words>"` stops the running Lead and records the quote. A User who types `posse up --replace` in a shell approves with that command: it needs no quote, it covers the Lead that runs at that moment, and it works once. The `lead_takeover` event marks it `approval: typed_command`, and a quote `approval: user_words`. Posse refuses the command without a quote when an agent runs it, or when it cannot tell.
- **After a Herdr restart.** The Lead's pane label or recorded session identifies the reopened agent, so a new pane id does not matter. The lock file names the Herdr server of the last setup. The daemon relaunches the Workers (section 8); a setup waits up to a minute for it.
- **Resume commands.** Each daemon pass reports a resume command for every Posse pane with a live agent. Herdr 0.9.2 and newer types that command into the pane after a restart, instead of its own `--resume`. The Lead pane runs `posse up --reopened`, which opens the recorded conversation with the Posse hooks and skills, never asks about an update, and refuses while the Project is down or parked. A Worker pane runs `true`, so only the daemon starts the Worker. Older Herdr resumes both by itself, and a Lead resumed that way has no hooks until the User runs `posse up`. Pi and OpenCode panes also keep Herdr's own resume when its integration holds the pane.
- **After a pane move.** Herdr gives a moved pane a new id, while its processes keep the old `HERDR_PANE_ID`. Posse finds the caller's pane by the pane shell that the process descends from, so a moved Lead or Worker keeps its role and another agent that names its pane id gains nothing. A moved Lead may share a workspace with another Project's Lead.
- **Down and parked.** Only a `posse up` run after `posse down` or parking reopens the Project. A Project whose folder is gone is parked once no Worker is active, and `posse` shows that the folder is gone.

This replaces the User-only restore of ADR 0035: an agent in the Project restores the Lead, and the daemon restores the Workers.

**Lead instructions outline (1,000 words or fewer).** One file, `internal/project/assets/lead.md`, replaces the composed text of `lead_instructions.go` (about 3,400 words today):

| Section | Words |
|---|---|
| Role, identity, language and form of address | 80 |
| The loop: write a Brief, `posse start`, end the turn; Posse wakes you | 120 |
| The 15 inbox kinds, one line each with its usual next command | 300 |
| Lead commands, one line each | 150 |
| The five refusals and the way out of each | 150 |
| The wake for this harness (one paragraph, chosen at launch) | 80 |
| Never: poll, sleep, run Worker commands, edit a Sandbox | 70 |
| Preferences, knowledge and handoff | 50 |

**Budget.** `internal/cli` 2,300 lines; `internal/config` 2,000 lines.

## 11. Package layout and line budget

`internal/app` (80,823 lines in 467 files) is replaced by packages that own one subject each. Dependencies point down the table: a package imports only packages listed below it.

| Package | Owns | Replaces | Budget |
|---|---|---|---|
| `cmd/posse` | `main` | `cmd/posse` | 100 |
| `internal/cli` | 18 commands listed in help, hidden integrations, arguments, human output of `up`, `down` and `update`, failure registry | `service.go`, `args.go`, `read.go`, `human_output.go`, `stats.go`, removed-vocabulary shims | 2,300 |
| `internal/project` | `up`, `down`, `update`, Project registry, preferences, knowledge, skill installation | `setup*`, `update*`, `doctor*`, `project_*`, `knowledge*`, `preferences*`, `skills*`, `lead*`, `internal/setup` | 3,800 |
| `internal/daemon` | lock, unit, ticker, inbox, Lead wake, message delivery, Notice rules | watch fleet, Notice delivery, `ingest*`, `handoff*` | 3,000 |
| `internal/delivery` | publish, PR watch, merge (I1, I5), refresh, local merge, Greenhouse reader, members | `pull_request*`, `pr_*`, `merge*`, `publish*`, `forge*`, `workspace_merge*`, `internal/greenhouse` | 5,500 |
| `internal/task` | start, launch, relaunch, send, Signals, event application, postures, actions, close | `tasks.go`, `launch_*`, `worker_tab*`, `queue*`, `intent*`, `recovery*`, `internal/runtime`, `internal/taskplan` | 6,000 |
| `internal/decision` | three Decision kinds | `decision*` | 900 |
| `internal/dispatch` | Profiles, Dispatch Rules, quota fallback, Profile statistics | `internal/dispatch`, `quota*`, `model_error*`, `internal/usage` | 1,800 |
| `internal/report` | Report, kept files, Review verdict | `research*`, `report_*`, `internal/research` | 600 |
| `internal/harness` | launch arguments, hook and plugin installation, event mapping, skill-use detection | `launch_identity_args.go`, `lead_pi_extension.ts`, `lead_opencode_plugin.js`, skill hooks | 2,000 |
| `internal/sandbox` | mirror, worktree, Landlock, scope, close sweep, caches | pool, containment, confinement, cleanup, `internal/confine`, `internal/execution`, `internal/prepare` | 4,000 |
| `internal/herdr` | sub-workspace, pane run, prompt, keys, close, get | `internal/herdr` (1,149), `herdr.go` | 1,100 |
| `internal/config` | 29 keys, TOML load, set and unset | `internal/config` (3,846), `config_cmd.go` | 2,000 |
| `internal/store` | schema, timestamped migrations, sqlc queries, transactions | `internal/store` (8,509 after C1, sqlc 2,113 of them) | 7,000 |
| `internal/axi` | TOON encoding | `internal/axi` (1,229) | 1,000 |
| `internal/fsutil` | atomic writes | `internal/atomicfile` | 100 |
| **Total** | | | **41,200** |

The #1618 module budgets add up to 27,800 lines. This layout gives each module about 1.5 times its budget, for edge cases learned in production, and stays under 42,000.

## Wave slices

Each slice is one Worker and one PR against `main`. Line figures are production Go. "Removes" counts deleted lines, tests excluded; the tests of deleted code go in the same PR. Each slice's E2E test runs the real user path in an isolated Herdr server and `POSSE_HOME`. Wave-end ceilings feed the W0 line ratchet:

| After | W1 (assumed) | W2 | W3 | W4a | W4b | W5 |
|---|---|---|---|---|---|---|
| Production lines at most | 103,000 | 90,000 | 82,000 | 62,000 | 55,000 | 42,000 |

### W2: Sandbox and confinement

**W2.1 Remove the Worker command guard.** Depends on W0. Removes about 4,000, adds 100 or fewer.
- Delete `guard*.go`, `worker_mode*`, `external_commands*`, `branch_author*`, the `_guard` hook installation for Claude Code and Codex, `internal/setup/assets/pi-worker-guard.ts`, and the copy of it that setup installs in Pi's extension directory.
- Done when an E2E Worker runs `git` and `herdr` commands that the guard refused before, and Landlock still blocks a write outside the Task's writable paths.

**W2.2 One `systemd --user` scope per Task.** Depends on W2.1. Removes about 2,900, adds 400 or fewer.
- Launch each Worker inside its scope (section 6) and stop the scope at teardown. Delete the containment file set.
- Done when a Worker's `setsid` background process dies at teardown, and no `posse` process is left behind.

**W2.3 Fresh worktree from a per-repository mirror.** Depends on W2.2. Removes about 3,000, adds 650 or fewer.
- Create mirrors and per-Task worktrees under `<home>/tasks/`, and point the Landlock writable set at them. Install the mirror `pre-push` hook and the `posse up` warning for an unprotected default branch (section 6). Delete the pool file set.
- Done when two Tasks of one repository start at the same time, the User repository's `.git` is unchanged byte for byte, the `packed-refs.lock` reproduction from #1498 passes, a Worker's `git push origin HEAD:<target>` is refused by the hook while its Task branch push succeeds, and `posse up` on an unprotected default branch prints the warning once.

**W2.4 Close sweep and shared caches.** Depends on W2.3. Removes about 6,000, adds 500 or fewer. Closes #1612.
- Teardown deletes the Task directory and per-Task harness state. Caches move to `<home>/cache/<harness>/` with fixed caps. Delete the cleanup file set except the discard bundle writer.
- Run a one-time sweep of the `harness-home` directories of torn-down Tasks.
- Done when a closed E2E Task leaves only its kept files, and the sweep frees the torn-down `harness-home` space.

**W2.5 Workspace members from their own mirrors.** Depends on W2.3. Removes about 600, adds 200 or fewer.
- Build one worktree per selected member and delete the workspace scope refusals in `workspace_sandbox.go`.
- Done when an E2E workspace Task changes two members and opens two PRs.

### W3: Daemon, events, inbox and action rows

**W3.1 One daemon per home.** Depends on W2.4. Removes about 2,400, adds 700 or fewer. Closes #1613.
- Add `posse _daemon`, its lock and its unit, started only by `posse up` and `posse update`. Move the Project watch pass into the ticker. Delete the watch fleet and `superviseWatchRuntimes`.
- Done when `posse down` of the last Project leaves no `posse` process, a `kill -9` of the daemon restarts it, and 7 idle Projects use under 1% of a core over 10 minutes.

**W3.2 `posse _event` and harness hooks.** Depends on W3.1. Removes about 1,500, adds 900 or fewer, plus TypeScript and JavaScript plugin assets.
- Add the `events` table, `posse _event`, and hook and plugin installation for the four harnesses. Reduce the Herdr plugin to pane exits.
- Delete status inference in `ingest.go`, `agent_observation.go`, `lead_claude_stop.go` and the separate skill hooks.
- Done when the live harness test of section 3 passes for Claude Code, Codex, Pi and OpenCode in an isolated Herdr server, with each harness's version recorded.

**W3.3 DB inbox and Lead wake.** Depends on W3.2. Removes about 3,500, adds 1,200 or fewer. Closes #1615 and #1616.
- Add the `inbox` table, `posse inbox [--wait]`, the wake per Lead harness and the fallback prompt.
- Delete receipts, leases and the old Notice delivery code in the app and store.
- Done when a Lead of each harness receives a Notice while idle, after a daemon restart, and after a Lead restart, each exactly once.

**W3.4 Action rows.** Depends on W3.2. Removes about 2,000, adds 600 or fewer. Closes #1443.
- Add the `actions` table. Teardown, relaunch, interrupt, merge and discard write their row first. The daemon attributes exits and resumes unfinished actions.
- Delete `intent*`, `recovery.go`, `orphan*` and the teardown Notices.
- Done when `posse close`, `posse relaunch` and `posse send --interrupt` raise no `task_exited`, a `kill -9` of the Worker raises exactly one, and a daemon killed mid-close finishes the close after restart.

**W3.5 Postures and the 15 Notice kinds.** Depends on W3.3 and W3.4. Removes about 1,500, adds 500 or fewer.
- Add `task.Postures`. The daemon raises only the 15 kinds of section 5. Delete the other Notice kinds and the output-hash stall detector.
- Done when E2E scenarios for stalled, idle without a report, approval wait, usage limit and exit each raise one Notice, and a 2-hour idle run raises none.

### W4a: State model and store

**W4a.1 Three stored states and open Signals.** Depends on W3.5. Removes about 4,500, adds 600 or fewer. Closes #1475, #1523 and #1575.
- Add a migration that maps the 13 states to `queued`, `active` and `closed` with `close_reason`. Add `posse signal done|ask|fail` with done facts and the I4-only refusal.
- Delete turn tokens, `queued_instructions_pending`, the transition map, `transitions` writes, `signal working|blocked` and the Signal gates of section 2.
- Done when a done with no PR, no commits or a dirty tree is recorded with its facts, and a done with an unused configured skill is refused with `skills_unused` and leaves a `done_refused` event.

**W4a.2 Remove the snapshot mirror.** Depends on W4a.1. Removes about 3,000, adds 50 or fewer.
- Delete `task.toml` and `project.toml` writing, `internal/store/snapshot.go`, the staleness tables and the rebuild path.
- Done when no file under `<home>/projects` is written on a state change, and `posse status` matches the DB.

**W4a.3 Remove dependency waits, budgets and model-error episodes.** Depends on W4a.1. Removes about 2,500, adds 200 or fewer. Closes #1617.
- Delete dependency waits, budget settings, `task_budget_usage`, `budget_crossings` and `model_error_episodes`. Quota fallback reads `usage_limit` events.
- Done when a queued `after:` Task whose dependency is discarded raises one `task_stuck`, and a usage limit on a Profile with `fallback` relaunches on the fallback.

**W4a.4 Three Decision kinds.** Depends on W4a.1. Removes about 1,500, adds 200 or fewer.
- Keep `merge`, `discard` and `question`. Move quota, recovery and orphan to section 8's paths. Delete the other kinds' code.
- Done when E2E covers merge approval, discard approval with a quote, a Worker question answered by the Lead, and an orphan that becomes a `discard` Decision.

**W4a.5 Plan revisions to Brief columns.** Depends on W4a.1. Removes about 2,500, adds 300 or fewer.
- Store the Brief's fields as `tasks` columns. Delete `internal/taskplan`, `task_plan_revisions` and the plan input migration.
- Done when a Task started from a Brief shows the same type, Profile, members, `after:` and `review_of:` in `posse status` as before.

**W4a.6 Store code down to the target tables.** Depends on W4a.2 to W4a.5. Removes about 9,000, adds 0.
- Delete store code, queries and readers of every table that section 9 does not list and no live code path uses. History stays in the cutover archive.
- Done when `internal/store` reads and writes only section 9 tables plus those that W4b removes, and the W0 tests pass.

### W4b: Delivery core

**W4b.1 Remove merge queue, freshness, stacked targets and stewardship.** Depends on W3.5. Removes about 2,500, adds 0. Closes #1398.
- Delete `merge_queue.go`, `pr_freshness.go`, `stacked_targets.go`, `branch_targets.go`, `pr_stewardship.go`, `pr_release.go` and the forge wrappers.
- Done when the E2E merge of a current PR still passes.

**W4b.2 PR watch with one request per repository.** Depends on W4b.1. Removes about 3,500, adds 900 or fewer. Closes #1462 and #1487.
- Rewrite the watch as section 7 describes, with one "checks failed" message per head for `pr` delivery. Delete `ci_loop.go`, `ci_flakes.go`, observation history and the old polling in `pull_request.go`.
- Done when an E2E PR with a failing check gives the Worker exactly one message for that head, and a PR merged on the forge closes its Task `merged`.

**W4b.3 Merge under I1 and I5, refresh, local and members.** Depends on W4b.2 and W4a.1. Removes about 2,500, adds 1,000 or fewer.
- Implement section 7's merge checks, the refresh message and the local merge. Merge workspace members in order, with a `partial` outcome. Delete the `workspace_merge.go` paths this replaces.
- Done when E2E proves that a moved head is not merged, a behind PR gets one refresh message, `local` delivery merges into the root, `greenhouse` delivery merges only at a ci-ready head, a two-member Task merges both members, and a done that turns green raises one `merge_ready` under each `autonomy.merge` value.

**W4b.4 Publish without gates.** Depends on W4b.2. Removes about 1,000, adds 100 or fewer.
- Reduce `posse publish` to push plus open or reuse. Delete its refusal sites, `pr_body_markers` and the `issue_links` checks that refuse.
- Done when a publish from a dirty branch succeeds and the done facts report the dirty tree.

### W5: Surface

**W5.1 Nineteen commands.** Depends on W4a.4 and W4b.3. Removes about 4,000, adds 300 or fewer.
- Rebuild the command table as section 10 lists it. Delete the removed commands and `removed_vocabulary.go`.
- Done when `posse --help` lists the 18 commands and the W0 core loop passes.

**W5.2 Twenty-nine config keys.** Depends on W5.1. Removes about 2,000, adds 100 or fewer.
- Reduce the schema to section 10's keys, with one warning for removed keys.
- Done when `posse config show` lists 29 key names and a config with removed keys starts with one warning.

**W5.3 Failure-code registry.** Depends on W5.1. Removes about 1,500, adds 300 or fewer.
- Add `internal/cli/failures.go` and its test. Replace every `axi.Failure` site with `cli.Fail`.
- Done when CI fails on an unregistered code and the registry has 60 codes or fewer.

**W5.4 Research Tasks only.** Depends on W5.1. Removes about 3,500, adds 100 or fewer.
- Delete the standalone research runner, `research_*`, `report_attachments.go` and `internal/research`. The Report is `report.md` plus listed files.
- Done when a Research Task's close keeps `report.md` and its listed files, and nothing else.

**W5.5 Lead instructions of 1,000 words or fewer.** Depends on W5.1. Removes about 1,000, adds 100 or fewer.
- Write `lead.md` per section 10 and shorten the `posse` platform skill to match the 18 commands. Delete the `lead_instructions.go` composition and the notification filter and handoff paths.
- Done when the Lead file has 1,000 words or fewer and the Lead E2E runs a Task from Brief to merge with it.

**W5.6 Architecture doc as the record.** Depends on W5.5. Removes 0 Go lines.
- Retire the superseded ADR records, link this document from `README.md`, and update the `CONTEXT.md` terms Pool, Watch, Signal, Notice, Teardown, Review Loop, Merge Queue and Steward.
- Done when no live doc names a removed command or config key.

### Cutover

**C1 New database and import.** Depends on every W4 and W5 slice. Removes about 6,000, adds 600 or fewer.
- Add the section 9 baseline migration and the importer that `posse update` runs. Delete the old migrations and their generated sqlc code.
- Done when an E2E home built at `2ba504b6` with open Tasks updates to the new release, keeps every open Task, PR and Decision, and archives the old DB read-only. Production lines are then 42,000 or fewer.

## Left to the slices

- **W3.2: live harness runs.** The live hook runs for Codex, Pi and OpenCode. This Task could not run them inside a Landlock-confined Worker without copying credentials.
- **W3.2: `StopFailure`.** Whether Claude Code's `StopFailure` fires on a real usage limit. If it does not, Claude Code joins Codex in the `usage_limit` degraded row.
- **W2.2: platforms.** Linux without a `systemd --user` manager and macOS keep the process-group fallback and run without Landlock. `posse up` reports the degraded mode once.
