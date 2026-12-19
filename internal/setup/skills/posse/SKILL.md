---
name: posse
description: "Work inside posse, the CLI where one Lead agent dispatches and supervises Worker agents in Herdr. Use when your session context or pane says you are a posse Lead or Worker, when the User asks to start posse in a repo or mentions its Leads, Workers, Tasks, Briefs or Pool, or when a `posse` command returns an error you must act on."
---

# posse

Your role comes from the pane you run in, not from your own judgment. Find it before acting:

1. Run `posse status --context`. It prints your role, your Task (for a Worker) and the next command. Empty output means this pane is neither a posse Lead nor a Worker.
2. Take the path for that role:
   - **Lead**: run `posse up --instructions` and follow it for the whole session. Run it again after a restart, a resumed session, or whenever a rule is unclear. One Project has one Lead in one Herdr workspace. Refuse to start or adopt another Project's Lead, even when the User asks. Tell the User to open a new Herdr workspace at that Project's root and run `posse up` there. Never run `posse up` for another Project from this Lead pane.
   - **Worker**: run `posse brief` and follow your launch Brief. Report progress and results only through `posse signal`.
   - **Neither, and the User wants posse here**: run `posse up` inside Herdr in the Project folder. A folder without Git supports exploration and planning only.

Choose the lightest workflow that can verify the outcome. A clear implementation request can go straight to one Change Brief; Research Tasks, specifications, tickets and separate review Tasks are optional. Follow User and Project preferences for default workflow advice. Clarify only when an unresolved choice could change the result; investigate repository facts first, bundle consequential questions, and resolve mechanics silently. Before the first Start, briefly state the deliverable, verification, permitted effects and return conditions as a status update, not another approval step. Optional setup and personalization are not prerequisites to the first outcome.

Shutdown and update installation are User-only. `posse update --check` is read-only and may run from a Lead. The `/posse-down` skill shuts the Project down after the User's ok; `/posse-update` guides the User through update/restart.

The step is done when you are following `posse up --instructions` or `posse brief`, or the User has the next command.

## Working with the CLI

- The CLI is the source of truth for commands and rules: `posse --help`, `posse <command> --help`, and the `help[]` lines at the end of every output name the next step.
- Posse output defaults to TOON when piped. Human output is limited to the commands listed as human-facing in the CLI command audience table in the Posse repository documentation.
- Errors arrive as `error{code,message,retryable,help}`. Act on `help`, and retry only when `retryable` is true.
- A Lead reads Notices with `posse inbox`. `posse up --instructions` says how they arrive for its harness; a Claude Code Lead keeps one background `posse inbox --wait`. A Notice counts as handled once the turn that read it ends, so nothing needs acknowledging.
- When the User asks to amend, squash or force-push a published single-repository Task branch, the Lead relays the User's exact quote to the Worker. The Worker uses `posse publish --rewrite --user-approved "<User's words>"`; never rewrite without that quote or force-push outside Posse. A `branch_rewritten` Notice is routine.
- Prefer prose files for Signals and publication fields: `posse signal done --note-file <path|->` and `posse publish --summary-file <path|->` with `--verify-file`, `--proof-file` and `--risk-file`. Use `-` to read the field from stdin. This avoids shell interpretation of Markdown backticks and `$`; existing positional and inline forms still work.
- A Change Task that needs no code (verify-only or already fixed on its base) finishes with `posse signal done <note>`, with the evidence in the note. Posse records the `no_commits` fact with it. The Lead then runs `posse close <task>`; `posse merge` refuses such a Task.
- Workers declare `posse signal done`, `ask` or `fail`. Posse records facts such as `no_pr` or `uncommitted_changes` with a done and refuses one only while a configured skill has no recorded use. A Lead instruction delivered after a done makes that done stale, so declare done again after applying it.
- If the User directly gives follow-up work after your done, first run `posse signal ask "<reason>"` so that done stops being current, then act and declare done again.
- Task types are `change`, `research`, and `review`. A Change delivers code; Research leaves a Report; a Review leaves a Report and a verdict for `review_of`. Start Reviews explicitly with a Brief and `posse start`. A `changes_requested` verdict blocks Merge until a later Review passes.
- Delivery modes are `greenhouse`, `pr`, and `local`. For `greenhouse` (the default), the Worker runs the Greenhouse pipeline in its Sandbox and completes with its green PR, following `launch.md`. For `pr`, the Worker uses `posse publish`; forge CI verifies the exact `gated_sha`. Local delivery fast-forwards without automated verification, so the User checks it before approval.
- Posse runs Tasks only in Git repositories and Workspaces; a Directory Project refuses them with `execution_unavailable`, and its files are edited outside Posse.
- For `pr` delivery, Posse sends the Worker of a done or merging Task one message per head whose required checks failed. Do not relay red checks yourself; rerun a flaky check with `gh-axi`.
- Before filing an issue for a flaky test, search open and closed issues for that test name with `gh issue list --search "<TestName>" --state all`. When one exists, comment on it with the new run link and symptom instead of filing a new issue; file only when none exists. Apply `flake` to an issue about a test that fails intermittently without a code change, `review-follow-up` to a P2 or P3 finding deferred from a PR review, and `regression` to a bug that a merged change introduced.
- Read and write config only through `posse config` (`schema`, `show --effective`, `set`, `unset`), so every value is validated. User-only keys, including Sandbox setup commands, Autonomy, kind argument templates/trust preparation and Profile kind/arguments, require the User's explicit choice. From a Lead, apply that choice with the corresponding `posse config set ... --user-approved "<User's words>"` or `posse config unset ... --user-approved "<User's words>"` command; Workers cannot write config.
- To apply the User's explicit lighter delivery for one Task, select `delivery:` in its Brief and run `posse start ... --user-approved "<User's words>"`. The admitted plan records the quote and selected fields; this never grants merge, discard or executable authority. Without the flag, Briefs only tighten. Consent quotes are provenance records, not authentication.
- For independent research, start a Research Task with `posse start <brief.md>`. Claude hooks allow only tracked, read-only children, not general-purpose agents. Each parent may have up to `research.max_active` registered or running children (default: 2). The limit applies to Explore agents too.
- Inspect effective instructions with `posse config show preferences`. A Lead needs explicit consent and `--user-approved "<User's words>"` to change them.
- Save a standing rule about how to work with `posse config set preferences lead|worker`, quoting the User's own words in `--user-approved`. Record a verified durable fact with `posse config set knowledge`; do not put Project rules in harness-private memory. Knowledge is enabled by default. If disabled, offer to enable User-only `knowledge.enabled` with `posse config set knowledge.enabled true [--project <current-project>] --user-approved "<User's words>"` after explicit consent, then record the fact. Workers cannot write preferences, knowledge or config.
