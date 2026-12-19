# posse v1 spec

Terms are defined in [CONTEXT.md](../CONTEXT.md). The architectural shape is recorded in [ADR 0001](adr/0001-cli-owns-mechanics-on-herdr-without-daemon.md).

## 1. Scope

The User talks to one Lead per Project. The Lead writes Briefs, dispatches Workers, reviews their results and asks the User only for decisions that are the User's. Everything mechanical is done by the `posse` CLI. Posse orchestrates Git repositories and Workspaces only; non-Git directories are edited directly outside Posse. `posse project add --directory` is refused. Legacy Directory Projects remain readable but cannot admit Tasks; their existing Tasks remain readable and can be torn down, without automatic conversion to Git. Greenhouse delivery lets the Worker run the Greenhouse pipeline and return its green PR. PR delivery uses forge CI at the exact `gated_sha`; local delivery fast-forwards without automated verification and leaves checking to the User. All modes refuse `branch_moved`. Legacy command Gate config is ignored with a warning, and `posse config set`/`unset` reject its removed keys.

In v1:

- Runtime: Herdr only (protocol 22 or newer).
- Workers: any agent kind Herdr recognizes. Built-in kind defaults exist for `claude`, `codex` and `pi`; other kinds run with User-supplied kind config.
- Task types: `change`, `research`, `review`. Reviews are explicit Tasks with `review_of` and a typed verdict.
- Delivery modes: `greenhouse` (default), `pr`, `local` (section 25).
- Implementation: Go, shipped as one static binary `posse` ([ADR 0002](adr/0002-go-single-binary.md)).

Out of v1: other runtimes, remote machines, coordination across Projects, quota-based routing, per-Worker-type Identity, `paths` matching in Dispatch Rules. Capacity queue admission, caller-driven refill, queued cancellation and restart recovery, typed local Task prerequisites, and GitHub ticket blocker checks are implemented as described in [ADR 0010](adr/0010-posse-queues-tasks-and-dependencies.md). A Task remains queued with a visible wait reason until its prerequisites, ticket blockers and Worker capacity permit normal spawn-intent dispatch. If a prerequisite fails, is lost or is torn down without satisfying its milestone, reconciliation raises a Decision on the queued Task to cancel it or drop that prerequisite and run. Applying the latter records a new plan revision before dispatch. Core users should check ticket blockers manually while GitHub cannot provide a complete result.

### 1.1 Workflow boundary

Posse is a thin dispatch-control layer, not a required development lifecycle. It has three frames: **Plan -> tickets**, **Implement** (one Worker per ticket, category or pattern in its own Sandbox), and **Review**. **Ship** is Git delivery afterward: publish/PR, CI and merge, not a fourth frame or production rollout.

The default direct path is one unconfigured `pi` or `claude` Worker that discovers, plans and codes by itself. The selected delivery mode and merge authority still apply. Workers stay in their Task Sandboxes; Merge requires User approval or `autonomy.merge`. An outstanding `changes_requested` Review verdict blocks Merge under every delivery mode.

The direct path starts one Worker from a Brief. Research Tasks, specifications, tickets and separate Review Tasks remain optional. The Lead can organize larger efforts through its own instructions and Task dependencies, but Posse does not impose a staged workflow lifecycle.

Config files that still define `workflows.<name>.stages` fail validation with a removal note. New Briefs that use `workflow:`, `workflow_run:` or `stage:` fail with the same notice. Historical plans retain their stored workflow data so existing Tasks and Posse homes continue to open. [ADR 0027](adr/0027-thin-core-and-user-owned-workflow-profiles.md) records the former design and is superseded by [ADR 0026](adr/0026-functional-vocabulary.md).

Section 25 describes delivery ownership and completion.



### Glossary and upgrade

[CONTEXT.md](../CONTEXT.md) is the canonical glossary. Worker (formerly Rider) names a delegated agent; Change Task (formerly Ship Task) changes the Project; Research Task (formerly Scout Task) produces a Report. The Pool (formerly Remuda) holds reusable Sandboxes (formerly Mounts). A Sandbox is a per-Task git worktree with per-Task process containment, not a security sandbox; a Workspace Sandbox contains selected Members' worktrees. Watch (formerly Lookout) observes and delivers Notices. Merge (formerly Land) integrates a change according to Delivery Mode; Orphan (formerly Leftover) is work beyond the merged revision.

[ADR 0026](adr/0026-functional-vocabulary.md) records the full command, flag and config mapping. Old input is rejected with its replacement, not accepted as an alias. Existing 0.14 homes upgrade automatically, including config, Task types/states and Notice kinds. IDs, open PRs, immutable evidence and existing worktree locations remain intact. Existing preference files remain data sources. New Projects use the layout below; legacy Pool directories stay in place.

`posse merge <task>` records the heads the current done declared without merging. `posse merge <task> --execute` merges exactly those heads, with the same Review and User approval or Autonomy requirements.

## 2. Components

```text
 User ──chat──► Lead (agent in a Herdr pane)
                  │ calls
                  ▼
 ┌──────────────────────── posse CLI (Go, TOON) ─────────────────────────┐
 │ config · dispatch · state machine · reconcile · merging · notices     │
 │ herdr adapter (the only module that talks to Herdr)                   │
 └──────┬───────────────────────────┬──────────────────────────┬─────────┘
        │ ~/.posse/posse.db         │ Herdr socket API         │ git, gh            
        │ (SQLite WAL)              ▼                          │
        │               Herdr server ── plugin event hook ──► posse _event
        │                           │
        │                           ▼
        │          Worker panes (one tab of the Lead's workspace + worktree per Task)
        │                           │ calls
        └────────── posse signal ◄──┘
```

- **`posse` CLI**: every command is short-lived. Each call opens the DB, runs a cheap reconcile for the Project it touches, does its work and exits.
- **Herdr adapter**: the single module that calls Herdr. It checks protocol compatibility once per process and maps Herdr errors to `posse` error codes.
- **Herdr plugin** (`posse-herdr`): records pane and workspace exits through `posse _event herdr`. Harness hooks report turns, approvals, errors, and skill use.
- **Lead instructions**: composed once for `posse lead` and Lead startup/restart. Bundled workflow guidance, User/Project preferences and enabled knowledge precede generated runtime obligations; Identity applies to User communication only.
- **Worker protocol**: generated by `posse start` and prepended to every Brief, followed by the frozen Worker preferences and enabled knowledge.

## 3. Home layout

Posse keeps its data in one folder, the posse home. Every process resolves it the same way:

1. `POSSE_HOME`, when set.
2. Otherwise the folder named in the home pointer file, `$XDG_CONFIG_HOME/posse/home` (`~/.config/posse/home` when `XDG_CONFIG_HOME` is unset or relative). The installer writes it when the User picks a folder other than `~/.posse`.
3. Otherwise `~/.posse`.

The pointer holds one absolute path to an existing folder. Posse refuses a pointer it cannot read or validate rather than fall back to another home. Hooks, the Herdr plugin and launched sessions resolve the pointer themselves, so a custom folder needs no shell export and no Herdr restart. The examples below use `~/.posse`. Nothing is written into Project repositories.

```text
~/.posse/
  config.toml                 global config
  projects.md                 generated fleet view for the User; never edited
  posse.db                    all Projects' state
  preferences/
    lead.md                   User Lead preferences (optional)
    worker.md                  User Worker preferences (optional)
  playbook/                   deprecated, still-read compatibility paths
    lead.md
    worker.md
  knowledge/                  User knowledge entries (optional, ADR 0032)
    <id>.md
    archive/<id>.<date>.md    curated-out entries; never loaded
  pool/<name>/sandbox-<n>/      the Project's Pool (section 12)
  scratch/<name>/<task-id>/      temporary files owned by one Task
  projects/<name>/
    config.toml               Project override
    handoff.md                one pending conversation handoff, if any
    handoff-archive/           consumed handoffs with provenance
    preferences/
      lead.md                 Project Lead preferences (optional)
      worker.md                Project Worker preferences (optional)
    playbook/                 deprecated, still-read compatibility paths
      lead.md
      worker.md
    knowledge/                Project knowledge entries (optional, ADR 0032)
    tasks/<task-id>/
      brief.md                as written by the Lead
      launch.md               Worker protocol + Brief, as delivered
      report.md               Research/Review Report (copied in by posse)
      findings.toon           latest Worker findings, when any
      discard/*.bundle        approved discarded branch tips, until artifact retention expires
```

`projects.md` is regenerated after every state-changing command. It starts with `<!-- generated by posse; edit config.toml instead -->` and has one section per Project: name, path, kind, effective Delivery Mode, Autonomy, Lead status, open Tasks by state, open Notices, last activity.

**Preferences (ADR 0013).** The optional Markdown files above are empty by default. For each role, Posse loads User sources before Project sources with visible path headers; a Project preference can refine or replace default/User workflow advice. New files under `preferences/` load after their legacy `playbook/` counterpart. Legacy content is never moved or overwritten implicitly. Preferences can change judgment-only workflow advice, but cannot grant authority, bypass evidence or override generated runtime obligations. Worker preferences remain subordinate to the Brief and Worker protocol. A Workspace Project uses its Project layer for the whole Workspace. `posse preferences show [--project <name>]` prints effective content and sources; `posse preferences path <lead|worker> [--project <name>]` prints canonical and legacy paths; `posse preferences set <lead|worker> --file <file> [--project <name>]` writes the canonical path atomically. `posse preferences move <lead|worker> [--project <name>]` explicitly moves a legacy file and refuses to overwrite an existing destination. A Lead write requires `--user-approved "<User's words>"` after explicit User consent, which Posse records; Workers cannot write preferences. Without `--project`, the current registered Project is selected when applicable, otherwise the User layer is used. Formerly: `posse playbook show|path|set`; those commands now fail and name `posse preferences` as their replacement. `posse doctor` warns when effective preference content exceeds approximately 4 KiB. There is no preference-specific hard limit; Lead startup still refuses complete instructions above the existing 30,000-byte budget without truncation.

**Knowledge (ADR 0032).** Curated facts and lessons with provenance, separate from preferences. `knowledge.enabled` (User-only, default `true`) gates everything: a missing key enables knowledge; while explicitly false, knowledge files are ignored, Lead instructions and Worker launches are unchanged and writes fail with `knowledge_disabled`. Each entry is one Markdown file named `<id>.md` whose front matter holds `source` (`user`, `ref:<reference>`, or `report:<task>`; `report:<project>/<task>` in the User layer), `verified` (YYYY-MM-DD), `load` (`always` or `on-demand`) and, for on-demand entries, `when`. A report source must name an existing Task Report; `task:` and `pr:` sources are refused because live Task, Decision and PR state stays in the database. Unknown front matter keys make an entry invalid. User entries load before Project entries, and a Project entry replaces a User entry with the same ID; a Workspace Project's knowledge applies to every Member. Lead instructions put knowledge after preferences and before runtime obligations, under a boundary stating that knowledge cannot answer Decisions, grant authority or Autonomy, or run commands. Always-loaded entries carry their source and verification date; on-demand entries appear as an index line and load with `posse knowledge show <id> [--project <name>]`, which Workers may run. Invalid entries are named, not loaded. New Tasks freeze knowledge into the admitted plan and `launch.md` after preferences; relaunch keeps the snapshot. `knowledge.budget_bytes` (default 8192) bounds each role's rendered preferences plus the rendered knowledge section: `posse knowledge set` refuses with `knowledge_over_budget` when a write would leave the total over budget and larger than before, so the writer curates first by consolidating, archiving stale or low-use entries, or making conditional entries on-demand. Preferences count but are never evicted, and loading never truncates. `posse knowledge archive <id> --reason <why>` moves an entry to `knowledge/archive/<id>.<date>.md` with its provenance plus `archived` and `archive_reason`; archived entries never load. Users and Leads write knowledge by default; Workers cannot. Posse never edits repository `AGENTS.md` or `CLAUDE.md` files. `posse doctor` warns about invalid entries and over-budget startup context.

**Conversation handoff (G03).** When the User asks to preserve conversation-only state before replacing a Lead or changing harness, the Lead writes a curated Markdown file and runs `posse handoff write --file <file.md>` from the Project. Posse records the current Lead harness/session and a generation in the bounded `<POSSE_HOME>/projects/<name>/handoff.md` file. It refuses a second write while one note is pending. The next Lead startup adds the note to its instructions and archives it under `handoff-archive/`; later starts do not reload it. A malformed, oversized or unarchivable note produces an actionable startup warning and does not prevent the Lead from starting. Keep open User questions, exact quotes, accepted-but-unrecorded decisions, next steps and plan pointers in the handoff. Do not duplicate Tasks, Decisions, Notices, Reports or PRs. Preferences hold standing guidance. Knowledge holds durable Project facts and lessons and retains its startup-budget checks. Conversation handoff is separate from the Pi/OpenCode Notice-delivery protocol described below.

## 4. Configuration

TOML. The effective config of a Project is the global file with the Project file merged over it: scalars and tables override key by key; `[[dispatch]]` lists concatenate with Project rules first. `defaults.delivery` selects `greenhouse`, `pr`, or `local`; a Brief selects `delivery:` (section 25). Planned workflow-profile overrides replace a named profile as a whole (ADR 0027), not by concatenating stages.

```toml
# ~/.posse/config.toml
[identity.lead]
name = "Lead"             # Lead identity in the User-facing conversation; Herdr shows Lead:<project>
persona = "Direct, brief, outcome first."
language = "vi"              # language the Lead uses with the User
address_user = "anh"

[identity.worker]
display_prefix = "worker"     # Deprecated; retained without effect

[lead]
kind = "claude"              # default harness for `posse up`; a Project file may override it

[lead.profiles]              # optional: which Profile the Lead uses per kind (model, effort, args)
claude = "lead-claude"
codex = "lead-codex"

[defaults]
max_workers = 4
dispatch_inheritance = "kind" # kind | lead_profile; compatibility default is kind-only
stall_after = "20m"
auto_teardown = "finished"  # finished (merged, or reported and its Notice acked) | merged | never
recovery_attempts = 3        # relaunch budget per Worker during a `posse up --all` restore (section 17)
recovery_backoff = "5s"      # doubles between failures, capped at one minute
pr_poll = "2m"               # how often PR state is refreshed while a Task is merging
idle_after = "3m"            # a working Task whose last turn ended this long ago with no Signal raises task_stuck
delivery = "greenhouse"     # greenhouse | pr | local; without an origin a repo Project uses local
merge_method = "squash"      # pr: squash | merge | rebase
forge = "auto"              # auto (from remote) | github | gitlab
target_branch = "staging"   # optional PR/MR target; unset uses each Project/member default
delete_branch_on_merge = true # false keeps merged Task branches locally and on origin; frozen at admission (section 15)

[budget]                     # Project token limits; zero disables each limit
daily_tokens = 0              # Daily Project limit, reset at host-local midnight
task_tokens = 0               # Default per-Task limit; Brief budget_tokens overrides it

[pool]
clean = "warm"               # warm (keep ignored files) | pristine (git clean -fdx)
setup = []                   # commands run in a Sandbox after it is acquired, e.g. ["pnpm install --frozen-lockfile"]
keep_idle = 4                # idle Sandboxes kept per Project; 0 disables warm Sandbox retention

[retention]
task_artifacts = "2160h"     # retain Reports, Task attachments and approved discard-tip bundles for 90 days

[research]                   # bounded read-only native research children (section 26)
native = "tracked"           # tracked | off; User-only
max_active = 2               # registered or running children per parent (the Lead or one Task)
max_result_bytes = 262144    # longer results are truncated and marked
max_output_bytes = 8388608   # a process-launched child's event stream beyond this is stopped
timeout = "30m"              # a process-launched child running longer is stopped

[worker_go_cache]            # User config only; bounds the shared Worker GOCACHE (section 12)
max_size = "8GiB"            # trim least-recently-used entries once usage reaches this
min_age = "6h"               # never trim entries used more recently; at least 2h
interval = "1h"              # minimum time between trims

[sandbox]                    # User config only
confine = "auto"             # confine Worker writes with Landlock ABI 3+; strict refuses launches it cannot confine

[up]                         # User config only; User-only
projects = ["posse", "clouddbv1"] # Projects `posse up --all` restores; unset restores every Project that is not down (section 17)

[kinds.claude]
auto_approve_args = ["--dangerously-skip-permissions"]
lead_auto_approve = true     # default; set false to keep Claude's approval prompts
model_args = ["--model", "{model}"]
effort_args = ["--effort", "{effort}"]
resume_args = ["--resume", "{session}"]
system_prompt_args = ["--append-system-prompt-file", "{file}"]  # Lead instructions; {file} or {text} (complete, whitespace-preserving text)
prepare = "claude-trust"     # built-in pre-launch step, see section 13
notice_delivery = "watch"  # how Notices reach the Lead, see section 9
background_commands = true   # can run a background command and be re-invoked when it exits
steer = true                 # safe to submit messages while the Worker is working
interrupt_keys = ["ctrl+c"]  # Herdr logical keys that abort a running turn

[kinds.codex]
auto_approve_args = ["--dangerously-bypass-approvals-and-sandbox"]
lead_auto_approve = true     # default; set false to keep Codex's approval prompts
model_args = ["-m", "{model}"]
effort_args = ["-c", "model_reasoning_effort={effort}"]
resume_args = ["resume", "{session}"]
system_prompt_args = ["-c", "developer_instructions={text}"] # {text} is TOML-quoted for Codex
lead_args = ["--sandbox", "danger-full-access"]  # every Lead of this kind; posse needs the posse home
prepare = "codex-trust"
notice_delivery = "codex-queue"
steer = true
interrupt_keys = ["esc"]

[kinds.pi]
model_args = ["--model", "{model}"]
effort_args = ["--thinking", "{effort}"]
resume_args = ["--session", "{session}"]
system_prompt_args = ["--append-system-prompt", "{file}"]
notice_delivery = "pi-extension"
steer = true
interrupt_keys = ["esc"]

[kinds.opencode]
auto_approve_args = ["--auto"]     # Workers and, by default, Leads; set lead_auto_approve = false to opt out
lead_auto_approve = true
model_args = ["--model", "{model}"]  # provider/model
resume_args = ["--session", "{session}"]
notice_delivery = "opencode-plugin"
interrupt_keys = ["esc"]
# No TUI effort flag, prepare step, or mid-turn Worker steering (OpenCode 1.18.32).

[profiles.deep]
kind = "claude"
model = "opus"
effort = "high"
args = []
# attribution = true keeps the agent's co-author trailer and PR attribution
fallback = "fast"  # relaunch with this Profile when the quota runs out (section 17)

[profiles.fast]
kind = "codex"
model = "gpt-5-codex"
effort = "medium"

[profiles.review]
kind = "codex"
effort = "high"

[profiles.lead-claude]
kind = "claude"
model = "opus"

[profiles.lead-codex]
kind = "codex"
model = "gpt-6-luna"
effort = "xhigh"

[[dispatch]]
type = "review"
use = "review"

[[dispatch]]
when = "UI, CSS and frontend components"
use = "fast"

[[dispatch]]
when = "architecture changes, tricky concurrency"
use = "deep"

[dispatch.default]
use = "deep"
```

```toml
# ~/.posse/projects/<name>/config.toml
[defaults]
delivery = "pr"
forge = "gitlab"             # optional explicit override for this Project

[repositories.worker]        # workspace Projects only: one table per member (section 24)
delivery = "local"          # local | pr | greenhouse; Members with an origin use the PR path
target_branch = "staging"    # optional per-member PR/MR target; overrides defaults.target_branch
forge = "github"             # optional per-member override
delete_branch_on_merge = false # optional; overrides defaults.delete_branch_on_merge

[autonomy]
yolo = false                 # shorthand: sets review = "lead" and merge = "auto"
review = "ask"               # ask | lead; findings disposition, not review evidence
merge = "ask"                 # ask | auto
```

Rules:

- **Identity affects presentation, not authority or machine identity.** The Lead's name, persona and form of address shape messages to the User only. `identity.lead.language` applies to User messages only. Briefs, `posse send` instructions, reviews, decisions, Reports, commit messages, Signal notes and summaries, and other evidence are always in neutral English ([ADR 0037](adr/0037-worker-facing-artifacts-are-english-and-long-instructions-are-files.md)). User quotations remain exact. Code identifiers, machine keys, Task IDs, issue numbers, branch refs, CLI commands, config keys and file paths remain unchanged, and the Lead's persona stays out of artifacts. Changing any Identity field leaves artifacts unchanged.
- `autonomy` is valid only in a Project file. In the global file it is a config error.
- A Brief may tighten Delivery Mode (`local` < `pr` < `greenhouse`) or Autonomy. A scoped User choice recorded by `posse start --user-approved "<User's words>"` may lighten the Brief's explicit delivery preference. It does not grant review-decision, merge, discard or executable authority; Autonomy still only tightens.
- `posse` validates the effective config on every call and refuses with `config_invalid` naming the file, key and reason.
- The built-in kind defaults above can be overridden but not removed; an unknown kind with no `[kinds.<kind>]` table runs with no extra args, `steer = false`, and no interrupt key sequence. `kinds.<kind>.disabled = true` prevents selecting that kind for new Worker dispatch only. It does not remove the kind's launch configuration, block an existing Lead, or affect historical Task readers and frozen relaunches.
- `defaults.max_workers` and `defaults.recovery_attempts` must stay positive. `pool.keep_idle = 0` is valid and retains no idle Sandboxes.
- The Lead workspace label is `Lead:<project>`. Repository Workers open as unfocused linked worktree child workspaces of the Lead, with native workspace labels and pane identity; Workspace Project Workers remain unfocused `<name>` tabs in the Lead workspace. Git worktree registration and locking remain unchanged. Existing linked-child Tasks retain their grouping, and legacy tab Tasks remain tab-scoped; recovery and relaunch preserve the appropriate layout. Posse never renames a User tab or workspace ([ADR 0039](adr/0039-repository-workers-open-as-herdr-worktree-children.md)).
- A Profile's `model` and `effort` reach the agent only through the kind's `model_args` and `effort_args` templates; a kind without a template for a set value is a `config_invalid` error naming the Profile.
- A Profile's `fallback` names another Profile. It must exist, and following fallbacks from any Profile must end without returning to it; otherwise `config_invalid` names the Profile. See Quota fallback in section 17.
- `[pool] setup`, `[autonomy]`, `notify.command`, kind argument templates (`auto_approve_args`, `model_args`, `effort_args`, `resume_args`, `system_prompt_args`, `lead_args`), kind trust preparation (`prepare`), `lead_auto_approve`, and Profile `kind`, `args` and `attribution` are User-only. `posse config set|unset` requires a registered Lead to pass `--user-approved "<User's words>"` with a non-blank quote. The Lead records the quote, key, action, set value and Project ID in `config_approvals` (global changes are attributed to its Project). A Worker cannot write any key, even with the flag. Pane bindings in the current process and its ancestors recognize registered native Worker and Lead children. An unbound pane or recognized agent environment/process is not the User and cannot write protected settings or answer Decisions. A plain User shell needs no quote; an unbound Herdr pane must first be observed without an agent. Missing or unavailable pane evidence does not prove it is a shell.
- These checks are cooperative same-user safeguards, not authentication. Environment/process hints and a consent quote can be forged by a process with the User's OS permissions; absence of a binding does not prove a human is present. The quote records provenance, not authenticated consent. Isolated test homes do not inherit parent actor hints across their home boundary.
- `posse config show --effective` includes effective values and per-key `sources`: built-in defaults, global config or Project config. Project scalar aliases resolve to canonical keys, concatenated Dispatch Rules list both contributing files, and derived yolo grants name the yolo source. `posse doctor` shows the selected implicit-dispatch policy and disabled kinds, plus separate active Worker, tracked native-child and parked-resource counts per Project. The native-child count is the Project's registered and running research attempts (section 26); it never includes unregistered harness subprocesses. Parked resources are held Sandboxes whose Tasks are outside active execution states.
- Config is written through `posse config set|unset`, which validate against the schema, write atomically and keep comments. `posse config schema` prints every key with its type, allowed values, default, meaning and whether it is `user_only`.
- Claude, codex and OpenCode Leads get their kind's `auto_approve_args` by default, including after restart. Set `kinds.<kind>.lead_auto_approve = false` to keep that harness's approval prompts; Profile `args` may still add flags. This changes only harness permissions, not Posse autonomy: review and merging decisions remain governed by `[autonomy]`. Pi is unchanged because it has no permission system. A Lead also gets `lead_args`: codex's default `workspace-write` sandbox cannot write the posse home (SQLite in WAL mode needs write access even to read), the Sandboxes or the agents' trust files, so it also runs with `--sandbox danger-full-access`.
- Agent attribution is off by default. Claude Leads and Workers start with `--settings '{"attribution":{"commit":"","pr":""},"includeCoAuthoredBy":false}'` placed before Profile `args`, so a Profile's own `--settings` replaces it. A legacy Merge push first reads the trailers of commits above the Task base and `origin/<target>` and refuses with `agent_attribution_refused`, listing each commit, when a `Co-authored-by`, `Assisted-by` or `Generated-by` trailer names an agent (Claude, Codex, Copilot, Gemini and similar, or an Anthropic or OpenAI email domain). Posse never rewrites history; the Worker rewords its commits. A Profile with `attribution = true` (User-only) keeps Claude's attribution and skips the check for Tasks admitted on it.
- Codex Workers start and relaunch with `--disable memories`. Codex's asynchronous memory-consolidation thread can inherit the Worker pane and issue a Signal outside the assigned Task. Suppressing memory generation prevents that trigger; it does not provide general filesystem containment or authenticate model claims about User intent. Lead launches are unchanged. Genuine Lead instructions still resume the root Worker through normal delivery.
- `notice_delivery = "watch"` requires `background_commands = true` for kinds other than Claude. A Claude Lead keeps one background `posse inbox --wait` in its local interactive session; the command waits without model turns and returns its batch when a Notice arrives.
- `[notify] command = "<command>"` runs the User-configured command with a JSON array of User-actionable Notice objects on stdin. It uses the same reporting rule as lowkey mode, including `merge_ready` only when `autonomy.merge = "ask"`. Posse runs the command asynchronously with a five-second timeout; failures and timeouts are logged and do not delay Notice delivery. `notify.command` is User-only. `posse config schema` describes the key.
- `[lowkey] lead = true` enables lowkey mode for the Lead (default `false`). It is a reporting preference, not an autonomy grant; `posse config set lowkey.lead true` turns it on. Every `posse` response carries its current state and reporting rule, so a running Lead switches without restarting.

## 5. State (SQLite)

The schema sketch below uses current domain names. Published SQL identifiers remain unchanged for compatibility, including `mounts`, `mount_id`, `landing_mode`, `autonomy_land`, `landed_ref`, `lookout_*`, `completed_rider_busy` and `ship_task_id`; see ADR 0026.

WAL mode, `synchronous = NORMAL`, `busy_timeout = 5000`. Commits do not fsync; the WAL is synced at checkpoints. A process crash loses nothing, and the database stays consistent after any crash, but an OS crash or power loss can roll back the last commits. After such a rollback, interrupted intents are recovered again and the lost detector may fire again. Opening a store whose applied migrations and checksums match the build skips the migration lock. Every state transition is one transaction that checks the expected prior state (compare and set) and inserts a `transitions` row.

```sql
projects(
  id INTEGER PRIMARY KEY, name TEXT UNIQUE, root TEXT UNIQUE,      -- repo/workspace root, or explicitly registered directory root
  default_branch TEXT,               -- repo Projects; empty for a workspace
  kind TEXT,                         -- repo | workspace | directory (section 24)
  herdr_workspace_id TEXT,
  lead_pane_id TEXT, lead_label TEXT, lead_launches INTEGER,
  status TEXT,                                                    -- active | missing (repository moved)
  down_at INTEGER,                                                -- set by `posse down`, cleared by `posse up` (section 16)
  created_at INTEGER, last_activity_at INTEGER)

tasks(
  id INTEGER PRIMARY KEY, project_id INTEGER, seq INTEGER,          -- display id t<seq>
  type TEXT,                         -- change | research | review
  reviews_task_id INTEGER,           -- review only
  title TEXT, state TEXT, profile TEXT, dispatch_rule TEXT,
  delivery TEXT, autonomy_review TEXT, autonomy_merge TEXT,
  branch TEXT, base_ref TEXT, target_branch TEXT, worktree_path TEXT, sandbox_id INTEGER,
  launches INTEGER,                  -- agent launches, for unique agent names
  gated_sha TEXT,                    -- exact merge pin; the only commit --execute may merge
  idle_since INTEGER,                -- when Herdr last reported this Worker idle without a Signal
  agent_status TEXT,                 -- observed Herdr agent status, or no_pane / no_agent; display only
  agent_status_since INTEGER,        -- when Posse first observed that status
  herdr_workspace_id TEXT, pane_id TEXT, pane_label TEXT, agent_name TEXT,
  agent_session TEXT,                -- from Herdr, for resume
  agent_session_kind TEXT,           -- harness owner; empty legacy values are not resumed
  pr_url TEXT, merged_ref TEXT,
  last_output_hash TEXT, last_progress_at INTEGER,
  created_at INTEGER, updated_at INTEGER,
  UNIQUE(project_id, seq))

task_launch_identities(
  task_id INTEGER, launch_number INTEGER, profile_name TEXT,
  configured_model TEXT, model_known BOOLEAN,
  PRIMARY KEY(task_id, launch_number))
  -- one immutable configured launch identity per Task launch; missing rows mean unknown history

review_targets(task_id INTEGER, repository TEXT, commit_sha TEXT, PRIMARY KEY(task_id, repository))
  -- the Change revision a Review Task is bound to at admission; insert-only
review_verdicts(
  task_id INTEGER PRIMARY KEY, signal_id INTEGER, verdict TEXT,    -- pass | changes_requested | inconclusive
  report_sha256 TEXT, targets_json TEXT,                           -- copy of the bound review_targets
  launch_number INTEGER, profile_name TEXT, configured_model TEXT, model_known BOOLEAN,
  created_at INTEGER)
  -- one immutable verdict per Review Task, written in the transaction of its done Signal

sandboxes(
  id INTEGER PRIMARY KEY, project_id INTEGER, n INTEGER, path TEXT UNIQUE,
  state TEXT,                        -- idle | held | releasing | broken
  task_id INTEGER, acquired_at INTEGER, released_at INTEGER,
  UNIQUE(project_id, n))

intents(id, task_id, command, step, data_json, started_at, updated_at)
  -- one row per multi-step command in flight (start, merge --execute, teardown, relaunch); section 17

transitions(id, task_id, from_state, to_state, source, note, at)
  -- source: worker | herdr | cli | lead | user

signals(id, task_id, verb, note, data_json, at)
notices(id, project_id, task_id, kind, summary, data_json,
        created_at, delivered_at, claimed_at, claim_session, acked_at)
  -- the Lead inbox: claimed_at and claim_session record the claim, acked_at when a Lead turn saw it
decisions(id, project_id, task_id, origin, question, options_json,
          answer, user_quote, created_at, answered_at, kind, task_launches, obsolete_at, obsolete_reason)
  -- unique(project_id, origin); at most one pending recovery Decision per Task
decision_notice_cursors(project_id, last_notice_id)  -- Notices evaluated for Decisions
messages(id, task_id, body, created_at, delivered_at, status)   -- Lead → Worker
events(id, received_at, kind, pane_id, data_json)               -- raw ingest journal
approvals(id, task_id, action, user_quote, at)                  -- merges and discards
config_approvals(id, project_id, key, action, value, user_quote, at)  -- Lead's quoted User approvals for config set/unset; value null on unset
pr_observations(id, task_id, repo, pr_url, head_sha, state, checks, review, mergeable, observed_at, confirmed_at)
  -- a changed state inserts a row; an unchanged poll only updates confirmed_at
project_repos(id, project_id, name, path, default_branch, status, origin_host)  -- saved workspace members; status active | missing
task_repos(id, task_id, repo, worktree_path, base_ref, target_branch, delivery, state, gated_sha, pr_url, merged_ref)
  -- one row per member a workspace Task touches; state open | unchanged | gated | merging | merged
  -- one current cryptographically random description token per Task/member PR
repo_watch_state(project_id, repo, root_behind_head, checkout_checked_at, checkout_status, checkout_reason)  -- per-member checkout status and root_behind dedupe
repo_fetch_failures(project_id, repo, consecutive_failures, last_error, updated_at)  -- consecutive origin-fetch failures; repo is empty for a repo Project
research_attempts(id, project_id, task_id, parent_role, parent_session, parent_pid, parent_identity,
  harness, harness_version, idempotency_key, previous_id, child_id, agent_type, model, tools, access, scope, prompt_digest,
  state, resumable, session_ref, runner_pid, runner_identity, child_pid, child_identity, usage,
  result_path, result_bytes, result_digest, result_truncated, note, created_at, updated_at, ended_at)
  -- one bounded native research child (section 26); task_id null for a Lead parent; access is always read-only
```

Retention: `events` rows older than 7 days are deleted on ingest. Nothing else is deleted automatically.

## 6. Task lifecycle

A Task is stored in one of three states: `queued`, `active` or `closed`. A closed Task records its `close_reason`: `merged`, `reported` or `discarded`. Everything else is read, not stored: the Worker's current declaration and the postures of [the rebuild architecture](rebuild/architecture.md#1-task-state-model).

```text
queued ─► active ─► closed (merged | reported | discarded)
```

| Change | Trigger |
|---|---|
| queued → active | capacity and typed local prerequisites permit dispatch |
| queued → closed `discarded` | `posse teardown <task>` before dispatch |
| active → closed `merged` | the merge completes, or the forge reports the Task's PR merged |
| active → closed `reported` | `posse teardown` of a Research or Review Task with a current `done` |
| active → closed `discarded` | `posse teardown --discard --user-approved "<quote>"`, or teardown of a Task that never started |

Live states: `queued` and `active`. Queued Tasks consume no Worker slot or Sandbox. Database triggers refuse any other state, so a daemon still running an older posse fails instead of writing a state this schema does not know.

A Worker declares `posse signal done|ask|fail` ([rebuild architecture section 2](rebuild/architecture.md#2-signals)). A `done` is current while it is later than the Task's latest launch or relaunch and later than the latest delivered Lead message, so a Lead instruction delivered after a `done` makes it stale and the Worker declares again. Merge uses only a current `done`. When a Task closes, its queued and claimed messages become `undeliverable`.

## 7. Reconcile

Runs during Project preparation (all Projects for `posse list --all`), using one `session.snapshot` call. The complete runtime pass has a 3 second budget, including generation persistence and stall evaluation. Each admitted Task and Project observation gets a fresh bounded context and a SQLite lock wait of at most 250 ms. Unchanged observations skip the write; conditional updates avoid repeating a write when another process records the same observation first. Work that cannot fit is deferred; later passes prefer stale Task observations instead of reusing expired contexts. Reconcile attributes each Task's failures before combining them, so a timeout from one Task does not hide failures from others in the same pass; remaining work is deferred to the next pass.

A reconcile that loses a compare-and-set race on a Task skips that Task (another process already moved it); it never fails the command. One Project's failure (missing repository, invalid config) is reported for that Project and does not stop commands for other Projects. When reconciliation for a read-mostly command hits only transient contention, `posse`, `list`, `show`, `lead`, `project show`, `pool` and `peek` display the last recorded state with a deferral message. Their preparation writes are deferrable until one succeeds: each waits at most 250 ms for the SQLite write lock and is not retried, so the deferred view appears within about a second. A successful message, Notice or nudge claim may lead to a prompt. After such a claim, later writes in that command are no longer deferrable: each retries until its deadline or the full busy timeout, so Posse records the prompt. Mixed or persistent failures remain visible; commands that require successful maintenance return retryable `store_busy`. The Lead Watch logs and retries pure transient contention in preparation and Project-watch work without exiting or raising a Notice; mixed failures still raise a Notice containing their non-contention causes. Sandbox-state and repository-fetch flock acquisition stop after 3 seconds, even if the holder is stopped, and never steal or unlink its lock.

For each live Task:

0. **`spawning` with no pane id yet**: skip; spawn owns it until it records the pane.

1. **Pane present and the agent is the foreground process**: refresh `agent_session` only from a plain session ID or an absolute path inside that harness's session directory; map Herdr status (`blocked` → blocked; leaving `blocked` → working).
2. **Pane id missing**: look for a pane whose `label` equals `pane_label` (labels survive a Herdr restart; pane ids may too). If found, adopt its new pane id.
3. **Pane present but the agent exited**: if `agent_session` is known and Herdr native resume is enabled, leave it to Herdr (resume happens on client attach) and mark nothing; after 2 minutes without an agent **and** no resumable session (no `agent_session`, or native resume disabled), mark `lost`.
4. **No pane and no label match**: mark `lost`. The worktree and branch are never touched.

Herdr idle is never evidence of completion. Only a Worker Signal moves a Task to `done`.

**Agent observation.** Harness hooks record `working`, `idle`, `waiting`, and `no_agent` with their timestamps. Task reads show this status as `agent`; a Task without hook status shows `events: partial` in `posse show`. A turn end never completes a Task. Only a Worker Signal does.

The Lead is reconciled the same way through `lead_pane_id` and `lead_label`. A snapshot from a different Herdr server generation cannot update pane identities or stalls. Launch-capable Project commands and plugin events check the live server: a changed generation runs bounded recovery inline before reconciliation. A delayed snapshot from the old server is discarded and retried. `lead`, `show`, `ack` and `watch` observe state without relaunching Workers, retrying launch Briefs or waiting for an active recovery claim; a pending generation leaves pane identities untouched.

## 8. Harness events

`posse _event <source> <name>` reads JSON from stdin or the final argument. The Herdr plugin supplies `HERDR_PLUGIN_EVENT_JSON`. Sources are `claude`, `codex`, `pi`, `opencode`, and `herdr`.

The command appends an `events` row containing the native name, payload, receipt time, pane, Project, Task, and mapped kind. Kinds are `turn_start`, `turn_end`, `approval_wait`, `usage_limit`, `exit`, `skill`, `pane_exit`, and `unknown`. Malformed payloads are preserved as `unknown`. Hook failures always exit 0. Hooks never run migrations, call Herdr, or wait for reconciliation.

Launch and relaunch install hooks for Claude Code and Codex, an extension for Pi, and a plugin for OpenCode. Their environment carries `POSSE_HOME`, `POSSE_PROJECT`, and `POSSE_TASK` (empty for Leads). The Herdr plugin subscribes only to `pane.exited`, `pane.closed`, and `workspace.closed`.

Native turn and approval events update the Task's observed status. Native skill events update its skill-use count. The daemon handles reconciliation and delivery. The former `_ingest`, `_skill-hook`, `_skill-use`, and `_claude-stop` commands are removed, including screen-based Pi error retries.

See [the rebuild event mapping](rebuild/architecture.md#3-events-from-harnesses) for harness names and missing-event behavior.

## 9. Notices and waking the Lead

Notice kinds: `branch_rewritten` (routine record of a User-approved published branch rewrite), `task_done`, `budget_exceeded` (token usage crossed a Project daily or Task limit; raises a continue-or-interrupt Decision), `task_question` (a Worker's `ask` Signal; the Lead answers it or raises a Decision), `restore_needed` (Herdr stopped a Project's Lead or Workers; the User runs `posse up --all`), `reconcile_blocked` (the Project watch's reconcile pass has not completed for two minutes, so queued Tasks are not admitted; names the cause, once per episode), `task_failed`, `task_exited`, `task_stuck` and `task_approval_wait` (section 10), `maintenance_failing` (the Project Reclaimer failed three passes in a row; one open Notice per Project), `message_delivery_uncertain`, `instruction_aborted` (`send --interrupt` aborted a turn before the Worker signaled completion of the named delivered instructions; the Lead resends any still needed), `queued_message_undeliverable` (terminal Task transition stranded queued messages), `model_refused` (provider refusal, never retried), `task_quota` (a Worker's harness reported a usage limit; the body says whether a fallback relaunch started, and without one Posse raises a quota Decision), `merge_ready` (a `local` Task is ready to merge, or a PR is ready to merge), `merge_blocked` (a `posse merge --execute` ended without merging, with its reason), the PR Notices of section 14 (`pr_opened`, `pr_checks_failed`, `pr_changes_requested`, `pr_conflict`, `pr_merged`, `pr_closed`, `pr_watch_failing`), `root_behind` when a new upstream head cannot be synced safely, the continuity Notice `head_discontinuity`, plus coalesced `root_fetch_failing` after repeated origin-fetch failures.

Not Notices: ordinary `working`/`idle` flips and Herdr `done` without a Signal.

A Decision is a question only the User answers. Posse raises one from `merge_ready` under `autonomy.merge=ask`, review findings under `autonomy.review=ask`, failed/lost Tasks, `task_quota` when a Worker's usage limit left no fallback (options `relaunch` with the same Profile, or `discard`), `budget_exceeded` (options `continue` or `interrupt`). A Worker that exits after reporting `done` raises nothing. `posse ask <task> "<question>" --option <choice> --option <choice>` raises a Worker question. `posse decisions` lists pending questions; `--all` includes answered and obsolete ones. `posse decide <id> <option> --user-approved "<User's words>"` records an answer once and raises a `decision_answered` Notice. `posse apply <id>` carries out answered `merge_ready`, `worker_exited`, `recovery`, `quota`, `budget`, `review`, `orphan` and `pr_closed` Decisions: `budget` `continue` requires no action, while `interrupt` sends the configured abort key and a stop-and-signal instruction; `merge_ready` and `worker_exited` can discard with recorded User approval, `worker_exited` and `quota` can relaunch, and `quota` can discard; Sandbox recovery relaunches or tears down with recorded discard approval, legacy Directory Task recovery preserves its source and supports Teardown; review queues the User's chosen response for the reviewed Change Task or the Worker that reported findings (ignore takes no Worker action); discard removes the Orphan ref or tears down a closed Task with its recorded User quote; open-task prints the command to start a new Change Task with `posse start <file> [--name <display-name>] --from-orphan <id>`; the new Task replays only the diff from the merged head to the saved snapshot onto its selected base branch, without replaying squash-merged commits; reopen-relaunch reopens the PR and relaunches its Worker. The User's shell needs no approval flag: the typed option is its quote. When a Task Merges, relaunches or tears down before a Decision is answered, the pending Decision becomes obsolete with a reason, never an answer. Notice evaluation advances a per-Project cursor so unrelated and already evaluated Notices are not rescanned.

Store callers use `DB.RaiseDecision(ctx, store.DecisionRequest{ProjectID, TaskID, Kind, Origin, Question, Options})`. `Kind` is explicit: `merge_ready`, `recovery`, `worker_exited`, `quota`, `budget`, `review`, `worker_question`, `orphan` or `pr_closed`. `Origin` is only a stable Project-unique idempotency key (for example `orphan:<branch>`); reuse with a different kind is refused. `DB.AnswerDecision(ctx, projectID, id, option, userQuote)` atomically records the answer and Notice. Neither call performs the chosen action.

The Lead inbox is the `notices` table. `posse inbox [--wait]` claims every unclaimed open Notice of the caller's Project in one `UPDATE ... RETURNING`, records `claimed_at` and `claim_session`, and prints the batch; `--wait` blocks until one exists, and returns `state: project_down` once the Project is down. Two concurrent claims never print the same Notice. A claim without `--wait` is seen at once, because its output is the Lead's tool result. Otherwise a Lead `turn_end` marks a claimed Notice seen (`acked_at`) once a Lead turn that started after the claim ends. A Lead `exit` or `pane_exit` returns claimed, unseen Notices to unclaimed, except a batch queued into a Codex thread, which the resumed thread still holds. A Claude Code or Codex `SessionStart` on startup or resume returns every unseen claim made for another session. Nothing is acknowledged by hand.

Each Lead harness is woken in its own way:

- Claude Code: the Lead keeps one background `posse inbox --wait` without a timeout. Claude Code re-invokes the Lead when the command exits, and the Lead starts the next one.
- Codex: the daemon claims the Notices and runs `codex queue --thread <session> --message <batch>`. Codex holds the message until its current turn ends. A failed queue releases the claim.
- Pi: the Lead extension runs a `posse inbox --wait` child and forwards its output verbatim with `pi.sendMessage({customType: "posse-notices", ...}, {triggerTurn: true, deliverAs: "followUp"})`.
- OpenCode: the Lead plugin runs `posse inbox --wait` on `session.idle` and forwards the output with `session.prompt`.
- Any harness, as fallback: when a Notice has been unclaimed for 30 seconds, the Lead's last turn boundary is a turn end and its pane is not focused, the daemon types `[posse] <n> items: run posse inbox` once per batch.

Delivery contract: `posse send` and Notice wakes use `[posse | <origin> -> <recipient> <task> | <type> #<ids>]` followed by `body: <JSON string>`. For example, an instruction is labeled `[posse | Lead -> Worker t12 | instruction #7]`; the `body:` value remains the original message as one JSON-quoted inline string; routine messages do not get separate Markdown files. Long Research and Review results remain Report files. Only the header is routing metadata. JSON quoting makes newlines, control characters and forged headers in a Lead instruction or Notice digest reversible body data, not new metadata. Message bodies remain unchanged in storage. Non-Pi harnesses see the textual envelope; Pi Notice wakes have `customType: "posse-notices"` and structured `details.origin: "posse"`, so the UI can show a compact header without marking the wake as User chat. A text prefix alone is not an authentication mechanism; never classify User input as a Notice by its words.

Worker instruction delivery atomically changes the message to `submitting` immediately before `agent.prompt`. A Change fix also clears `gated_sha`. Once delivered, the instruction makes any earlier declaration stale (section 6). When the Worker is idle, Posse waits for the instruction to start a new turn. If none starts while Claude Code's `[Pasted text #N]` placeholder is visible, Posse presses Enter again rather than retyping the text; a placeholder that survives these retries makes the result ambiguous. Steering a working Worker has no such confirmation. If Herdr's result is ambiguous, Posse raises one `message_delivery_uncertain` Notice immediately; after a crash, recovery raises the same Notice when the submission claim expires. The Notice identifies the Task and message, includes the instruction, and directs the Lead to inspect the Worker before sending a replacement. `posse show <task> --full` also exposes uncertain instructions. Posse never retries a `submitting` message automatically, so a crash before Herdr accepts the prompt can leave it unsent. Once its claim expires, the uncertain row and Notice remain intact but stop blocking fresh submissions. Migration 21 makes legacy `claimed` messages uncertain rather than retryable. `posse show <task>` lists queued, claimed, `undeliverable` and `withdrawn` messages; undeliverable rows remain inspectable after the terminal-state Notice, and withdrawn rows remain inspectable after withdrawal. Queue insertion and submission both verify that the Task can still receive instructions, closing races with terminal transitions.

With lowkey mode on, the Lead messages the User only for `task_question`, `message_delivery_uncertain`, `maintenance_failing`, `merge_ready` under `autonomy.merge=ask`, failed/lost, `pr_closed`, `review_policy_violation`, persistent `pr_watch_failing` or `root_fetch_failing`, and completed outcomes (`task_done` after review, `pr_merged`). Routine Notices are handled silently or grouped in one short line. Lowkey mode off retains the existing reporting behavior.

Notices stay open until a Lead turn has seen them, except an active `root_fetch_failing` Notice closes when every affected repository recovers. Under `auto_teardown = "finished"`, the daemon tears down a reported Task once its `task_done` Notice is seen. `posse --full` lists open Notices and the full dashboard; the complete structured dashboard remains available to existing integrations; with `--full`, the dashboard adds `pool` (`used` Workers of `max` `max_workers`) and each Task row adds `profile`, `created_at`, `age`, `after`, `wait_reason`, `ticket`, `pr_url`, `ci`, the latest Signal as `last_signal` and the Brief's `## Intent` section as `intent` when they apply. Plain `posse` shows active Task ids and states, the unclaimed Notice count and the next action.

## 10. Postures

Posse stores facts and computes a Task's postures when something reads it, with `task.Postures(facts, now)`. The facts are the Task's native harness events since its latest launch, its worktree change time (`HEAD` plus `git status --porcelain`, refreshed by the daemon), its pending actions and its unanswered Decisions. Terminal output is never evidence. Only an active (`working`) Task can be stalled or idle.

| Posture | Rule | Notice, once per fact |
|---|---|---|
| `waiting_for_user` | an unanswered Decision, or the last event is `approval_wait` | `task_approval_wait` after 60 s, keyed by the first event of the wait |
| `usage_limited` | a `usage_limit` event with no later `turn_start` | `task_quota`, one per launch (section 17) |
| `stalled` | the last turn boundary is `turn_start`, no pending action, and no event or worktree change for `stall_after` | `task_stuck`, keyed by the last event |
| `idle_without_report` | the last turn boundary is `turn_end` with no harness background work still running, and no Signal for `idle_after` | `task_stuck`, keyed by that turn end |
| `exited` | an `exit` or `pane_exit` event that no action claims | `task_exited` (section 4 of the rebuild architecture) |
| `done` | the Task is `done` or `merging` | none |

One fact raises one Notice: an exit silences the other rules, a usage limit is not also stalled or idle, and an approval wait is not stalled. A Claude Code `Stop` payload that lists a `background_tasks` entry with status `running` is not idle: the shell's completion wakes the Worker, and the next turn end decides. Nothing is killed automatically; the Lead decides with `posse peek`, `posse send` or `posse relaunch`.


## 11. Dispatch

`posse dispatch --brief <file> [--name <display-name>] [--profile <name>]` previews a Profile and a safe Task Name. When `--name` is omitted, dispatch and `start` derive a short name from the title, falling back to `task` when a localized title cannot produce a safe ASCII name. `posse start <file> [--name <display-name>] [--profile <name>]` starts the Task; `--brief <file>` is also accepted. An explicit name is independent of the title, lowercase kebab-case, at most 24 characters and cannot look like a Task ID (`t<n>`). Names may repeat; name/title lookup refuses ambiguity, while `t<n>` remains unambiguous. New Task branches use `posse/t<n>` independently of display names ([ADR 0023](adr/0023-task-branches-are-independent-of-display-names.md)); historical `short_name` and `branch` values remain unchanged. Unsafe names or an existing branch ref fail before Task creation:

Profile selection follows one precedence, defined in `internal/dispatch/resolve.go` (`dispatch.Precedence`) and printed by `posse config show --effective`:

1. `--profile` given: use it if it exists, else `profile_unknown`.
2. Rules apply when their `type` equals the Task type or they have no `type`, from the Project and the global config alike. A typed rule does not hide a generic one.
3. The default tier is the first non-empty one of: unconditional rules of the Task type, unconditional rules with no `type`, `dispatch.default.use`. A Project `dispatch.default.use` replaces the global one.
4. The resolver does not evaluate `when` prose. With no applicable conditional rule, a default tier of one rule naming one Profile is used, and `dispatch_rule` names it (`type=<type>`, `when=` or `dispatch.default`).
5. Otherwise refuse with `profile_required`. Help lists conditional candidates in declaration order, Project rules before global ones, then the default tier. Each line reads `when="<text>" profile=<name> rule=<type=<type>|type=any|dispatch.default> source=<project|global>`, and a default ends with ` default`. The Lead interprets `when` against the Brief and passes `--profile`; when no condition fits, it passes a `default` Profile.
6. With no Dispatch Rules at all and no default, inherit according to `defaults.dispatch_inheritance`:
   - `kind` (default): use the running Lead's kind with no model or effort arguments, preserving current behavior.
   - `lead_profile`: use the configured `lead.profiles.<kind>` Profile for the running Lead kind, including its model and effort; if none is configured, use that kind without model or effort.

| Applicable config, no `--profile` | Result |
|---|---|
| One unconditional rule of the Task type; it outranks untyped unconditional rules and the default | That rule's Profile |
| One untyped unconditional rule and no typed one | That rule's Profile |
| Only `dispatch.default.use`, or rules for other types plus a default | The default |
| Any applicable conditional rule | `profile_required`; the default tier is listed as `default` |
| Several unconditional rules in the winning tier, or one with an array | `profile_required`; each is listed as `default` |
| Rules for other types only, no default | `profile_required` with no candidates |

A rule's `use` accepts an existing Profile name or a nonempty array of existing names, such as `use = ["opus", "codex"]`. Arrays offer alternatives for one Worker, never concurrent Workers. Their order is display order, not measured quota priority. Empty arrays, blank names, non-string entries, and unknown names are invalid. Existing scalar configurations remain valid; `dispatch.default.use` remains scalar.

Conditional rules require Lead judgment even when an unconditional fallback or `dispatch.default.use` exists. This includes a generic conditional rule beside an unconditional typed rule: earlier, typed rules hid every generic rule, so such a typed fallback was used without listing the generic choice. To retain an automatic default, remove the conditional rules that apply to that type, or pass the default explicitly. Before running an older binary, replace each array with one scalar Profile; reverting the implementation restores the old precedence. No automatic migration changes configuration.

`posse config show --effective` adds `dispatch_rules`, one row per rule plus `dispatch.default`, each with `use`, `type`, `when`, `source` (`project` or `global`) and `precedence`, and `dispatch_precedence`, the steps above.

Configured but unmatched rules still require a Profile. A selected Profile whose kind is disabled fails with `kind_disabled`; Posse never substitutes another kind or downgrades its model.

The Task records the Profile and the rule used. Kind inheritance stores `implicit:<kind>` as the Profile reference and `implicit: lead kind` as the rule. Lead Profile inheritance stores the named Profile when configured and uses `implicit: lead profile` as the rule. These markers let historical readers and frozen relaunches retain their original launch even after the kind is disabled. This writes no config; explicit Profiles and Dispatch Rules retain precedence. `posse dispatch` and `posse start` show the configured model and effort plus `model_known`, derived only when the launch arguments unambiguously select the configured model. An empty or ambiguous model remains unknown; Posse does not guess provider identity.

`posse dispatch --brief <file> [--name <display-name>] [--profile <name>]` prints the same resolution without spawning; if Profile selection is ambiguous, `profile_required` includes the Task Name and candidate Profiles in help. [ADR 0022](adr/0022-compatible-dispatch-and-capacity.md) records the compatibility and visibility decisions.

The Lead owns quota-informed choice through the authoritative dispatch procedure in `posse lead` (`internal/app/lead_instructions.go`). Core dispatch/start neither invoke quota-axi nor emit quota advice. The Lead reads the Brief and rules, considers suitable existing Profiles, consults quota-axi where safe, then chooses one Profile and starts explicitly. Task fit and quota interpretation remain Lead judgment, not an automatic semantic resolver or quota ranker. Queued admission remains resource-free, and launch retains the admitted plan without quota rechecks or automatic reselection.

The inspected no-refresh path for quota-axi 0.1.36 is `quota-axi --json --full --no-credential-refresh --provider claude`. Its Claude refresh delegate honors the option; Keychain prompting defaults off. Codex quota remains unknown because its RPC fallback can delegate credential refresh without honoring that option. Moving the procedure into Lead instructions does not authorize that path, credential refresh, account switching, or proxy-pool discovery. The command may update or invalidate quota-axi caches; it is not filesystem-mutation-free. Keep raw identities, credentials, and auth responses out of durable evidence.

Missing, unavailable, stale, partial, or mismatched account/model/pool evidence is unknown; proceed on task fit rather than treating uncertainty as zero or unlimited quota. A harness name or model prefix does not prove which native account or proxy pool serves a Profile. Cached observations can outlive account switches, and partial inventory does not describe a complete pool. Keep task estimates separate from provider observations; do not convert percentages into tokens or rank unlike plans by percentage.

Prelaunch alternatives grant no runtime fallback. Observed exhaustion still uses the existing detector, live `profiles.<name>.fallback`, and same-Sandbox relaunch. An explicit starting Profile remains authoritative at admission but does not alter that separate runtime contract. To wait for quota at the User's request, the Lead defers `start`; there is no new quota-wait state. Rollback: revert this change and replace array `use` values with scalars before using the previous binary.

`posse stats` summarizes Tasks created in the last 30 days per Profile, using the Task record, its transitions and the recorded session usage; TOON output carries `window_days` and a `profiles` list. Each row has `tasks`, `finished`, `landed`, `landed_rate`, `median_done_seconds`, `tokens_per_landed` and `relaunches`. A Task is finished once it is merged, reported, failed, lost or torn down, and landed once it merged or its Report was accepted. `landed_rate` is landed over finished Tasks; Tasks still in flight, and queued Tasks, are not finished. `median_done_seconds` runs from creation to the first `done` Signal; `tokens_per_landed` averages input, output and cache tokens over landed Tasks with known usage. Both are `null` without data. `relaunches` sums launches beyond the first. `posse dispatch` adds the same row as `profile_stats` for the resolved Profile, and when `profile_required` lists candidates its help gains one `stats <profile>: ...` line per candidate. Stats are informational: they never alter Dispatch Rules, Profile resolution or `posse start`, and these outputs only gain fields.

`budget.daily_tokens` and `budget.task_tokens` are Project config limits for the sum of input, output, cache-read and cache-write tokens. A value of 0 disables that limit. The daily limit uses the host-local calendar day and resets at local midnight. A session launched that day contributes its first known total; a session already active before the day contributes increases observed after the reset. Posse freezes `budget.task_tokens` into each new admitted Task; Brief frontmatter `budget_tokens` overrides that default. Task totals include recorded usage from every launch and relaunch. Unknown usage counts as zero, does not trigger a budget and is shown as unknown by `posse show`. At the first crossing, Posse raises one `budget_exceeded` Notice and one Decision with `continue` and `interrupt`. `continue` suppresses further Decisions for that Task or Project day. A pending Decision becomes obsolete if its Worker relaunches, its Task leaves an active Worker state, or its Project-day scope expires. The recorded crossing remains, so Posse does not raise another Decision for that budget scope. `posse decide` and `posse apply` refuse stale budget Decisions. `posse apply` on an `interrupt` answer sends the configured harness interrupt plus an instruction to stop and signal. Posse never kills or tears down a Worker over a budget.

## 12. Pool

Each Project has a Pool of reusable worktrees (Sandboxes) under `~/.posse/pool/<project>/sandbox-<n>`, created with `git worktree add --detach --lock --reason "posse: held by t<n>"` from the Project root. A Sandbox is held by exactly one Task from spawn to Teardown. The point of reuse is warmth: dependencies, build caches and other ignored files survive between Tasks.

**Acquire** (in `posse start`):

1. Lock the lowest-numbered `idle` repository Sandbox before atomically claiming it as `held` for the Task; if none exists, claim the next path and create its checkout with Git's atomic `--lock`. A stale Posse lock can be replaced only after checking that its former Task no longer holds the Sandbox; foreign locks are never replaced.
2. `git fetch origin` in the Project root when an `origin` remote exists (skip otherwise). Reconcile restores a missing lock on every held repository Sandbox, including those owned by failed or lost Tasks, and raises a `sandbox_missing` Notice instead of rebuilding a vanished held checkout. When the checkout returns, it records a separate `sandbox_recovered` Notice without acknowledging the original; a later disappearance creates a new `sandbox_missing` Notice.
3. In the Sandbox: `git checkout --detach refs/remotes/origin/<default>` (or `refs/heads/<default>` without a remote), `git reset --hard`, then `git clean -fd` (`warm`) or `git clean -fdx` (`pristine`).
4. Verify `git status --porcelain` is empty; otherwise mark the Sandbox `broken`, create a `sandbox_broken` Notice, and try the next Sandbox.
5. Create the Task branch, then run `[pool] setup` commands in the Sandbox; a failing setup fails the spawn (`sandbox_setup_failed`) and releases the Sandbox.

**Release** (in `posse teardown`, and when a spawn fails before the agent starts):

1. Teardown stops the Task's `systemd --user` scope, which kills every process the Worker started, `setsid` daemons included. Each process first gets SIGTERM and up to 5 seconds to exit. The pane shell ignores SIGTERM, so the scope stop then sends SIGTERM and SIGHUP together, and SIGKILL 2 seconds later. Teardown then sends SIGHUP, and SIGKILL after a grace period, to the process groups of any Task pane still open. Approved discard does both before it records the branch tip. Teardown refuses to remove Task scratch or release the Sandbox while a process outside the scope still references either, and never signals that process.
2. Detach at the last fetched default-branch ref, `git reset --hard`, make untracked paths writable inside the Sandbox, clean per `[pool] clean`, then mark it `releasing` before unlocking the repository Sandbox. Teardown never fetches; it uses the last fetched default ref or the local default branch if no remote-tracking ref exists, and the next Sandbox acquisition refreshes origin first. Finalize it as `idle` after unlock. Reconcile completes an interrupted `releasing` Sandbox without making it reusable before cleanup; an interrupted held Sandbox remains locked.

A Sandbox is never released while its Task holds unmerged work, except through an approved discard. A Change Task whose branch has no commits beyond its base and whose Sandbox is clean holds none: its Worker finishes with `posse signal done --no-change "<evidence>"`, and `posse teardown` releases it without `--discard`. `posse merge` refuses it with `merge_refused` and names `posse teardown`, and `posse show` suggests teardown instead of merge, in every delivery mode. At launch, each Worker's pane shell joins the Task scope `posse-<sha256(home)[:12]>-<project>-t<seq>.scope` before the harness starts. A relaunch in a new pane joins the same scope. Without a `systemd --user` manager (Linux without one, and macOS), Teardown stops only the pane's process groups: a `setsid` process can outlive its Task, or hold Teardown while it uses the Sandbox. `posse up` prints one line that says so. Each Worker also receives `TMPDIR`, `GOTMPDIR`, `TMP`, `TEMP` and `POSSE_TASK_TEMP` set to `~/.posse/scratch/<project>/<task-id>/`. The Worker protocol directs all temporary files, fixtures, test homes and Task-specific caches there; `--findings` and `--report` files may come from that Task's scratch or its worktree. Worker commands use one Posse-owned `GOCACHE` at `POSSE_HOME/cache/worker-go-build`, shared across Tasks; `GOMODCACHE` remains the User's shared module cache. On Linux with Landlock ABI 3 or later, which handles REFER and TRUNCATE, Posse launches `pi`, `codex` and `claude` Workers through `posse _confine`: it applies Landlock with `no_new_privs`, then execs the harness, so every process the harness starts inherits the policy. A Worker can write only its Sandbox, Task scratch, a private harness state directory, the shared Worker `GOCACHE`, the shared Go module cache (created if missing), the `posse heavy` lock directory (passed to the Worker as `POSSE_HEAVY_LOCK_DIR`), its worktree Git directory, the Project's object store and `refs/heads/posse/`, and exactly `posse.db`, `posse.db-wal` and `posse.db-shm`. Posse refuses a database path that is a symlink or not a regular file, and keeps the WAL and shared-memory files when SQLite closes, truncating the WAL in place, so the rules keep their inodes. Posse creates the lock files a Worker command takes before the launch, because the Worker can open them for `flock` but cannot create them. The harness config directory (`CODEX_HOME`, `CLAUDE_CONFIG_DIR` or `PI_CODING_AGENT_DIR`) is rebuilt at each launch with read-only copies of the User's credential and config files. The directory itself has no write rule, so a Worker cannot replace those files; pi may only create and remove its mkdir locks there. Every other entry links into private state or a read-only User directory. `HOME` stays the User's, `XDG_CACHE_HOME` points into private state and `GOTELEMETRY=off`. The default `sandbox.confine = "auto"` runs the Worker unconfined, with a `posse doctor` warning, when Landlock is missing or older than ABI 3. `strict` refuses those Worker launches. Teardown preserves the Report or Orphan, then removes Task scratch before releasing the Sandbox. A cleanup failure leaves the Sandbox held and raises a `teardown_blocked` Notice with residual PIDs, commands and listening ports where available, alongside `teardown_incomplete`. The Notice tells the User to stop the listed processes or move their cwd and open files outside the Sandbox, then retry Teardown. Global temporary storage and other Tasks' scratch are never deleted or claimed as Posse-owned; processes launched by a Worker remain inside its process containment even if they use those directories.

A workspace Project's Sandboxes differ as section 24 describes: a Sandbox is a folder that mirrors the workspace root, with one warm worktree per member.

Posse stores canonical resource leases in the shared database. Path scopes resolve existing symlink components and conflict on equality or ancestor/descendant overlap, regardless of Project registration. Git-ref scopes use the canonical Git common directory and fully qualified ref; conflicting ref hierarchies serialize while independent branches remain available. Every held or releasing Sandbox is reconciled into a path lease. A quarantined (`broken`) Sandbox holds no lease: breaking it releases the lease in the same transaction, so a Task that falls back to another Sandbox holds exactly one. Leases have no expiry: a crashed executor leaves its claim in place until intent recovery or explicit custody reconciliation proves the effect is settled. `posse pool` displays active resource scopes and owners across Projects. After inspecting the scope and confirming the owner stopped, the User can run `posse pool reconcile-resource <lease-id> --user-approved "<User's words>"`; it refuses a live owner, active intent or Sandbox lease.

The `sandbox_broken` Notice states the failure cause and both recovery commands. **Repair**: `posse pool repair <sandbox-number>` is an explicit recovery for one broken single-repository Sandbox; it is separate from `pool prune`. The path must belong to the Project's managed Pool, the Sandbox must have no live process references, and any prior Task must be torn down with no active intent. Git metadata must resolve to the Project repository; repair may re-register that verified worktree and releases only a stale Posse lock owned by the completed Task. Before resetting, repair copies tracked, untracked and ignored work into that Task's attachments and records tracked deletions in `saved-work.json`; if preservation conflicts or no completed Task can own dirty work, the Sandbox stays broken. It applies the configured warm or pristine clean policy, verifies a clean worktree and released lock, then marks the Sandbox idle in the database. It never signals processes, discards unpreserved changes, prunes branches or removes the Sandbox. Foreign locks and corrupt or foreign Git metadata remain quarantined for manual recovery. Workspace Sandboxes are not supported by this command.

**Prune**: The Project Watch runs the Reclaimer at most once per hour per Project. It checks the Project's stamp before taking its per-Project lock, which guards only the stamp claim and is never held across a pass or network Git operations. The stamp records every attempt, so a failing Project retries at most hourly, with the interval doubling per consecutive failure up to 16 hours. A lock timeout or maintenance error never raises `pr_watch_failing`; after three consecutive failed passes one open `maintenance_failing` Notice per Project names the cause, and a successful pass acknowledges it. The Reclaimer applies safe cleanup without a manual command and preserves live Tasks. `posse pool prune [--yes]` remains a dry run by default and applies cleanup immediately with `--yes`; it lists reclaimable items with byte sizes. The Watch also prunes remote-tracking refs and keeps the three newest `posse-pre-*.db` backups. It removes idle Sandboxes beyond `keep_idle` (highest numbers first), safe quarantined `broken` Sandboxes, stale Git worktree registrations beneath this Project's Pool and its Workspace member repositories, orphaned or terminal Task scratch, local branches whose merged content or approved discard tip is captured, and expired Report bundles and Task attachments. Scratch candidates use current Task ownership, not a cached Task list. Before scratch removal, prune serializes with Task creation, relaunch and scratch acquisition, rechecks the Task state, active intent and Sandbox, then stops and verifies processes using that validated Task scratch root. A concurrent owner or unverified process state leaves scratch intact and returns a retryable error. Global temporary storage and other Tasks' scratch are not claimed. Merged branches of a Task admitted with `delete_branch_on_merge = false` are not listed. A recorded `MERGED` observation permits removing a `pr` branch, or one of a Task admitted under the removed `no-mistakes` mode, only at its exact observed head; advanced branch tips are preserved. Branches with an active Task operation, a held or releasing Sandbox, or a live worktree checkout are excluded and rechecked when `--yes` applies the plan. It never removes held Sandboxes or unmerged branches. Repeated runs are safe. Pane results use `orphan_panes`, distinct from saved Orphan work. Each prune row reports `applied`; if a later removal or orphan-pane check fails, the result includes applied rows, available pane-close results and a structured error, then exits non-zero. Workspace Sandboxes are removed member by member. `[retention] task_artifacts` defaults to `2160h` (90 days) and controls Report, attachment and approved discard-tip bundle retention after Teardown. `posse pool` (no subcommand) lists the Project's Sandboxes with state, Task and path, plus active resource lease IDs, scopes, owners and custody across registered Projects. `posse clean [--dry-run|--yes]` is a dry run by default across registered Projects for the User, or the current Project for its Lead. It lists finished Tasks, per-Task scratch and Sandbox byte sizes, process PIDs and commands, and whether a Sandbox is held. `--yes` stops and verifies eligible finished Tasks before Teardown and reclaims their Task scratch and safe held Sandboxes; blocked cleanup is reported per Task without discarding unmerged work. `posse doctor` reports total POSSE_HOME disk use, per-Project scratch, Pool and artifact sizes, per-Task scratch sizes, and residual processes for non-active Tasks, including listening ports where available. It warns when the User's shared Go build cache reaches 8 GiB or the Posse Worker cache reaches `worker_go_cache.max_size`. The User cache is diagnostic only and Posse never deletes it. Every Project watch and every successful Task Teardown run the shared Worker `GOCACHE` trim, at most once per `[worker_go_cache] interval` (default `1h`) across all Projects. When usage has reached `max_size` (default `8GiB`), the trim removes the least-recently-used regular files until usage is below `max_size`, skipping files used within `min_age` (default `6h`, at least `2h`). Go refreshes a cache entry's mtime whenever it uses one more than an hour old, so entries that active Workers use are never removed, and each file's mtime is rechecked just before removal. The trim therefore runs while Workers build and needs no idle period. It preserves Go's root `trim.txt` metadata and bucket directories, never changes `GOMODCACHE`, and never trims any other cache. `[worker_go_cache]` is valid only in the User config because the cache spans Projects. If entries used within `min_age` keep usage above `max_size`, `posse doctor` recommends raising `max_size` or lowering `min_age`.

## 13. Brief and Worker protocol

Brief file, written by the Lead anywhere and copied into the home by `posse start`:

```markdown
---
type: change                  # change | research | review
title: Fix flaky login test
done_when: login spec passes 20 consecutive runs in CI mode
delivery: pr              # optional: greenhouse | pr | local; lighter delivery needs scoped User choice
# base: staging              # optional branch to start the Task from
# target: staging            # optional PR/MR target; workspace may use {backend: staging}
# review_of: t12            # review only
# adopt: t12                # Change only; continue this Task's open PR branch
# report_kind: spec         # Research only: spec | tickets
# repos: [backend, worker]  # workspace Projects: the members to check out (section 24)
# root_context: read-only   # workspace Projects: explicitly include bounded shared-root context
ticket: 12                  # optional: the one issue this Change Task should close
# issues: [12]              # legacy singleton alias for ticket:
refs: [18]                  # optional: issues this Task refers to without closing
# Workspace Projects scope issue references to a member: ticket: worker#12
# Issue references accept 12, "#12" and worker#12; quote "#12", since an unquoted # starts a YAML comment
autonomy: { merge: ask }     # optional, tighten only
---
<body: goal, context, constraints, User's intent in their words>
```

Brief frontmatter is a flat `key: value` subset of YAML. `done_when` also accepts a block list of items, which Posse joins with `;` followed by a space into one criterion; every other field rejects a YAML list with `YAML lists are unsupported`, whatever the item text. Use inline `[a, b]` lists where a field takes several values.

Quote the entire `done_when` value or list item when it contains a ticket reference such as `#42`. `posse start` rejects an unquoted criterion if the reference would be read as a comment. Start a comment with `# ` to distinguish it from a ticket reference.

```yaml
done_when:
  - tests pass # see CI logs
  - "Verify #42 before release"
```

The Worker can find the path to the original `brief.md` in `posse brief`.

**Maintenance adoption.** A repository Change Brief may set `adopt: t12` to continue a known Task's open PR or MR. Adoption is opt-in and preserves that Task's branch, base, and target. It requires PR delivery and Sandbox execution; it cannot be queued or combined with `base:`, `target:`, or `--from-orphan`. Workspace adoption is not supported. Before admission, Posse checks the exclusive branch claim, matching expected local, remote, and forge heads, an open request in the Project repository, and a stopped previous executor, including contained and detached processes. A source with an unanswered Decision, active command, unresolved forge operation, or uncommitted Sandbox changes cannot transfer custody.

Admission creates the maintenance Task, transfers PR custody and any held Sandbox, and records the source Task, PR, and head on both Tasks in one transaction. The source becomes `torn-down` without discarding its branch or deleting its artifacts. Its observations and forge-operation history remain under the source; the maintenance Task starts its own observations at the next poll. Old merge pins, Review verdicts, and one-off approvals are invalidated. `posse show` exposes `adopted_from` and `adopted_by`; snapshots preserve the lineage. The source cannot relaunch or prune the transferred branch. The adopting Task's first publish replaces the source's managed PR body token, preserving text outside that section. An old token is accepted only through recorded custody lineage, including successive adoptions before publication. Refusals change no branches, Sandboxes, or forge metadata.

A Change Brief may name one closing issue with `ticket: 12`; a standalone Change Task may omit it. During compatibility, `issues: [12]` is accepted as the same singleton, and if both fields appear they must name the same issue. New Change Briefs reject multiple `issues` before a Sandbox is acquired. Existing multi-issue Tasks remain historical and their Briefs are not rewritten. Workspace Projects qualify the ticket and each `refs` entry with its owning member, such as `ticket: worker#12` and `refs: [worker#18]`. A ticket cannot also appear in `refs`. `ticket` closes only that issue when a PR/MR Merges; `refs` never closes issues. `posse dispatch` warns when a listed issue does not exist or is already closed, and says when it cannot verify one. `posse show` and `posse list --full` display the ticket and references.

`report_kind` is valid only on a Research Brief and accepts `spec` or `tickets`. Every new Research Task's Report and saved attachments are sealed at Teardown in `report-manifest.json`; its SHA-256 digest and manifest are stored in SQLite. A legacy Research without a recorded Sandbox cannot be resealed or accepted. Missing, escaping, non-regular or changed attachments make Teardown or later acceptance fail closed. The bundle cannot be silently replaced. Start a fresh Review Task with `posse start <brief>` and `type: review`, `review_of: <task>` on a completed publication-bound Report. Admission freezes the exact Report digest and manifest and copies the Report and attachments into the review inputs. The Worker records `pass`, `changes_requested` or `inconclusive` with `posse signal done --report <file> --verdict <verdict>`; only a current `pass` for that digest qualifies. The Reviewer's Profile and model may match the Report author's. `posse accept <task>` records User acceptance only after that pass. A Lead must supply `--user-approved "<User's exact words>"`; a direct User command does not need the flag. `autonomy.review`, a done Signal and Notice acknowledgement never count as acceptance. Ordinary Research Reports remain readable and do not require acceptance.

**Admitted execution plan.** New Tasks resolve the existing Brief contract through `internal/taskplan` before Project preparation can recover Workers or allocate Task resources. The versioned plan freezes the outcome (`change` for Change, `report` for Research/Review), Worker executor, execution mode (Sandbox), repository/Workspace scope, selected Members, base/target branches, Delivery Mode, Autonomy values with their Brief/config sources, managed scratch/output paths, resolved Profile/kind launch settings, and artifact prose language, which is always `English`. Unsupported combinations fail before Task, intent, scratch, Sandbox, branch or pane allocation. The `root_context` Brief field selects bounded read-only shared-root context for a workspace Task; absent selection means no shared-root copy for new Tasks. The optional `delivery:` field selects the mode in section 25. Tightening is checked against each selected Member. Explicit legacy values in new config or Briefs are refused. Without a scoped User choice, preference requests retain tightening-only behavior. `start --user-approved` records the exact quote, caller role, selected Brief digest and explicit delivery/base/target fields in the admitted plan, persisted with its revision and snapshots. The flag cannot authorize fields supplied only by Brief prose, grant Autonomy or change Sandbox setup or launch commands. Empty quotes are refused. If `--user-approved` is supplied but the Brief selects no delivery, base, target, execution or paths preference, `start` refuses with `user_choice_unused` and directs the caller to drop the flag. Repository and workspace Tasks run in Sandboxes. There is no general workflow DSL or provider identity inference. Historical plans retain removed staged-workflow data when they load.

Selected inputs retain their exact bytes and SHA-256 digests: the Brief, existing Worker preference sources, loaded knowledge entries, the selected platform and workflow skills, normalized consumed launch settings and, for Codex, only the consumed `developer_instructions` field. New Briefs are limited to 64 KiB and remain inline so plan validation can check their contract; other inputs above 64 KiB are stored as content-addressed blobs. Other Profiles, unused configuration fields and unrelated forge comments are not copied. Stored Brief readers use the admitted bytes, so editing a source or `brief.md` cannot change a Task's closing issue. Sequence allocation, binding managed paths, storing revision 1 and recording the `start` intent share one transaction. Existing Tasks without a plan remain legacy, including live Tasks and historical multi-issue Briefs.

`posse status` takes no Task id and reads only the calling Worker's recorded Task and admitted plan (or `admission: legacy`). It opens SQLite read-only and never loads current config, migrates, calls Herdr, recovers Workers, synchronizes repositories or performs cleanup. `posse show <task> --full` exposes the plan to the Lead through the existing inspection path.

`posse start`:

1. Validates an optional `--name`, then the Brief. An explicit Task Name is safe lowercase kebab-case, at most 24 characters, and cannot be a Task ID; it need not match the title. When omitted, Posse derives a short display name from the title or uses `task` when no safe ASCII name can be formed. Repeated names are allowed, but lookup by a repeated name or title returns `task_ambiguous`; `t<n>` is the stable selector. For Change Tasks, the title uses conventional-commit form `type[(scope)][!]: description` (for example, `feat(app): enable outcome-first runs`) and becomes the initial forge pull request title unchanged, without an id or slug prefix; a Lead may set a later title with `posse retitle` (section 14).
2. Checks `max_workers` (`worker_limit`). A Worker slot is held by every `spawning`, `working`, `needs-decision`, `blocked` or `stalled` Task and by every Change Task in `done` or `merging`, because its Worker stays live and can return to `working` for CI fixes and Lead instructions. A slot is released only when the Task leaves those states (merged, torn down, failed or lost), so a follow-up never exceeds `max_workers` and queued refill never takes a slot a PR follow-up needs. The cost is that Change Tasks awaiting merge delay queued Tasks.
3. Resolves the Profile.
4. Chooses the next unused Task sequence, skipping existing Task history and `tasks/t<n>/` directories, and checks the Task-bound branch `posse/t<n>` against Task history, local refs and origin refs in the repository or selected workspace Members. A collision returns `branch_exists` before Task creation; a concurrent sequence change refuses admission and can be retried. Unrelated workspace Member failures or collisions do not block admission. It validates explicit `base:` and `target:` branches on origin without fetching, resolves config and selected-Member overrides, and records target names and either pinned commit or live branch bases on the Task's plan. Per repository, an explicit `base:` wins; without one, a selected target (Brief `target:`, `repositories.<member>.target_branch` or `defaults.target_branch`) other than the default branch is also the base, frozen at admission unless the Brief has a `landed` prerequisite, in which case Posse resolves the selected branch tip when the Task is admitted after that prerequisite lands. A base may be another published Task branch to form a stack. `posse start` prints `branches` with each repository's `base`, `base_commit` and `target`, and adds a warning for each base that differs from its target. The Task's `seq`, stored `branch` and `start` intent are committed together; except for explicit maintenance adoption, the stored branch must match its allocated `seq`. It acquires a Sandbox (section 12), checks out `posse/t<n>` with `git checkout -b` (never `-B`) from the pinned base commit, the live selected base, or the fresh default branch (Change Review: from the Change branch; Report Review: from the Project default branch). Workers in every Project open through `workspace.create` as labeled workspaces directly after the Lead workspace. Posse reports pane `display_agent` using the resolved harness, then labels the pane with its Task identity. `posse list` reports `worker_workspace_layout: legacy-worktree-open` for a live Worker still in the previous Repository layout. The Lead's workspace comes from a fresh snapshot: the one holding the Lead's labeled pane, or the recorded one if it is still labeled `Lead:<project>`; otherwise `lead_missing`. It does not create another Git checkout. The Worker pane cwd remains the Sandbox path.
5. Runs the kind's `prepare` step, if any (below).
6. Labels the root pane `posse:<project>:t<seq>`, writes `brief.md` and `launch.md`, then starts the agent with `agent.start` (name `posse-<project>-t<seq>-<launch>`, cut to 32 chars and never derived from Identity, where `<launch>` counts launches of this Task so a relaunch never collides with a name Herdr has not released yet; args = kind `auto_approve_args` + `model_args`/`effort_args` filled from the Profile + Profile `args`, preceded for Claude by the attribution-off `--settings` unless the Profile sets `attribution = true`). The canonical pane label and all internal identifiers remain unchanged. `launches` and its Launch Identity Record (Task id, launch number, Profile name, configured model value and whether that value is determinable) are committed together before each `agent.start`; relaunches append records and never replace earlier identities. Herdr types each launch and each exported variable as one shell line. A line over the 4095-byte limit of a canonical-mode tty, as in a `/bin/sh` pane, would be dropped silently, so such a launch is written to `agent-launch.sh` in the Task directory (`lead-launch.sh` in the Project directory for a Lead restart) as the exports plus a one-shot shell function named after the agent's command; the pane sources that file and `agent.start` types the bare command. A command that cannot be a POSIX function name fails at once with `launch_line_too_long`. A pane whose shell is not POSIX (`fish`, `csh`, `tcsh`, `nu`, `elvish`, `xonsh`, `pwsh`) cannot source that file and fails at once with `launch_shell_unsupported`; Worker panes need a POSIX shell for launches over the limit.
7. Codex and OpenCode receive `Read <launch.md path> and follow it.` as an opening argument in `agent.start`; these are the existing opening-argument paths. Claude and Pi first become interactively ready, then receive the instruction through a focused-safe typed prompt because Herdr keeps an opening-argument start pending for the first turn, which prevents steering. Focus does not delay launch. After Herdr observes the first turn working, the Task becomes `working`. Relaunch uses the same per-kind delivery paths with `relaunch.md`. If recovery of an interrupted Claude or Pi start cannot type the prompt because its pane is focused, the Task remains `spawning` for a later retry; Posse raises a `spawn_waiting` Notice if that recovery remains unresolved past the launch retry window. A failed spawn with a written Brief keeps its initialized Sandbox for `posse relaunch` on the same branch.
8. Refreshes the Worker's pane metadata after launch and relaunch. `display_agent` is set to the resolved harness (`pi`, `codex` or `claude`) before `agent.start` and the detected harness afterward, never the unique internal agent name. Worker tab labels end with `-t<n>` (not repeated when the name already ends with it), so a reported Task ID maps to a tab; reconciliation restores tab labels and metadata after launch, relaunch, Teardown and recovery. Posse sets no `posse_row` token. `identity.worker.display_prefix` is deprecated and has no effect. The full Task title, display name and Sandbox path are submitted as the pane title, but Herdr truncates long titles and token values. Metadata tokens `posse_title`, `posse_name` and `posse_branch` preserve the title, display name and actual Task branch within Herdr's limits; `posse_sandbox` holds only the Sandbox basename to avoid a misleading mid-path truncation. The full Sandbox path remains in the pane cwd and Task record. This does not change pane cwd, the canonical pane label (`posse:<project>:t<seq>`), agent name or Task ID.
9. Displays the Task Name in `posse`, `posse list` and `posse show`; Notice rows and wake bodies lead with the full Task title. Tasks without a recorded name display their title. `posse start` reports the Task-bound branch, and `posse show --full` preserves noncanonical historical branch values. Internal Task IDs remain available for commands and canonical pane labels.

**Review session.** A Review Task is a fresh Task and starts a new agent session, not the Change Task's session. It may use any Profile and model, including those of the Change Task's launches. `--profile` selects the Review Profile; otherwise Dispatch Rules choose. Before launch and relaunch, Posse refuses with `review_identity_ineligible` a Review launch whose arguments contain a session selector or an option it cannot classify for that harness, or whose rendered resume arguments select any session other than the Review Task's own or override its model. Posse parses the argument vector for each launch it records; a model-setting override or unclassified argument records the model as unknown. Profile changes on a Task retain earlier launch records. `posse show <task> --full` lists its Launch Identity Records. Posse does not infer provider identity from harness names.

**Review verdicts** ([ADR 0020](adr/0020-review-verdicts-bind-completed-revisions.md)). A Change Review Task is admitted only for a Change Task that is `done` or `merging`; otherwise `review_target_incomplete`. Admission resolves the Change branch tip to a full commit SHA, per repository for a Project (named by the Project) or per changed Member for a workspace, and stores it in `review_targets` in the same transaction that creates the Task. Targets are insert-only. A Reviewer cannot choose a branch or SHA, and a Review Task created before this record existed has no target and cannot record a verdict (`review_target_unbound`).

A Report Review Task targets a completed Research Task marked `report_kind: spec` or `report_kind: tickets`. Admission stores the exact Report digest and manifest in its plan and copies all bundle files into its review inputs. On completion, Posse records the verdict against that frozen digest in `report_reviews`. A Report Review requires `--verdict`; it does not create a Change `review_verdicts` record.

A Review Worker reports `posse signal done "<summary>" --report <file> --verdict pass|changes_requested|inconclusive`. `--verdict` is refused on every other Signal and Task type. A missing `--verdict` still reports the Report but records no verdict; an unknown value is refused before anything is recorded. Posse refuses the Signal when the Reviewer's worktree does not contain every bound commit. In the Signal transaction it writes the verdict with the SHA-256 of the copied `report.md`, a copy of the bound targets and the Reviewer's current Launch Identity Record, all read from Posse's records. A Task accepts one done Signal, and `review_verdicts` holds one row per Task, so a duplicate completion cannot add or replace a verdict.

A Change verdict qualifies its target only while its targets equal the Change branch tips resolved now, so a changed branch has no current pass and an old pass is never rebound to new commits. Only `pass` is a passing verdict. The newest decisive `changes_requested` verdict blocks Merge until a later Review passes, under every delivery mode. `posse show <review>` reports the verdict, targets, Report digest, Reviewer launch and whether it is current. Report Reviews use `report_reviews`, bind the Report digest rather than a Git revision, and qualify `posse accept` only while that digest remains current.

**PR head binding.** `posse merge --execute` requires the forge head and newest green observation to equal the head the current done declared. The forge merge is pinned to that commit. Workspace Members are checked separately before each merge. A forge-reported merge remains a fact even if the latest decisive Review requested changes; Posse records `review_policy_violation` but does not invent a pass.

A Review launch refuses session selectors in Profile arguments and any launch argument Posse cannot classify. On relaunch, only one explicit `{session}` selector in the kind's resume arguments may select the Review Task's own recorded session; extra selectors, model overrides and unclassified arguments are refused. This does not detect an agent switching sessions after launch.

A Launch Identity Record proves only the Profile and model value configured for that launch. It does not attest runtime model identity, detect an in-session switch, or prove that differently named configurations use distinct underlying models. No provider attestation or sandbox is added.

**Prepare steps.** A fresh worktree is a folder the agent has never seen, and some agents stop at an interactive trust dialog before reading anything; auto-approve flags do not skip it (Claude Code shows "Do you trust this folder?" even with `--dangerously-skip-permissions`). Built-in steps:

- `claude-trust`: before launch, set `hasTrustDialogAccepted` on the Sandbox's entry and on the primary checkout's entry in `${CLAUDE_CONFIG_DIR:-~}/.claude.json`. Only keys that are absent are set: a recorded `false` anywhere is never overwritten, and the Sandbox's own recorded import answers are kept. Carry the external `CLAUDE.md` import approval to the Sandbox only when the primary checkout already has it. Running Claude processes rewrite this file, so write it with a temp file and rename, then re-read and retry (up to 3 times) until the entries are present.
- `codex-trust`: append a `[projects."<sandbox>"]` block with `trust_level = "trusted"` to `${CODEX_HOME:-~/.codex}/config.toml` as text when no block for that path exists. The rest of the file, including comments and order, is never rewritten.

A kind without a prepare step that still stops at a dialog sends `approval_wait` and raises one `task_approval_wait` Notice after 60 s (section 10); `posse peek` shows the dialog.

`launch.md` = Worker protocol + Brief body + the effective Worker preferences + admitted knowledge when `knowledge.enabled` is true (section 3). At dispatch, Posse copies legacy and canonical User sources first and then legacy and canonical Project sources, with source headers, into `launch.md`. This snapshot does not change when source files are edited; `posse relaunch` rereads the existing `launch.md`, so the admitted Worker instructions survive relaunch. Workspace Tasks use the Workspace Project preferences, not a member-specific layer. Preferences are supplemental and cannot override the Brief, protocol or runtime boundaries. The protocol says:

- Work only inside this Task's admitted execution root. Read Project context as needed and write only in the admitted Sandbox worktree.
- Run any Herdr or posse experiment against an isolated Herdr server and a `POSSE_HOME` under a temp dir (unset every `HERDR_*` variable, then point `XDG_CONFIG_HOME` and `POSSE_HOME` there); never touch panes, tabs or workspaces you did not create. Avoid `rm` with globs or shell-expanded targets and other shell commands whose target cannot be resolved statically; Claude Code stops at a dialog for them even without a permission prompt.
- Commit on your Task branch and follow its frozen delivery mode (section 25). For `greenhouse`, follow the pipeline instructions in `launch.md` and return its green PR. For `pr`, use `posse publish` with verification commands and results, UI screenshots or log evidence, and risk plus rollback details. For `local`, do not push or open a PR. Workers never merge.
- Report with `posse signal`:
  - `posse signal ask "<question>" [--findings <file>]` when you need an answer, and `posse signal fail "<why>"` when the Task cannot finish. For Sandbox Tasks, store `--findings` and `--report` files in the Worker's worktree or that Task's scratch directory; relative paths resolve against the shell's current directory.
  - `posse signal done "<summary>" [--pr <url>]` for Change Tasks, and `posse signal done "<summary>" --report <file> [--attach <path>]` for Research and Review. Posse records the facts of [rebuild architecture section 2](rebuild/architecture.md#2-signals) with the declaration, such as `no_commits`, `uncommitted_changes`, `no_pr` or `instruction_pending`, and refuses only with `skills_unused`. Non-ignored untracked and edited Member files, plus committed changes beyond each selected Member's Task base, are preserved beside `report.md` at their worktree-relative paths during Teardown; repeatable `--attach` includes ignored Member evidence. `posse show <task>` lists attachments.
  - When Posse or a skill got in the way, the done Signal note ends with one `friction: <what happened, what you expected>` line, which `posse-better-each-day` consolidates.
  - `posse signal done "<summary>" --report <file> --verdict pass|changes_requested|inconclusive` for review only; Posse binds the verdict to the Review Task's recorded Change revision and Reviewer launch.
  - `posse signal failed "<why>"`.
- Answers and new instructions arrive as normal prompts.
- Waiting: for kinds with `background_commands`, run long commands (full test suites, e2e, builds) as background commands and never poll them; do other work or end the turn. For every kind: never end a turn while a detached command (shell `&`, `nohup`, `setsid`, a polling loop) runs, because nothing wakes the Worker when it finishes; wait in the foreground or, for kinds with `background_commands`, use a background command the harness tracks. Do not wait for PR CI after `posse signal done`, because posse watches the PR and the Lead sends fix instructions.

`posse signal` finds its Task from `HERDR_PANE_ID` (matching only Tasks that are not torn down), falling back to a Sandbox path for legacy execution. Lead-only commands run only from the Lead's pane: inside Herdr, a missing `HERDR_PANE_ID`, a pane that is not the Project's recorded Lead pane, or a cwd inside any Sandbox refuses with `lead_only`.

**Worker isolation** ([ADR 0007](adr/0007-isolate-workers-from-the-user-session.md)). Posse has no command guard. Landlock (`confine`, section 4) limits a Worker's writes; a push to its Task branch is harmless because a merge takes only the declared head (section 14). Herdr has no per-pane scope, so the Worker protocol's rule to experiment against an isolated Herdr server is an instruction, not an enforced boundary.

- **Worker identity.** A process is a Worker of a posse home when it or any process it descends from was started with `POSSE_WORKER_HOME` naming that home or runs inside one of its Sandboxes, or when its `HERDR_PANE_ID` is a Task's pane there. Ancestors are read from `/proc` (Linux; elsewhere only the process itself is checked), so `env -u`, `cd` and subshells do not shed the identity. A Worker opens the store read-only for inspection commands, and Lead-only and User-only commands refuse it with `lead_only` or `user_only`. Only a working `pr` Change Worker (or the Worker of a workspace Task with a PR-mode member named by `--repo`) may use `posse publish`; it takes no refspec or merge flags and pushes only that repository's recorded Task branch without force.

## 14. Merge

The frozen delivery mode controls publication (section 25). `autonomy.merge` or explicit User approval controls the merge effect.

`posse merge <task>` for a `done` change Task records the heads that done declared as `gated_sha` and merges nothing. `posse merge <task> --execute` writes a `merge` action and, for each member with commits, in the order the Brief lists them:

1. checks that the delivered head equals the declared head: the Task branch for `local`, the forge PR head for `pr` and `greenhouse`; otherwise `branch_moved`;
2. for `pr` and `greenhouse`, checks that the latest PR observation at that head is open, green, `MERGEABLE` and not awaiting review; otherwise `checks_not_green`. For `greenhouse` it also reads the Worker's latest Greenhouse run through `greenhouse axi` and requires `ci-ready` with that head delivered; otherwise `greenhouse_not_ready`;
3. merges: `gh pr merge --match-head-commit <head>` (GitLab: `glab mr merge --sha <head>`), or for `local` fetches the head from the mirror into the Project root and merges it into the frozen target branch. When the root checkout is on the target, it runs `git merge --no-edit` there, which fast-forwards when it can; a checkout with tracked changes or colliding paths refuses with `merge_target_busy`. Otherwise it merges in a temporary worktree of the root and moves the target with a compare-and-swap `git update-ref`.

A member behind its target or in conflict (`BEHIND` or `CONFLICTING` on the forge, a conflicting local merge) merges nothing: the action ends with outcome `deferred` and Posse queues one message to the Worker per target head: "Your branch is behind `<target>` or conflicts. Update it, run `posse publish`, then `posse signal done`." A workspace Task whose later member does not merge ends `partial`, naming that member; the next `posse merge --execute` merges the rest. Every merge that ends without merging raises `merge_blocked` with its reason. A forge merge leaves the Task `merging` until the PR watch sees the merge.

- `--execute` requires `autonomy.merge = "auto"` or `--user-approved "<User's words>"`, stored in `approvals`. Otherwise `merge_approval_required`, checked before any state change or Notice. Every merge also requires no outstanding `changes_requested` Review verdict. Local merges hold the repository sync lock, so checkout sync never runs during one. These checks apply with User approval and `autonomy.merge = "auto"` alike. An interrupted `merge` action runs again from the start; its checks and merges are idempotent.
- `posse publish [--repo <member>]` pushes the committed Task branch and opens or reuses a PR/MR for its frozen target. A dirty Sandbox does not block publication. `posse signal done` reports `uncommitted_changes` if the tree is still dirty. Reuse leaves the existing title and body untouched, even when the forge still shows an earlier head. Merge checks the exact head.
- On creation, Posse uses the title saved by `posse retitle` or the Brief title. It renders the seven-section template from the summary, member issue links, commits, verification, proof, risk and documentation checklist. Repeated `--verify`, `--proof` and `--risk` values stay in order.
- A normal push never forces an update. For a single repository, `--rewrite --user-approved "<User's words>"` uses `--force-with-lease` pinned to a previously published Task head and records both heads and the quote in a `branch_rewritten` Notice.

- Git refs are always passed fully qualified from the Task's recorded branch (`refs/heads/<branch>`); new Tasks use `refs/heads/posse/t<n>`. This prevents a tag of the same name from being merged.
- `merging → merged` is observed by reconcile: the local merge result, or the PR watch below.

**Posse daemon.** One hidden `posse _daemon` per Posse home runs the watch pass of every Project that is up: not down, not parked, with a Lead workspace. It takes a POSIX record lock on `<home>/daemon.lock` and exits at once if another daemon holds it. Only `posse up` and `posse update`, through the `posse setup` it runs with the new binary, start it. With a `systemd --user` manager it runs as the transient unit `posse-daemon-<sha256(home)[:12]>.service` with `Restart=on-failure` and `RestartSec=5s`, so a crash or `kill -9` restarts it; without one it runs in its own session, logs to `<home>/daemon.log`, and nothing restarts it. It exits 0 once no Project is up, which the unit does not restart; `posse down` of the last Project stops it and waits for it to exit, and `posse update` stops it before replacing the binary. Setup also stops the per-Project `posse-watch-*` units of earlier releases. The daemon has no Herdr pane and does not open a login shell. Each pass reconciles the Project, admits queued Tasks into free Worker slots, reconciles PRs and tears down merged Tasks; passes run two seconds apart and never overlap. A Project whose Tasks are all torn down, or failed or lost without a PR, gets a full pass once a minute; between those, each tick makes one indexed read to find new work. The hidden `posse _watch-pass` writes a request token to `<home>/daemon-pass.request`; the next pass starts at once, and the command returns after that pass records the token in `daemon-pass.done`. E2E fixtures use it to run a pass on demand. Each pass also wakes the Lead (section 9). `posse doctor` reports the daemon PID and unit. Pass failures retain the existing visible `pr_watch_failing` behavior; the daemon logs and retries transient store contention on the next pass without a Notice. When a held restore, a deferred recovery, an unavailable Herdr or contention keeps the reconcile pass from completing for two minutes, the daemon raises one `reconcile_blocked` Notice naming the cause; a completed pass ends the episode. A queued Task's `wait_reason` names that cause while a Worker slot is free. A foreground command that defers reconciliation because its bounded SQLite budget is exhausted continues from durable state and warns that output may be stale. When the recorded Lead pane has been absent for one hour and no Worker is active, the pass parks the Project: the daemon stops serving it without changing Tasks, Notices or Decisions. `posse` and `posse list --all` show `parked` and the reason; `posse up --all` skips parked Projects and names them, while `posse up` in the Project folder resumes one.

**PR/MR watch.** Every Task with a `pr_url`, and every unmerged workspace Member with one, is watched in every state until the forge reports it merged. Each poll sends one `gh api graphql` request per GitHub repository and one API read per GitLab merge request. It reads state, head, base branch, mergeability, merge state, review decision, merge commit and the required checks. Each delivery keeps one row in `pr_observations`, updated in place. Every Notice is raised at most once per kind, PR and head, so repeated polls of the same state raise nothing. A merged request must target the Task's or Member's frozen branch. A merged head that differs from `gated_sha` still merges the Task; the `pr_merged` Notice then carries `merged_head_differs` and the declared head. A `merge_ready` Notice is raised once per Task and declared heads when a current done passes the merge checks above (a `local` Task at once), under either `autonomy.merge` value, and only when no outstanding Review verdict requests changes. An invalid PR URL that points at an issue raises one `pr_closed` Decision to replace the URL or discard the Task. Reconcile polls when the Project's last poll is older than `defaults.pr_poll` (default `2m`), and the daemon polls at that interval. A poll with any failure counts toward one Project-level `pr_watch_failing` Notice after three consecutive failing polls; a clean poll resets the streak. In a workspace the daemon polls each Member repository in its own goroutine, so a stalled forge of one Member never delays another, and records a failing Member's last error as its `pr_poll` maintenance error in `posse project show`.

| Observed | Notice | Task effect |
|---|---|---|
| PR reported by the Worker (or created by legacy `posse merge`) | `pr_opened` | stays `merging` |
| required checks fail on a head and no check is still running | `pr_checks_failed`, with failing check names and URLs; for `pr` delivery, one queued Worker message per head (section 25.3) | stays `merging` until the message is delivered (Task → `working`) |
| all required checks pass on a head matching `gated_sha`, reviews allow merging, and Task is `done` or `merging` | `merge_ready` | state unchanged |
| review requests changes | `pr_changes_requested`, with the review summary | stays `merging` |
| Forge reports a conflict or blocks a behind PR | `pr_conflict`; no `merge_ready` | stays `done` or `merging` |
| merged (by posse, by the User on the forge, or by anyone) | `pr_merged`, with `merged_head_differs` when the merged head is not `gated_sha` | any non-merged state → `merged`; `merged_ref` is the merge commit; the Worker is interrupted during Teardown |
| closed without merging | `pr_closed` | keeps its state and branch; raises a `pr_closed` Decision to reopen and relaunch or discard; polling stops for this PR |

A plain `posse send` attempts a PR refresh within the existing reconciliation budget. If refresh completes and reports a merged PR, `send` refuses with `pr_merged` and the Task Merges. If refresh times out or errors, send proceeds using the last persisted observation. `send --queue` and `send --interrupt` skip PR refresh; interruption is independent of forge latency and store maintenance. A merging Change Task accepts a follow-up `posse send <task> <message>` even before `pr_checks_failed`, `pr_changes_requested` or `pr_conflict`. When durable submission begins, the Task returns to `working`, clears `gated_sha`, and keeps its branch and PR; after the next done Signal, the Lead runs `posse merge` again. If a `merge --execute` intent is still running, `posse send` refuses with `intent_active` and help rather than interrupting the merge.

Posse detects the forge from the repository's `origin` host. It recognizes `github.com` and `gitlab.com` directly. For other hosts, it checks `gh` and `glab` authentication with a two-second timeout. If detection is inconclusive, the error names `repositories.<repository>.forge`. Use the workspace Member name or, for a single-repository Project, the Project name. The override accepts `github`, `gitlab`, or `auto`. It appears only with `posse config schema --all` and `posse config show --all`.

Existing `defaults.forge` values and the Project shorthand `forge` still work, but `posse config show` warns about them and `posse config set` rejects them. To keep an explicit forge, set the repository override for each affected repository before removing the legacy entry. To return to auto-detection, remove the legacy entry and any explicit repository override. Run `posse config unset defaults.forge` for User config or add `--project <name>` for Project config.

GitLab merge uses `glab mr merge --sha <gated_sha> --auto-merge=false` with squash or merge-commit. GitLab rejects `merge_method = "rebase"` before pushing or merging, since server-side rebase changes the pushed source branch; use squash or merge. A new commit pushed after a fix resets the check status to pending, so a later failure or pass on the new head produces a fresh Notice. `posse show <task>` includes a `pr{url,state,checks,review,mergeable,updated}` row, and home shows the PR state in the Task row. A retryable `pr_forge_probe_timeout` is not cached by Watch; it counts as a failing poll and is retried at the next one.

**Keeping the Project checkout current.** The User never has to leave the Lead to `git pull`. After any Merge (a local merge, or `pr_merged` from the PR watch), and during reconcile when the last fetch of the Project is older than `defaults.pr_poll`, posse fetches only the frozen target branch into `refs/remotes/origin/<target>` with tags disabled, then brings the local default branch up by fast-forward only. Sync holds the canonical Project-root path plus the local and remote default-ref leases; an overlapping writer causes a visible skipped checkout instead of an unsafe Git effect. A failed fetch is not evidence that origin is ahead: it never raises `root_behind`. Failures are counted consecutively per repository; after three, one Project-level `root_fetch_failing` Notice coalesces the failing repositories. A successful fetch resets that repository's streak, updates the Notice to retain only still-failing repositories, and acknowledges it when none remain above the threshold.

- the root checkout is on the default branch with no tracked local changes: `git merge --ff-only refs/remotes/origin/<default>`. Untracked and ignored files do not block the fast-forward unless an incoming path overlaps them;
- when that root checkout is on the default branch, a tracked local change blocks the fast-forward even when it does not overlap incoming changes. An untracked or ignored path that an incoming change would overwrite also blocks it. In either case, posse leaves the checkout untouched and names the blocking paths in the `root_behind` Notice;
- the default branch is not checked out: `git fetch origin <default>:refs/heads/<default>` (no `+`, so it can only fast-forward);
- after a PR/MR merges into a non-default frozen target, the same safety checks fast-forward that target branch to `origin/<target>`; config changes after Task admission do not change its target;
- otherwise (another branch checked out, or local commits that are not on `origin`): posse changes nothing and raises one `root_behind` Notice per new upstream head, saying how many commits behind and why it could not update. `posse sync` retries the same rules once the User is ready.

posse never merges, rebases, stashes or resets in the Project root; the User's own work there is never touched.

Review findings (from a Review Task's Report): with `autonomy.review = "lead"` the Lead decides and reports its decisions to the User as a summary; with `ask` the Lead asks the User. This controls disposition only, not required evidence or merge authority.

Never allowed under any Autonomy: force-push, deleting a branch or worktree that has not Merged, touching secrets, acting outside the Brief.

## 15. Teardown

`posse teardown <task>`:

- For Sandbox Tasks, ordinary `posse teardown` releases only `merged`, `reported`, and a `failed` Task whose Worker never received its Brief and left no work; discard of unmerged `spawning`, `working`, `needs-decision`, `blocked`, `stalled`, `done`, `merging`, `failed`, `lost` or `reported` work requires `--discard --user-approved "<quote>"`. `merged` Tasks cannot be discarded through this command or a recovery Decision. An answered unrecoverable-Orphan Decision may discard only its unmerged Orphan during normal merged Teardown.
- A Lead can cancel working or needs-decision Tasks with `posse teardown <task> --discard --user-approved "<User's words>"`. Before approval or signals, bind the current Worker launch and its proved descendants to process-start identities and Linux pidfds. Interrupt with SIGINT, then terminate with SIGTERM and, if needed, SIGKILL. Never signal a replacement or newly observed process. Unverifiable identity or missing pidfd capability refuses and preserves the Sandbox. Persist bindings in the intent so crash recovery cannot retarget another instance.
- Before pane or Sandbox teardown, validate every recorded unmerged PR or Member MR against its forge. A preflight `MERGED` result refuses before approval is recorded; `CLOSED` is accepted; `OPEN` is closed through the forge and freshly read again. A later `MERGED` result also refuses before pane closure. Record the verified closure observation. Any lookup, close or verification failure keeps the Sandbox held and leaves panes open. A merged Task's merged PR is not a discard target when an unrecoverable-Orphan Decision disposes of separate unsaved work.
- Herdr 0.9.1 has no atomic pane-close precondition. Approved discard rechecks the server generation, pane topology, launch name, retained shell identity and shell-only foreground immediately before `pane.close`; a mismatch refuses and preserves the replacement. Stale lifecycle authority is cleared with its source and sequence only after rechecking the foreground. It never closes whole tabs or workspace groups. Normal Teardown still requires natural pane removal and refuses a surviving pane with `herdr_conditional_close_unavailable`. The check-to-signal and natural pane-removal races remain because Herdr cannot condition signaling or closing on a verified process instance. Process-presence scans are also non-atomic with Git reset: a process can attach to the Sandbox after the final scan and before reset. Posse has no host-level process/path fencing operation to eliminate that race. A stale linked workspace may also reappear after server restart; recovery refuses to reuse its Sandbox until the stale shell pane is inspected and removed. Eliminating these limitations requires Herdr conditional-close/process-generation APIs and host-level path fencing. Teardown never uses `worktree.remove`, which would delete the Sandbox.
- Deletes a merged local branch only when it is an ancestor of the Task's frozen target branch or its recorded PR head is merged and the branch tip still matches that head (including squash/rebase merges). If a PR branch advanced after merge, preserve that follow-up work. An approved discard removes the branch only at the SHA recorded with the approval.
- `defaults.delete_branch_on_merge` (default `true`) and its per-Member override `repositories.<member>.delete_branch_on_merge` are frozen at admission. When the frozen value is `false`, Teardown, `posse clean` and `posse pool prune` keep the merged Task branch locally and on origin; an approved discard still removes its branch.
- Releases the Sandbox (section 12). Before resetting a discarded Task's Sandbox, record its branch tip SHA in the `approvals` row, so the discarded commits stay recoverable by SHA until Git garbage-collects them.
- Stops the Task's processes (section 12). For approved discard, persist the User quote in the intent, close and verify recorded unmerged PRs, then stop the Task's processes. Capture its final branch tips after shutdown, including commits completed during interruption. Refuse while residual Sandbox or scratch processes remain; keep the Sandbox held and make discard retryable. Preserve a Report and its attachments; for Research Tasks, write an immutable `report-manifest.json` and persist its exact digest before releasing the Sandbox. Capture each approved discard tip as a Git bundle under Task artifacts, delete Task scratch, then release its Sandbox. A PR lookup, close, verification, process, scratch, or discard-capture failure keeps the Sandbox held. Teardown removes a merged branch only when its merged head is confirmed or its exact `MERGED` PR observation matches; it preserves advanced branch tips. Bundles and Reports expire under `[retention] task_artifacts`.
- Is idempotent: every step tolerates having already happened (tab or pane gone, branch gone, Sandbox already idle, scratch already removed), so rerunning `posse teardown` after a crash finishes the job.
- Retry only retryable failures. Deterministic refusals (for example, a merged PR, invalid approval or changed Task/Worker identity) are non-retryable; correct the cause or obtain a fresh User Decision before trying again.

**Which panes are the Task's.** From one fresh snapshot, the Task's tabs are those holding a pane labeled with the Task's `pane_label`. A pane belongs to the Task when it carries that label, or it is an unlabeled pane in one of the Task's tabs **and** its cwd (symlinks resolved) is inside the Task's Sandbox. A linked Worker child is recognized by both its worktree checkout path and a labeled Task pane. A live agent in a candidate must be one of the Task's launches (`agentName`). Recorded pane, tab and workspace ids are never trusted alone: Herdr renumbers them when it restores a session and reuses workspace ids. Any other pane in the Task's tabs is a **foreign pane** (for example one the User split off to look around); panes in other tabs, including the Lead's and sibling Workers', are neither.

**Closing.** Before shutdown, record Task and foreign panes from a fresh snapshot. Normal Teardown closes the panes of a completed Worker whose shell is idle, then stops the Task scope; Herdr removes a pane once its shell exits. Teardown signals no process outside the Task scope and the process groups of the Task's panes. If a Task pane remains or a process still references the Sandbox or Task scratch, keep the Task and Sandbox held and create a `teardown_incomplete` Notice. Before applying a `pr_closed` Decision, poll the forge again and proceed only if the PR remains `CLOSED` and the Task remains unmerged. Preserve Reports and attachments before removing scratch. A stale linked workspace may reappear after server restart; recovery refuses to reuse its Sandbox until its shell pane is inspected and removed.

**Automatic Teardown.** A merged PR triggers automatic Teardown regardless of `auto_teardown`. Concurrent attempts do not raise a `teardown_incomplete` Notice for an active Teardown intent. A CLI reconciling while another process tears down a merged Task waits for the intent to finish, then reports `teardown_in_progress` if it still runs instead of presenting a half-torn-down Task as ready. A command that acts on one Task waits only for that Task's Teardown. Local `merge --execute` succeeds only when Teardown completes; it accepts a Task already in `torn-down` without repeating Teardown, and returns an error if a competing attempt ends while the Task remains `merged`. After interrupting the Worker, Posse snapshots commits beyond the merged head and tracked or non-ignored untracked edits as one commit on `<task-branch>-orphan`, then releases the Sandbox and raises an `orphan` Decision: open a new Task from that branch or discard it. Ignored artifacts are not snapshotted. Task-owned processes stop before the snapshot. Committed member work not merged into that Member's frozen target branch is also an Orphan, even if its worktree is clean. An unrecoverable Orphan snapshot or Report-attachment preservation failure raises an `orphan` Decision to repair the Sandbox or approve discarding its work. Applying the approved discard completes Teardown and obsoletes that Decision. A failed attempt raises one `teardown_incomplete` reason and is retried on each reconcile tick even if that Notice remains unacknowledged. The Task never returns to `working`. With `auto_teardown = "finished"` (default), posse tears down other Tasks by itself as soon as they are `merged`, or `reported` and the Lead has acked its `task_done` Notice (the Report lives on in the home). `merged` limits it to merged Tasks; `never` leaves every Teardown to the Lead. Unmerged Tasks are never torn down automatically: their work and Worker may still be present. The Lead may cancel a live Worker only with the User's explicit discard approval and verified exact-instance shutdown. `posse doctor` reports the bytes used under POSSE_HOME, including scratch, Pool, Project artifacts and state, the User's shared Go cache without deleting it, and the managed Worker cache.

**Orphan panes.** Reconcile also looks for panes labeled `posse:<project>:t<n>` whose Task is `torn-down` or unknown to the DB. Those of a `torn-down` Task pass the same ownership checks and are closed automatically. Unknown ones are never closed automatically: they raise one `orphan_pane` Notice, and `posse pool prune [--yes]` (a dry run without `--yes`) closes them after the ownership checks.

- Keeps `brief.md`, `launch.md`, `report.md` and all DB rows.

## 16. Lead lifecycle

`posse up --all` restores every Project that is not down, or only those `up.projects` lists (section 17). Use one Project per Herdr workspace: each Project has one Lead in its own workspace. To run several Projects, open a separate Herdr workspace at each Project root and run `posse up` there. `posse up [--<kind>] [--replace] [--name <n>] [--yes]` from a shell pane inside a registered Project, a Git repository, a folder whose direct subfolders are repositories, or any other folder (a Directory Project, section 24), inside Herdr (`HERDR_ENV=1`, else `not_in_herdr`); never from inside a Sandbox (`lead_only`):

Lead startup and a Lead restore share a per-Project claim, so only one can start or replace a Lead at a time. A competing `posse up` fails with retryable `lead_starting` and identifies the holder, PID, claim time and two-minute expiry. `--replace` does not preempt a restore: the current start may already be changing the Lead pane or starting an agent, and there is no safe cancellation fence. Claims are released by their owner, transient SQLite contention during release is retried, and claims held by a dead process can be reclaimed immediately on procfs systems; otherwise stale claims become reclaimable after two minutes.

1. Refuses with `lead_workspace_conflict` if the caller pane is another Project's Lead pane or the target Herdr workspace already contains another Project's Lead pane. The error tells the User to open a new Herdr workspace at this Project's root and run `posse up` there. This check runs before startup changes Lead pane or workspace metadata. `posse up --all` applies the same check before recovery changes pane or workspace state and lists conflicting Projects under `failed_projects`. Registers the Project if needed: it detects the folder's shape (section 24), prints what it found and asks one `[Y/n]` in the terminal before saving. Without a terminal it refuses with `confirmation_required` (help: `posse up --yes`); `--yes` saves without asking; `n` refuses with `registration_declined`. The question comes after the kind, config and Herdr checks, so a refusal for another reason never asks first. A folder that is neither inside a repository nor a workspace is detected as a Directory Project and registered without `git init`. After the User initializes Git there and `posse project scan` converts the Project to a repo Project, until the default branch has its first commit, each Sandbox starts its Task branch as an orphan, idle Sandboxes wait on the unborn branch `posse/unborn`, and the first local Merge fast-forwards the default branch to its first commit. When `origin` is configured, a Task starts from the fetched `origin/<branch>` tip even if the local default branch is behind. Without `origin`, it starts from the local default branch. A `posse start` whose default branch has no commit, locally or on origin, refuses with `default_branch_missing` before admission, so no Task fails and no Sandbox breaks.
2. Chooses the kind: a `--<kind>` flag (`--claude`, `--codex`, `--pi`, one flag per kind Herdr recognizes; at most one), else the recorded Lead kind when it is still configured, else the Project's `lead.kind`, else the global `lead.kind`, else the sole available kind (Herdr manifests first, configured kinds on PATH as fallback). With zero or several, return `lead_kind_required` listing available kinds. Output includes `kind` and `kind_source`; the automatic selection is not saved to config. The Profile is `lead.profiles.<kind>` when set, else the bare kind with no model or effort args.
3. If a live Lead exists: without `--replace`, refuse with `lead_running` (naming the agent Herdr detects in its pane, and the pane; help: `posse up --replace`). With `--replace`, stop its agent, keep its pane open as a shell, and clear its Lead label and metadata. The Lead holds no state, so only its conversation is lost; the output says so.
4. Make the calling pane the Lead pane and label it `posse:<project>:lead`. Clear that label from every other pane.
5. `agent.start` requires an available shell, but `posse up` is still running in the caller pane. One composer builds the complete Lead instructions for both `posse lead` and startup/restart: bundled default workflow guidance, User and Project preferences with source headers, then generated runtime obligations. The same composed text is printed and injected; preferences may change default workflow advice but cannot grant authority or override runtime obligations. Before writing or constructing system-prompt arguments, startup checks the complete injected instruction, including preferences and workspace guidance, against a 7,500-token budget measured as 4 bytes per token (30,000 bytes), not a model tokenizer. Oversized instructions fail with a stable error that names their byte size; Posse does not truncate them or start the agent. After printing its result, the CLI replaces itself with the configured agent process and its full arguments: the kind's `auto_approve_args` when `lead_auto_approve` is true, its `lead_args`, the Lead instructions through `system_prompt_args` when the kind has them, and the Lead Profile's arguments. `lead_auto_approve` defaults to true for claude, codex and OpenCode; set it false per kind to preserve approval prompts. Pi has no permission system. Restart uses this same launch path. A `pi-extension` kind also gets `--extension <home>/projects/<p>/lead-pi-extension.ts`, regenerated on every start. OpenCode gets a regenerated Lead-only plugin at `<home>/projects/<p>/lead-opencode-plugin.js`, injected through the process's `OPENCODE_CONFIG_CONTENT`; no User config file or global plugin is changed. Its `--prompt` opening turn creates a session for the plugin without typing into the pane (verified with OpenCode 1.18.32 TUI and isolated session storage). Herdr has no `agent.start` environment parameter, so a restarted Lead exports the inline config in its own shell before starting OpenCode. A `codex-queue` kind also gets an opening prompt as its start argument, because codex creates the session that `codex queue` needs only on its first turn. Herdr detects and tracks that process; a short detached Posse finalizer assigns the canonical name `posse-<project>-lead-<lead_launches>`, delivers the fallback `Run \`posse lead\` and follow it.` prompt for a kind without `system_prompt_args`, and redelivers eligible Notices.
6. Record the calling pane and its workspace as the Project Lead location, and the Lead's kind and session.

`posse attach --pane <pane-id> --session <session-id>` attaches an existing Claude, Codex or Pi session in a registered Project as its Lead. It does not start a replacement agent. The User supplies both IDs. Posse verifies that they identify the same live session in the current Herdr generation, then sends the composed Lead instructions to that unfocused pane. Posse refuses focused or blocked panes, stale sessions, changed generations, and session mismatches before binding. Other integrations are unsupported; use `posse up` to start a Lead with a supported integration. `attach` and `up` share a per-Project start claim and refuse while the Project has a live Lead. `attach` also uses the one-Lead-per-Herdr-workspace guard and refuses a workspace containing another Project's Lead.

**Recorded Lead.** Posse records the Lead's agent kind and session when it launches a Lead and whenever a reconcile of the current Herdr generation observes the agent in the Lead pane; a missing session keeps the recorded one for the same kind. With no live Lead, `posse up` without a kind flag and a restore start the recorded kind and resume its session through the kind's `resume_args` (a Codex opening prompt stays the last argument). A kind flag naming another kind, `--replace` or a recorded kind no longer configured starts a new conversation; `posse down` keeps the kind and forgets the session. `lead.kind` applies only when nothing is recorded.

A registered workspace Lead uses the saved Member list and does not rescan Member repositories during startup. Registered Project startup reconciles local Task and Sandbox state without fetching Git data, invoking forge CLIs or checking GitHub for an update. An interactive `posse up` from a versioned binary offers an update only from a fresh local cache; `posse update --check` performs the explicit release lookup. Interrupted PR-creation recovery stays durable until the Lead agent runs, then Watch retries it. Sandbox Teardown resets to the last fetched default-branch ref without fetching; acquisition refreshes origin before starting new work. Watch performs checkout and PR maintenance in the background. `posse project show` reports each Member's last checkout status, check time and reason, including an offline or otherwise unreachable Member. `posse project scan` is the explicit operation that refreshes workspace membership and saved repository facts.

There is at most one Lead per Project and one Project Lead per Herdr workspace. `posse doctor` warns when a snapshot shows multiple Lead panes in one workspace. Its pane title is `Lead: <project>`; `display_agent` shows the resolved harness before startup and the detected harness afterward, including recovery and reconciliation of existing sessions. Identity does not affect these fields. The Lead rebuilds its picture from `posse` after any restart.

**First outcome.** The Lead chooses the lightest workflow that can verify the outcome. A clear implementation request can go straight to one Change Brief; Research Tasks, specifications, tickets and separate review Tasks are optional, not prerequisites. Before writing a Brief, startup instructions and `posse lead` guide the Lead to discuss substantive intent, scope, trade-offs and acceptance only when an unresolved choice could change the work, following User and Project preferences. The Lead investigates repository facts before asking, bundles consequential questions, treats tentative ideas as suggestions rather than permission, and resolves mechanics silently. One-off permission never becomes standing Autonomy. Before the first Start, the Lead briefly states the deliverable, verification, permitted effects and return conditions. Identity, Profiles, Dispatch Rules, timing and Pool tuning remain optional and are not prerequisites to the first outcome; the Lead offers personalization at most once afterward, using conversation history, and follows the User's language when `identity.lead.language` is unset. An explicit language, including `en`, wins; the schema default remains unchanged.

**Readiness.** Effective config and read-only checks produce an ordered `readiness` list: `forge_auth` for missing or unverifiable PR forge authentication, informational `autonomy_ask`, then `machine_setup` for pending setup changes. Each gap has a stable code, consequence, key, `user_only`, fix and informational marker; startup context and status (including compact output) recompute the projection on every read and omit it when no gaps remain. Readiness never probes forge CLIs or resolves workspace remotes: it uses fresh cached auth results and reports unresolved forge/auth state as informational. Explicit `posse doctor` performs live forge checks, deduplicated by host and concurrent, with the shared two-second forge-probe timeout; results are cached for five seconds by effective config and CLI environment. An explicit `github` or `gitlab` repository override skips auto-detection. A legacy override still does so when no repository override replaces it. Doctor keeps its legacy checks, ordering, help and exit behavior and reports current authentication state. There is no first-run flag or new table. Readiness does not grant authority or hide decisions in lowkey mode.

**Stopping an agent.** Herdr has no call that stops an agent, so posse reads `pane.process_info` and, when the foreground process group is not the pane's shell, sends that group SIGTERM, waits up to 5 seconds for the shell to return to the foreground, then sends SIGKILL and waits 2 more seconds. If the agent is still running, the command fails with a retryable `agent_stop_failed`. `relaunch` uses this; the Lead paths (`up --replace`, the Lead restart in `up --all`) stop the Lead with keys and its exit command so its pane stays a shell.

`posse project add [--name <n>]` registers the current repository, workspace or Directory Project folder the same way, without the question and without starting a Lead, so setup can configure it first. `posse project scan [<name>]` re-detects a workspace Project's members, or converts a Directory Project (section 24).

`posse project remove <name> [--yes]` unregisters a Project registered by mistake. It is a dry run without `--yes`. Only a Project that never had a Task or a Sandbox can be removed (`project_not_empty` otherwise), and not while its Lead is live (`lead_running`). It deletes the Project's rows and `~/.posse/projects/<name>/`, and never touches the repository.

`posse lead` prints the exact composed instruction text injected at Lead startup: bundled default workflow guidance, layered User and Project preferences, then runtime obligations generated from the current Project and harness. A clear implementation may go directly to one Change; Research Tasks, specifications, tickets and separate review Tasks are optional. Preferences may change workflow advice, but cannot grant authority, bypass evidence or override runtime obligations. The generated text scopes name, persona, language and form of address to User messages, and requires neutral English for Briefs, `posse send` instructions, reviews, decisions, Reports, commit messages, Signal notes and summaries, and other evidence. It requires `posse send <task> --file <path.md>` for any instruction longer than a few lines. User words are quoted verbatim only as intent, machine identifiers remain unchanged, and the Lead persona stays out of artifacts. Runtime obligations preserve the Lead delegation rule until its execution path changes, User-only Decisions and settings, Worker Signal completion, approval for Merge/discard, command mechanics, Notice handling, and safe recovery. The Lead passes `--name` with two to four lowercase kebab-case words that say what the Task does; `posse dispatch` and `posse start` generate a name from the first title words only when `--name` is omitted. `posse start <file> [--name <short>] [--queue]` starts the Task; `--brief <file>` is also accepted. At capacity, `--queue` durably admits a Task in `queued` without a Sandbox, pane or branch; inspect its wait reason with `posse show` and cancel it with `posse teardown`. `after: [t12:landed, t14:accepted]` adds typed local prerequisites, validated atomically and reported as queued wait reasons. Review readiness uses `review_of`. Ticketed Change Tasks query paginated native GitHub `blocked_by` relationships before starting; open blockers and incomplete or unavailable responses prevent dispatch with a visible wait reason. Refill checks blockers and remote Task branch availability only while a Worker slot is free, and records why it declined a queued Task. Commands other than Watch check at most one queued Task per free slot and skip recorded declines; Watch checks a declined Task again two minutes after its last check. `posse` and `posse list` show the recorded reason, and `posse show` checks blockers again. Ready queued Tasks are claimed and launched by caller-driven scheduler refill through existing CLI, plugin and Watch reconciliation; capacity is reserved atomically and the admitted plan is reused. Each launch runs in its own detached session (log: `projects/<name>/launch.log`), so interrupting the command that triggered refill does not interrupt the start. A start that still fails records its reason, shown by `posse list` and `posse show`; when no Worker received its Brief, Posse stops the pane's shell under Teardown's ownership checks, closes the pane and releases the Sandbox. `posse show <task> --full` renders frozen plan inputs as text. The name is display-only; the stored branch is `posse/t<seq>`. Preferences cannot enable unsupported Review or Git-delivery modes. The Notice rule matches the kind's `notice_delivery`; it includes the lowkey reporting contract and directs the Lead to use its harness delivery mechanism without polling. The command loop describes optional Brief fields `ticket:` and `refs:` for forge issue links: `ticket:` names the one issue a Change Task closes when its PR Merges, and `refs:` adds non-closing references. During compatibility, `issues: [<one issue>]` is accepted as the same ticket; multiple closing issues are rejected. Workspace issue numbers include the owning member name (section 13). It also explains that `posse send --queue` returns a queued result without running maintenance or steering mid-turn; `posse show` reports how long each queued instruction has waited.

`posse down`, run by the User in the Project folder, stops the Project without unregistering it. It refuses with `tasks_open` while a Task is running (`spawning` through `merging`) and with `user_only` from a Worker or a live Lead pane; a Lead pane whose agent has exited is a User shell. It records the Project down first, so the close events it causes raise no restore Notice, then stops the Lead agent, closes the Lead tab (only the Lead pane when a tab holds foreign ones; the caller's own pane stays open, unlabeled) and stops and forgets the Project watch. Watch shutdown is graceful so it cannot interrupt Teardown; retry `posse down` if it is still finishing maintenance. A down Project is skipped by `posse up --all` and never restarted by any other command; `posse up` in its folder clears it.

`posse down --plan` prints what a full shutdown would do and changes nothing: every Task with its state, the Tasks whose unmerged work would be lost, the open PRs that stay, and the pending Decisions and unacked Notices that stay. `posse down --execute --user-approved "<User's words>"` also runs from the live Lead pane; Workers and agents stay refused with `user_only`, and it refuses with `tasks_merging` while a Task is `merging`. It cancels queued Tasks, tears down every other Task, discarding unmerged work under the recorded quote while keeping recorded PRs open and pushed branches, then runs the shutdown above and closes the calling Lead's tab last, after all state is written. The `/posse-down` skill runs `--plan`, waits for the User's ok and runs `--execute` with the User's words.

A moved repository makes its Project `missing`; `posse project move <name> <new-root>` fixes it, preserving the Project's stable UUID.

## 17. Recovery

Work is never lost to a crash: commits live on the recorded Task branch, uncommitted work in the Sandbox, and the Brief in the home. This section makes sure a crash is also **noticed** and **resumable with one command**.

**Relaunch.** `posse relaunch <task> [--profile <name>]` stops or verifies the previous Worker, then claims the branch for the next attempt. The claim checks the expected head and advances its generation before launch. A head mismatch or unverified Worker refuses relaunch. `--profile` must name a configured Profile, as with `posse start`:

1. Allowed from `working`, `stalled`, `lost` and `failed` (a `failed` Task only if its Sandbox is still held), and from a `done` or `merging` Change Task whose Sandbox is still held, for example after a Herdr restart closed its pane. Restore never relaunches a `done` or `merging` Worker; only an explicit `posse relaunch` does. Writes a `relaunch` intent, and background message delivery waits for the Task while the relaunch runs.
2. Finds the Task's pane (by id, then label); if none, reopens the Sandbox in a new workspace exactly as `posse start` does and labels the new pane.
3. For admitted Tasks, uses frozen Profile, kind, model/effort, arguments, resume templates and selected skill/instruction inputs without rereading launch configuration. Explicit `--profile`, even with the same name, resolves current launch settings and appends a plan revision before execution effects. The revision links its predecessor's digest and atomically clears Task/member merge-head evidence; prior Signals retain their revision/digest as historical evidence. A failed or interrupted attempt keeps that revision for recovery. Legacy Tasks still resolve their stored Profile from current config. A recorded session resumes only when its owner kind matches the selected harness. If a legacy Task has no recorded owner, its stored (or frozen) Profile kind supplies it; another or unknown owner starts fresh. Before each relaunch, Posse runs the selected kind's `prepare` step when configured.
4. Stops any live agent in the pane (see Stopping an agent in section 16). When Herdr still holds a detected agent record for the pane, as it does after a detected agent exits (Herdr 0.9.1 rejects `agent.start` there and has no call that removes the record), opens a fresh Worker tab and closes the old pane, only while its shell is the foreground. Increments `launches`, and starts the agent with full Profile arguments. Each Launch Identity Record binds the attempted launch to its admitted revision (zero for legacy), including failed attempts. For legacy Tasks, a Profile change is recorded only after readiness; admitted Tasks already recorded it with the revision. Missing `brief.md` or `launch.md` files are restored from admitted inputs, not mutable source files.
5. Clears stale Git state in the Sandbox: removes `index.lock` only when no git process runs in the Sandbox, and reports an in-progress merge, rebase or cherry-pick instead of touching it.
6. Marks the Task's `undeliverable` messages `delivered`, then prompts one line pointing at a generated `relaunch.md`: re-read `launch.md`; inspect `git status` and `git log`; continue the Task; report with `posse signal`. It includes delivered Lead messages sent after the Brief in order, so the relaunched Worker also receives what its failed or lost predecessor never did, bounded to the most recent 32 messages and 1,200 bytes per message; later messages supersede earlier ones. Then moves the Task to `working`. A `done` or `merging` Task keeps its state, `gated_sha` and merge state instead; its `relaunch.md` tells the Worker to wait for Lead instructions, and queued messages are delivered once it is idle. A delivered follow-up reopens the Task as it does for a live pane.

**Quota fallback.** A Worker whose harness sends a `usage_limit` event is relaunched with its Profile's `fallback` through the relaunch path above, in the same Sandbox and branch, so its commits and uncommitted work carry over ([ADR 0034](adr/0034-quota-fallback-relaunches-in-the-same-sandbox.md)). The events are Claude Code `StopFailure` with `rate_limit` or `billing_error`, a Pi `agent_end` whose last assistant message stopped with an error or an `after_provider_response` with status 429, and an OpenCode `session.status` of `retry`. Codex reports no usage limit, so a Codex limit shows as `idle_without_report` and the Lead relaunches on another Profile. The message is the event's own text, and its reset (`resets 1:30pm`, `reset after 8m 25s`, `try again in ~158 min`, a JSON `reset_time`) makes it a resetting limit; without one it is a hard quota. Both fall back at once. One record per launch, claimed atomically, keeps concurrent observers from acting twice, so an event from an earlier launch never counts against the fallback launch. The fallback is read from the current config for the Task's current Profile, so a chain such as `opus -> sonnet -> codex` advances one link per exhaustion. Every outcome raises one `task_quota` Notice whose body says whether a fallback relaunch started. With no fallback, or when the fallback relaunch fails, Posse also raises a `quota` Decision for that launch: `relaunch` restarts the same Profile once the limit resets or quota is restored, resuming its session, and `discard` tears the Task down. The Decision states the reset text, and the Lead can continue at once with `posse relaunch <task> --profile <name>`, which makes the Decision obsolete. `posse show --full` lists the `quota_exhausted`, `quota_fallback` and `quota_decision` audit Signals.

**After a Herdr or machine restart.** Closing Herdr is usually deliberate, so Posse never restarts a Lead or Worker on its own ([ADR 0035](adr/0035-restore-is-explicit.md)). The plugin declares a `[[startup]]` hook that runs `posse _herdr_started` (by the absolute path recorded at `posse setup`). It, plugin events and other commands only detect the changed generation, or a closed Lead workspace group: they leave the recorded panes and Task states untouched, keep the generation pending, and raise one `restore_needed` Notice per episode naming the stopped Lead and Workers. The User runs `posse up --all` to restore every Project that is not down: it relaunches each stopped Worker through the relaunch path above (with full arguments and `resume_args`), starts the Lead in its recorded pane (or a new tab or workspace if it is gone) with the recorded Lead kind and session (section 16), ensures the Watch, and delivers one digest Notice listing what was restored. A Project whose Lead is already running keeps it. Herdr cannot start an agent in the pane running the command, so when `posse up --all` runs from a stopped Lead's own pane, it restores the Workers, reports that cause for the Lead and says to run `posse up` there. Concurrent restores use the recovery claim so they do not relaunch twice. When the User config sets `up.projects`, `posse up --all` restores only the Projects it lists, leaves the others as they are and lists them under `skipped_projects`; an empty list restores none. `posse config set up.projects` is User-only and refuses an unregistered Project name. `posse up` in one Project's folder restores that Project the same way, listed or not. `defaults.auto_recover` was removed; a config that still sets it fails to load with an error naming the replacement.

**Bounded Worker restore.** Each Worker has a persistent retry episode. `defaults.recovery_attempts` limits relaunch attempts during a restore (default 3); the budget is charged before launch, including attempts interrupted by a crash. Failed attempts wait `defaults.recovery_backoff` (default 5 seconds), doubling up to one minute; `posse up --all` reports `partial` and is rerun after that delay. `posse up` still starts the Lead while a Worker retry waits for backoff, then settles any interrupted explicit launch intent. A pending or exhausted episode keeps its budget across Herdr generation changes. A completed recovery is trusted only while its Worker pane remains live; a group close can reuse the same recovery generation, so a missing Worker is retried instead of being treated as recovered. Successful Workers are not relaunched again while another Worker retries. Exhaustion raises one `recovery_failed` Notice with the error and an explicit `posse relaunch <task>` escape hatch; acknowledgement does not re-arm it. Successful explicit relaunch resets the episode. `posse show` exposes its status, attempt count, next retry and last error. The Project generation remains pending while Workers retry, then advances even if a Worker exhausted its budget.

**Held restore.** Until the User restores it, a Project stopped by Herdr is held: plugin events and other commands leave its recorded panes untouched instead of marking its Workers lost. The hold ends without a restore once the Lead pane and every Worker pane a restore would relaunch already run an agent in the current Herdr generation, for example after a restore that failed only after bringing them all back: the next Watch pass, command or `posse up --all` adopts that generation, acknowledges the `restore_needed` Notice and starts or stops no agent. A missing Lead or Worker, or a Worker whose restore retry is still pending, keeps the hold. A down Project (section 16) is held without a Notice, and `posse up --all` lists it under `down_projects`. When no Lead workspace is left, `posse up` first makes the caller's workspace the Lead workspace, so recovered Workers open beside the new Lead.

**Interrupted commands.** `start`, `merge --execute`, `teardown` and `relaunch` record their progress in `intents` before each step with a side effect. Reconcile finishes or undoes an abandoned intent (older than its command's timeout, with no live process holding it): a `start` without a pane fails the Task and releases its Sandbox; a `merge --execute` whose frozen target branch already contains `gated_sha` moves the Task to `merged`; a `teardown` is simply rerun. Local Merge leases are reconciled only after recovery re-reads the target ref. The intent row is deleted when the command completes, and cannot finish while its resource leases remain unresolved. The passive Project Watch has a narrower boundary: it recovers only interrupted `merge --open-pr` intents after the Lead starts, and starts only the quota fallback relaunch above. It leaves `start`, `merge --execute`, workspace merge, `teardown` and `relaunch` to the next normal Project command, so a two-second poll does not take ownership of command-boundary side effects.

**While Herdr is down.** Read-only commands (`posse`, `list`, `show`, `pool`, `config show`) and `posse signal` work from the DB and disk alone and say that Herdr is unavailable; commands that need Herdr fail with a retryable `herdr_unavailable`.

**Losing the database.** Restore from a database backup. Back up `posse.db` and `blobs/` together so large Task plan inputs remain available after restore. Unreferenced blobs are not garbage-collected. After migration moves inline plan inputs, run `VACUUM` separately while Posse processes are stopped to reclaim database pages; Posse never runs it automatically. `posse` backs up the DB once a day with `VACUUM INTO ~/.posse/backup/posse-<date>.db`, keeping 7.

**Durability of files and deliveries.** `brief.md`, `launch.md`, `relaunch.md` and `report.md` are written atomically. A Research's `report-manifest.json` hashes the exact Report and saved attachment bytes and is persisted with the Task digest, Report reviews and any User acceptance in SQLite.

## 18. Setup, skills and hooks

Once per machine, `install.sh` runs six steps: check the system, choose a version, download and verify, install, choose where posse keeps its data, and prepare the agents with `posse setup`. On a terminal it asks one question, the data folder; Enter keeps `~/.posse` or the folder saved earlier. `--home <directory>` picks the folder without the prompt. `POSSE_HOME` overrides the folder for that run and is never saved. The installer accepts a new folder, an empty one or an existing posse home. It never moves data: to leave a home that holds data, stop posse, move the folder, then choose the new path. Without a TTY the installer keeps the saved folder and prepares the agents only with `--yes`. `--no-setup` installs the binary and changes nothing else. `install.sh --uninstall` removes the binary and the setup integration, and deletes the data folder and its pointer only after a `y` answer. The final step is `posse up` in a new Herdr workspace, where the Lead can walk the User through configuration. `posse setup` needs neither a Herdr pane nor a running Herdr server: it talks to Herdr only through the `herdr` CLI. It is idempotent, prints its plan and what it changed, and records its managed installations in `~/.posse/setup.json`. Posse edits the User's Herdr config only to remove its own earlier sidebar snippet (step 8):

1. Checks prerequisites: `git`, `herdr`; optional `gh`; lists available agent kinds (the kinds `herdr integration status` knows).
2. Installs the Herdr integrations for the kinds it finds (`herdr integration install <kind>`), which Herdr needs to resume their sessions.
3. Links the `posse-herdr` plugin into the User's Herdr (`herdr plugin link`; a running server picks it up immediately).
4. Creates `~/.posse/config.toml` when missing, holding the recommended workflow skills unless `--no-recommended-skills` is given; schema defaults apply without persisting detected kinds, Profiles or Identity preferences. Existing config is preserved.
5. Installs no global skills by default. `posse setup --global-skills` opts into installing them under `~/.agents/skills` and linking them into `~/.claude/skills/`. Existing unchanged Posse-owned copies are detected by their recorded hashes; `posse setup` and `posse doctor` offer `posse setup --remove-global-skills`, which removes only unchanged owned files after the explicit command. Modified and foreign files are preserved.
6. Merges a SessionStart hook running `posse _context` into `~/.claude/settings.json` and `~/.codex/hooks.json`, keeping every existing hook and the file's formatting, written atomically. It removes the PreToolUse `posse _guard` hook and the pi `extensions/posse-worker-guard.ts` that releases before #1629 installed; `posse _guard` remains a command that exits 0, so a hook left in a file setup cannot write allows every tool call.
7. When pi's agent directory (`${PI_CODING_AGENT_DIR:-~/.pi/agent}`) exists, installs `extensions/posse-lead.ts`, a copy of the Pi Lead extension. Pi loads that copy on every start, so a Lead that Herdr resumes as a bare `pi` keeps its Notice receiver. It runs only where `posse _pi-lead` confirms the recorded Lead pane of a Project whose Pi Lead uses `pi-extension`, and only when the process was not started with the per-Project `lead-pi-extension.ts`.
8. Removes the Herdr Agents row layout (`[ui.sidebar.agents]`) that earlier Posse versions wrote, when it is exactly the Posse snippet (current or legacy variant), and reports it in one line. A customised `[ui.sidebar.agents]` is left untouched with a note that it is now unused. A symlinked config is never written. `--sidebar-layout` and `--no-sidebar-layout` were removed and fail with a usage error. Sub-workspace placement ([ADR 0039](adr/0039-repository-workers-open-as-herdr-worktree-children.md)) replaced the layout.
9. Offers the recommended workflow skills when an existing config has no `[skills]` block. It writes the full set after a `y` answer or `--recommended-skills`, never with `--no-recommended-skills`, `--check` or without a TTY. `posse skills add` picks individual skills; `posse setup --check` and `posse doctor` report recommended skills missing from config.

### Create a Herdr workspace

Herdr's default shortcut to create a workspace is `Ctrl+B`, then `Shift+N`. If you customized Herdr's key bindings, use the shortcut assigned to `new_workspace`.

`posse setup --check --exit-code` exits 3 when required setup would change the machine and 0 when nothing is pending, which is how `install.sh` decides whether to apply it. Optional global skills are not pending setup. `--human` only changes the display: a checklist for people instead of TOON, one line per area (`+` will be added, `✓` done, `-` already set, `!` needs the User, `✗` blocked), which `install.sh` shows. `posse setup --uninstall` removes exactly what `setup.json` lists and never touches `~/.posse` data. `posse doctor` reports Posse-owned global skill copies that can be removed, any global `posse-*` skill that shadows the role snapshots, review Dispatch Rules that resolve no usable Profile, stale optional skills or hooks, a failing plugin hook (from Herdr's plugin log), missing integrations, group-close risks from other repository primaries and unverified Claude Code function-hook versions.

**`posse _context`** prints role context only when the pane is a posse Lead or Worker (which command to run next: `posse lead` or `posse brief`, and the Task id); anywhere else it prints nothing. It runs in under 20 ms. The hook fires on session start, resume and compaction, so an agent never loses its role.

**Skills** are thin: the CLI owns every instruction that must be exact, and the skills point to it.

- `posse` (agent-triggered): what posse is, how to tell the role from the pane (`posse _context`), and where to go next (`posse lead`, `posse brief`, `posse up`, `posse --help`).
- `posse-setup` (User-invoked `/posse-setup`): an optional full tour, beginning with the faster path of `posse up` and a first request. It interviews at three scopes: machine (verifies `posse setup --check` and applies pending changes), global config, then per Project (`posse project add`, `posse config set --project`), and ends with `posse doctor`. It reads `posse config schema`. For User-only keys, outside a Lead pane it gives the User the exact `! posse config set|unset ...` command; inside the Lead conversation it writes only after explicit consent with `--user-approved "<User's words>"`. Workers cannot write config.
- `posse-down` (User-invoked `/posse-down`) previews and, after the User's ok, runs a full shutdown of a Project's Tasks, Lead and Watch; `posse-update` (User-invoked `/posse-update`) guides update and Lead restart. Shutdown and update installation are User-only; the read-only `posse update --check` may run from a Lead.
- Intake skills (agent-triggered by the User's plain words; a Worker follows its Brief instead): `posse-whats-next` gives one next step, `posse-catch-up` reports read-only status, `posse-enlighten-me` explains how or why, `posse-research` splits a question into read-only Research Tasks, `posse-brainstorming` develops a thin idea, `posse-sharpen` locks an idea into a lock card and Cut list for the Spec stage, `posse-spec` turns a done lock card into a spec the User approves by area and publishes it as one parent issue, `posse-arena` scores 2-3 independent design candidates from read-only Research Tasks for a large one-way-door decision, `posse-tickets` groups a locked spec into the fewest tickets the User approves and publishes them as sub-issues of the spec issue, `posse-triage` checks that open issues are still real, sorts out fixed, duplicate and deferred ones and groups the rest for Build after one User approval, `posse-build` turns approved tickets, triage groups or a diagnose fix into Change Briefs that the User approves as one set and proves the spec end to end after they merge, `posse-board` opens a Lavish kanban of every Task and `ready-for-agent` issue where a confirmed start becomes a one-ticket Brief, `posse-diagnose` turns a bug report into a reproduced root cause, and `posse-better-each-day` consolidates friction into upstream issues and proposed skill edits. Session drafts live at `POSSE_HOME/projects/<project>/drafts/<topic>.md`. Each skill ends in a User decision; implementation goes through a Brief and `posse start`.
- Worker skills (agent-triggered inside a Worker; a Lead never edits code): `posse-deslop` removes AI slop and `posse-no-comments` removes needless comments from only the lines the branch added or changed before each publish.
- Writing skills (Lead and Worker): `posse-technical-writing` sets the structure and sentence rules for technical prose and `posse-unslop` removes AI tells, each with a language-neutral core plus English and Vietnamese catalogs. In a branch they cover only the prose the branch added or changed.

Every Posse-launched session loads the platform skills `posse`, `posse-setup`, `posse-down`, `posse-update` and `posse-better-each-day`. Workflow skills load only from the `[skills]` config block, one list per role: `lead` for the Lead, `change` for Change Task Workers including their CI and review fix turns, `review` for Review Task Workers and `research` for Research Workers. An entry is a bundled skill name or an absolute or `~/` path to a directory holding `SKILL.md`, which Posse freezes under its frontmatter name together with the other files in that directory, skipping dot-files and symlinks; an unknown name, an unreadable directory or a path skill named like a bundled skill fails config load naming the entry. A Project list replaces the User list for that role, and without a `[skills]` block sessions load only the platform skills. A Worker's selection is frozen into its Task plan at admission, so a config edit affects new Tasks only. The first `posse setup` of an install set up by an earlier version writes the full recommended block into the User config once and records that in `setup.json`; a fresh install starts with the platform skills (ADR 0036). A Worker role skill listed in `[skills]` is required, with no setting to relax it: the `done` Signal refuses with `role_skills_unused`, naming each listed skill with 0 recorded uses. The `merge_ready` Notice summary names skills with 0 recorded uses too. Launch-installed hooks record skill invocations and reads of `SKILL.md` for Claude Code, Codex, Pi, and OpenCode. Tasks launched without recording support have unknown skill use and are not refused.

Skills and the hook are bundled inside the binary and are versioned with it. Every Claude, Codex and Pi Lead and Worker receives its frozen skill content at launch without global or Project-folder writes: Claude gets a process-local plugin directory through `--plugin-dir`, Pi gets the frozen skills directory through one `--skill`, and Codex receives the frozen skills directory once, with the skill names, in `developer_instructions`, so both typed launch commands stay short. For Codex Workers, Posse merges that guidance with existing instructions from `CODEX_HOME/config.toml` and Profile `-c` arguments. The snapshot lives under `POSSE_HOME/projects/<project>/launch-skills/<content-hash>`, with each skill's asset files at their relative paths beside `skills/<name>/SKILL.md`; later changes to embedded assets create a different snapshot rather than modifying earlier files.

## 19. Updates and releases

**Releases.** Releases are manual: the User chooses whether and when to publish a version. After the intended changes merge on `main`, publish a `vX.Y.Z` tag on a reviewed commit with passing CI. Before 1.0, `fix:` changes imply a patch bump and `feat:` changes imply a minor bump. Pushing a version tag starts `.github/workflows/release.yml`, which runs GoReleaser and publishes Linux and macOS archives for amd64 and arm64 plus `checksums.txt`. Ordinary pushes and merges to `main` run CI only; they do not create tags or release PRs. Branch protection on `main` must require pull-request reviews and the checks `lint`, `test`, `e2e`, `installer`, and `build`, and must prohibit force-push and deletion. Do not apply branch protection from posse.

**`posse update [--check] [--version vX.Y.Z] [--force]`**:

Installing requires a User terminal outside Herdr or a live Herdr shell pane with no agent and no Lead or Worker binding. Posse verifies the caller before downloading and installing; an unknown pane or unavailable Herdr state blocks installation.

1. Finds the latest (or requested) release on GitHub; `--check` prints the current and latest version with the changelog summary and stops.
2. Downloads the archive and `checksums.txt` and verifies the SHA-256.
3. Backs up the database with `VACUUM INTO ~/.posse/backup/posse-pre-<version>.db`.
4. Replaces the binary atomically (temp file, then rename). Running `posse` processes keep the old binary until they exit.
5. Runs the new `posse setup` for hooks and integrations, but does not refresh optional global skill copies. If global skills were installed, the User runs `posse setup --global-skills` to refresh those copies.
6. Database migrations run forward only, on the new binary's first command, and the updater's post-install `posse setup` applies them. Every applied migration's SHA-256 is kept in `posse_migration_checksums`. Opening a database refuses `schema_unknown` when it has migrations the build does not know (an older build after an upgrade, or a branch build), and `schema_diverged` when a known migration was applied with different contents. Pending migrations on an existing database are applied only by the installed posse (the `binary` in `setup.json`), and never by a Worker for its own home (`migration_refused`). `POSSE_FORCE_MIGRATION=1` overrides every check but the Worker rule, for the User.
7. Mark migrations that cannot run with live Tasks with `-- posse: requires-no-live-tasks` in the SQL migration. The downloaded binary preflights those migrations before replacement; `posse update` refuses until no Task is live, or until `--force`, saying why. The migration gate enforces the same rule on first open.

**Update notice.** Automatic commands never perform a release lookup: `posse` and `posse doctor` use only a fresh local cache, and a successful unversioned `posse update --check` refreshes it. Cached releases drive `update{current,latest}`, the `help[]` entry and one `update_available` Notice per new version; an interactive `posse up` from a versioned binary also offers the cached release before registering a Project or starting a Lead, defaulting to No. Explicit consent verifies and installs it, then re-executes `up` with the original arguments and environment. `--yes` does not consent to updating; an empty or stale cache, non-interactive and declined offers continue without updating. Lead and Worker turns cannot install an update; a separate User shell pane can.

## 20. CLI

Commands print TOON when piped, use lowercase snake_case keys and ISO 8601 local timestamps, keep lists compact with `--full` for more, print explicit empty states, and end with `help[]` next steps. On a terminal, `doctor` and `update` use concise human output; `doctor --verbose` expands successful check details. The `HumanOutput` command classification controls human rendering; see [CLI command audiences](cli-audiences.md). Human details wrap to the terminal width, or `COLUMNS` when set; `NO_COLOR` is honored. The board dashboard is the only supported CLI machine-data JSON endpoint. Hidden caller-guarded `_adapter watch` and `_adapter research` routes retain JSON only for already-running Pi/OpenCode adapters until restart. Human-facing commands may retain JSON as a presentation format; agent-only commands reject `--json` and `--format`. A Task's canonical `id` is `t<n>`, with its display-only Task Name in `name`; commands accept either, and ambiguous names return `task_ambiguous` with candidate IDs in help. Cross-Project listings qualify IDs as `<project>/t<n>`. The dashboard groups failed, lost and `needs-decision` Tasks, and Tasks with pending Decisions (IDs in `decisions`), under `needs_you` with their reason; `list` shows the reason too. Decisions, not automatic discards, govern recovery. Errors are `error{code,message,retryable,help}` with exit 1; usage errors exit 2. The AXI layer (command dispatch, help, structured errors, TOON encoding, session-start hook installation) is an internal package; its TOON encoder is tested against the official conformance fixtures in `toon-format/spec` (`tests/fixtures`).

| Command | Caller | Purpose |
|---|---|---|
| `posse [--full]` | Lead, User | Short Project summary or full dashboard with `--full`; integrations retain their structured data interface during migration. |
| `posse up [--<kind>] [--replace] [--yes]` | User | register Project after one confirmation and start the Lead (section 16) |
| `posse down` | User | stop the Project's Lead and Watch until the next `posse up` (section 16) |
| `posse down --plan` / `--execute --user-approved "<quote>"` | User, Lead | preview, then tear down every Task and stop the Project (section 16) |
| `posse lead` | Lead | print the composed Lead instructions, current preferences and a `pending` block: pending Decision IDs, `needs-decision` Task IDs, the unacked Notice count, the `drafts` path and a `posse-catch-up` pointer |
| `posse lead send <project> "<message>"` | Lead | queue an attributed `lead_message` Notice for another registered Project's Lead. The returned `notice_id` confirms queueing, not delivery. A missing receiver leaves the Notice pending; an unknown Project returns `project_unknown`. The target Lead receives and acknowledges the Notice through its normal delivery path. |
| `posse handoff write --file <file.md>` | User, Lead | queue a bounded Project conversation handoff for the next Lead startup |
| `posse preferences show [--project <name>]` | User, Lead | show effective Lead and Worker preferences with source headers |
| `posse preferences path <lead\|worker> [--project <name>]` | User, Lead | show canonical and legacy User and Project source paths |
| `posse preferences set <lead\|worker> --file <file> [--project <name>] [--user-approved <quote>]` | User, Lead with User quote | atomically write canonical preferences; User shells need no quote and Workers cannot write |
| `posse preferences move <lead\|worker> [--project <name>] [--user-approved <quote>]` | User, Lead with User quote | explicitly move one legacy file without overwriting existing preferences |
| `posse knowledge show [<id>] [--project <name>\|--user]` | User, Lead, Worker | list knowledge entries with provenance, status and the startup budget, or print one entry |
| `posse knowledge set <id> --file <file> --source <source> [--when <condition>] [--verified <date>] [--project <name>\|--user]` | User, Lead | write one entry atomically when knowledge is enabled and the startup budget allows it |
| `posse knowledge archive <id> --reason <why> [--project <name>\|--user]` | User, Lead | move an entry to the never-loaded archive with its provenance |
| `posse list [--full] [--all]` | Lead, User | Tasks with their observed `agent` status, with issue links and branches under `--full`, or every Project |
| `posse show <task> [--full]` | Lead, Worker (own Task or the Change assigned by `review_of`) | Task detail, observed `agent` status, undelivered messages, PR state, last Signals, transitions |
| `posse ask <task> <question> --option <choice> --option <choice>` | Lead | raise a Decision from a Worker question |
| `posse decisions [--all]` | Lead, User | list pending or all Decisions |
| `posse decide <id> <option> [--user-approved <quote>]` | Lead with User quote, User | record an answer and raise a Notice |
| `posse apply <id>` | Lead | carry out an answered Orphan or closed-PR Decision |
| `posse dispatch --brief <f> [--name <short>] [--profile p]` | Lead | preview Profile resolution and Task Name, with each candidate Profile's stats |
| `posse stats` | Lead | per-Profile landed rate, median time to `done`, tokens per landed Task and relaunch count over the last 30 days |
| `posse start <f> [--name <short>] [--user-approved <quote>] [--profile p] [--from-orphan <decision>]` | Lead | start a Task with an optional display name, optionally from the approved Orphan diff rebased onto the current default branch (`--brief <f>` is also accepted) |
| `posse retitle <task> "<conventional title>"` | Lead | save the PR/MR title for the Worker's next publish |
| `posse send <task> <msg> [--queue]` | Lead | send to a focused or unfocused Worker, steer a working Worker when supported, or wait for idle with `--queue` |
| `posse send <task> --file <path.md> [--queue]` | Lead | copy the Markdown instruction to `projects/<name>/tasks/<task>/instructions/<n>.md` and send one line pointing to it; refuses a message argument or `--interrupt` |
| `posse send <task> --interrupt <msg>` | Lead | verify the current turn stopped, then deliver this redirect before queued messages |
| `posse unsend <message-id>` | Lead | withdraw a queued message; refuse messages already claimed for delivery |
| `posse peek <task> [--lines n]` | Lead | read the Worker's visible screen; `--lines n` reads n recent lines and scrolls a fullscreen Worker's view to the top and back |
| `posse keys <task> <key...>` | Lead | answer a blocked dialog |
| `posse interrupt <task>` | Lead | send the kind's configured abort keys and verify the Worker leaves its busy turn |
| `posse relaunch <task> [--profile <name>]` | Lead | restart the Worker in the same Sandbox (section 17) |
| `posse recover [--all] [--rebuild]` | Herdr startup hook, User | restart recovery; `--rebuild` is User-only (section 17) |
| `posse merge <task> [--execute] [--user-approved q]` | Lead | section 14 |
| `posse teardown <task> [--discard --user-approved q]` | Lead | section 15 |
| `posse accept <task> [--user-approved q]` | User, Lead | accept the exact publication-bound Report digest after independent review; a Lead must quote the User |
| `posse inbox [--wait]` | Lead, Lead adapter | claim and print new Notices; `--wait` blocks until one exists |
| `posse signal <verb> <note> [...]` | Worker | records a Signal (`--report` and `--verdict` on a Review done Signal); `done` is refused while queued instructions remain undelivered (section 13) |
| `posse signal blocked <note> --on tN` | Worker | parks the Worker's own Task until `tN` lands |
| `posse publish [--repo <member>] [--rewrite --user-approved "<User's words>"] ["<summary>"] [--verify "<command> -> <result>"]... [--proof "<markdown>"]... [--risk "<markdown>"]...` | PR-mode Change Worker | push its own Task branch and open or reuse its PR (sections 14, 24) |
| `posse brief` | Worker | reprint own `launch.md` |
| `posse status` | Worker | read own recorded state and admitted plan without maintenance |
| `posse project add [--name n]` | User, Lead | register a detected Git repository, workspace or Directory Project |
| `posse project show\|move\|scan\|remove` | User, Lead | inspect, move or remove an empty Project; re-detect workspace members or convert a Directory Project |
| `posse task add-member <task> <repo> --user-approved <quote> [--base <ref>] [--target <ref>]` | Lead | add an existing Project Member to a running workspace Change Task; revise its admitted plan and notify its Worker |
| `posse config schema\|show\|set\|unset [--project p] [--effective]` | User, Lead | the only way config is read and written (section 4) |
| `posse pool [prune [--yes] \| reconcile-resource <lease-id> --user-approved "<User's words>"]` | User, Lead | list Sandboxes and resource leases; review or reconcile safe Posse-owned orphans (section 12) |
| `posse sync` | User, Lead | fast-forward the Project's default branch from `origin` when safe (section 14) |
| `posse pool prune [--yes]` | User, Lead | close orphan posse panes after ownership checks (section 15) |
| `posse pool repair <sandbox-number>` | User, Lead | recover a broken single-repository Sandbox after process, Git ownership, work preservation and clean-state checks (section 12) |
| `posse setup [--check [--exit-code]\|--uninstall] [--global-skills\|--remove-global-skills] [--human]` | User | section 18 |
| `posse _context` | SessionStart hook | section 18 |
| `posse update [--check] [--version v] [--force]` | User | section 19 |
| `posse research list [--all] [--task <task>]` | Lead, Worker, User | active research children (finished too with `--all`) with parent, child identity, scope, usage and result pointers; a Worker sees only its own |
| `posse research show <attempt> [--result]` | Lead, Worker, User | one attempt; `--result` prints its digest-checked result |
| `posse research start --harness codex\|pi --scope <dir> (--prompt <text>\|--prompt-file <file>) [--model m] [--key k] [--wait] [--timeout ms]` | Lead, Worker | register and launch a read-only Codex or Pi child; a repeated `--key` returns the same attempt |
| `posse research follow-up <attempt> (--prompt <text>\|--prompt-file <file>) [--key k] [--wait] [--timeout ms]` | Lead, Worker | continue the attempt's own thread or session as a linked attempt |
| `posse research wait <attempt> [--timeout ms]` | Lead, Worker, User | wait until an attempt settles and print it with its result |
| `posse research cancel <attempt>` | Lead, Worker, User | cancel the exact registered or running child; later output is not accepted |
| `posse research cancel --harness <harness> --key <key>` | Lead, Worker, User | cancel the exact attempt registered under its idempotency key |
| `posse doctor` | User | check Herdr protocol, plugin, DB, config, `gh`, `glab` authentication for each GitLab host, Task scratch and process leaks |
| `posse clean [--dry-run\|--yes]` | Lead or User | review or reclaim finished Task processes, scratch and held Sandboxes |
| `posse _event` | Herdr | section 8 |

`posse send` rules: deliver to a focused or unfocused `idle`/`done` Worker now; to a focused or unfocused `working` Worker, submit now only if `kinds.<kind>.steer` is true. For Pi, an `unknown` Herdr status with a standalone `Auto-compacting...` line on the current visible pane is treated as a busy turn. Posse may attempt steering, but any Herdr error after submission begins leaves the message held as uncertain. Historical or quoted mentions do not qualify. `--queue` waits for idle even on a steer-capable kind. Both send-time and background delivery may pass earlier explicit `--queue` messages to steer, while delivery remains FIFO among messages eligible for the current turn. Unknown kinds default to false. Automatic delivery continues to wait while focused. Explicit sends bypass layout focus but not blocked status or unknown live TUI screens; just before prompting, `agent.explain` gates dialogs (which can preserve the prior `done` status). For native reporters that skip screen detection, posse checks the live pane for menu key hints before submission. Claude Code sends typed text to the agent whose transcript it shows, so when a Claude pane shows a subagent such as a research child, running or ended, Posse first switches it back to the main agent through the agent selector; if the switch fails, the message waits. The send result reason describes the message it just sent, not an older queue head. Message claims refresh while `agent.prompt` is active. `posse send <task> --interrupt <msg>` reserves queued messages, refreshes that reservation while the command is active, sends the kind's abort keys, verifies the turn stopped, delivers the new message, then restores the older queued messages in their original order. After a verified interrupt, Posse raises one `instruction_aborted` Notice naming every delivered instruction the Worker had not closed with a done, needs-decision or failed Signal and no earlier `instruction_aborted` Notice had named, with its text. Posse does not resend them, because the redirect may supersede them. It refuses while another message is actively claimed or submitting. Expired uncertain submissions remain held with their Notice, are never replayed, and do not block fresh delivery indefinitely. Once submission begins, any Herdr error, including `agent_not_ready`, leaves the message held as uncertain because the error does not prove the Worker did not receive it; Posse never retries or withdraws that submission automatically. `posse unsend <message-id>` atomically changes only `queued` messages to `withdrawn` without running background delivery during preparation; it refuses claimed, submitting, delivered, already withdrawn and undeliverable messages. `posse show <task>` retains withdrawn message IDs and text for inspection.

**Waiting for a Task to land.** A Change or Research Worker can run `posse signal blocked "<reason>" --on tN` and end the turn. The prerequisite must be a started, live Change Task in the same Project. Posse rejects self-dependencies, cycles, and Tasks already known to have finished without landing. `posse show` names the prerequisite and its state. The parked Task keeps its Worker slot and Sandbox. Posse does not raise a Decision or deliver queued instructions while it waits. On reconciliation after the prerequisite lands, including after a merged Task is torn down, Posse returns the parked Task to `working` and queues a resume instruction. CI and review requirements still apply. If the prerequisite stops without landing, the Task remains blocked.

A done or merging Change Task accepts a Lead follow-up `posse send <task> <message>` without a failure Notice; delivery returns it to `working` and clears `gated_sha`. A merging Change Task also accepts the message before `pr_checks_failed`, `pr_changes_requested` or `pr_conflict`. After the next done Signal, run `posse merge` again. A running `merge --execute` intent blocks that send with `intent_active`. Sends to `reported`, `merged`, `torn-down`, `failed`, `lost` and `done` non-Change Tasks are refused with the state and a next step. A send to a done or merging Change Task with no live Worker pane queues the message with reason `worker_pane_missing` and names `posse relaunch <task>`. Queue insertion is conditional on the Task still accepting instructions. Queued messages are retried on status or focus changes and reconciliation; when a Task enters `reported`, `failed`, `lost`, `merged` or `torn-down`, queued and claimed messages become terminal `undeliverable` rows and one Notice names each message ID and a follow-up. A later `posse relaunch` hands them to the relaunched Worker in `relaunch.md`. `posse show <task>` lists queued, claimed, undeliverable and withdrawn messages with their instruction text. Undeliverable and withdrawn rows are marked `history: true` and `blocks_sends: false`; these are not pending deliveries and do not block new sends when the Task accepts instructions. Ambiguous `submitting` messages are not retried and instead raise a Notice after claim expiry; their rows and evidence remain held while fresh messages can proceed. A Worker waiting on an approval raises `task_approval_wait`; the Lead inspects it with `posse peek` and answers with `posse keys`. Every message is stored with its wait-for-idle policy (including across restarts); the response reports `delivered` or `queued` with a reason. Queued messages already in the database before the migration keep wait-for-idle semantics.

A `queued` Task has no Worker, so `posse send` (plain, `--queue` or `--interrupt`) refuses with `message_refused` naming the queued state and stores no message. Put the extra context in the Brief by tearing the Task down and starting it again, or send once a Worker has started.

`posse interrupt` and `send --interrupt` use `kinds.<kind>.interrupt_keys` for a focused or unfocused busy turn; blocked dialogs are never sent abort keys. Pi auto-compaction is considered busy only when the pane shows its visible `Auto-compacting` indicator. Both commands poll for up to 10 seconds and report interruption only after the busy state ends or the pane disappears. While the pane still reports busy, they resend the sequence every 2 seconds, because a harness such as Claude Code starts a turn for a message it had queued as soon as the aborted turn ends. They return `interrupt_unverified` if the sequence was sent but Posse cannot verify the turn stopped. Built-in defaults use `ctrl+c` for Claude Code and `esc` for Codex, Pi and OpenCode; custom kinds must configure their verified key sequence.

Example home output:

```text
project{name,mode,autonomy,lead}: "shop-api",pr,"review=ask merge=ask",idle
notices[2]{id,task,name,kind,summary}:
  7,t12,remove-legacy-auth,needs_decision,"Keep v1 endpoint or remove it?"
  8,t9,add-dark-mode,task_done,"Dark mode toggle, 4 commits"
tasks[3]{id,type,state,title,name}:
  t9,change,done,"Add dark mode",add-dark-mode
  t12,change,needs-decision,"Remove legacy auth",remove-legacy-auth
  t13,research,working,"Why is CI slow",why-ci-slow
needs_you: []
help[3]:
  Run `posse show t12` to read the question
  Run `posse merge t9` to record its head and watch the PR
  Run `posse inbox` to read new Notices
```

Example error:

```text
error{code,message,retryable,help}: "worker_limit","shop-api already runs 4 Workers (max_workers=4)",false,["Wait for a Task to finish or raise max_workers with `posse config set defaults.max_workers 5 --project shop-api`"]
```

## 21. Invariants

Each has an automated test.

1. Work that has not Merged is never deleted without a recorded User approval.
2. Only a Worker Signal moves a Task to `done`; Herdr idle never does.
3. A Task is marked `lost` only when its pane is gone by id and by label, or its agent has been absent for 2 minutes with no resumable session.
4. Automatic input is withheld from focused panes. Explicit Lead commands may type into a focused Worker pane after the blocked-agent and unknown-UI checks.
5. PR merging needs `autonomy.merge = "auto"` or a recorded User approval, plus a latest observation of the gated head with `checks=SUCCESS`, an allowing review and `mergeable=MERGEABLE`.
6. A Worker's push to its own Task branch cannot change what merges: Posse merges only the head the Task declared. Forge branch protection, not Posse, stops a push to the default branch.
7. Every state change has a `transitions` row with its source.
8. A Brief cannot loosen Delivery Mode without a scoped User choice, or loosen Autonomy.
9. At most one live Lead per Project.
10. A missed Herdr event changes nothing that the next reconcile cannot restore.
11. `--execute` merges exactly the commit recorded as `gated_sha`.
12. A Sandbox is held by at most one Task, and a released Sandbox has a clean worktree and no orphan processes.
13. A Worker cannot run Lead-only commands, from its pane or after leaving it.
14. Identity never reaches an inter-agent artifact: changing every `[identity.*]` value leaves `launch.md`, the Worker protocol, agent names, pane labels, Notices and CLI output unchanged.
15. Every interrupted Task (dead agent, idle agent without a Signal, Herdr or machine restart) produces a Notice and resumes with one command (`posse relaunch`, or `posse recover` after a restart), in the same Sandbox and branch.
16. A multi-step command killed at any step is finished or undone by the next reconcile or by rerunning it.
17. A Task number is never reused, even after the database is lost. A branch is reused only through explicit maintenance adoption with exclusive custody and recorded author lineage.
18. Teardown closes every pane of the Task and no other pane, and verifies both before the Sandbox is reused.
19. Posse Teardown closes only the verified Worker tab or linked child workspace, preserving the Lead, siblings and foreign panes; it never uses `close_group`. Closing the Lead workspace can close linked Workers; plugin events and reconcile recover saved sessions and raise a Notice (ADR 0039).
20. A Worker's descendants are Workers too: removing environment variables or changing directory never makes a Worker the Lead or the User.
21. This version of posse migrates an existing database only from the installed binary, and refuses a schema it does not know unless the User forces it. Older binaries lack these checks.
22. Posse-managed writers cannot hold equal, ancestor or descendant path scopes at once; conflicting Git common-dir/ref scopes serialize, independent refs do not, and a crash never expires a lease without custody reconciliation.
23. Automatic CI fix instructions never exceed their frozen budget.
24. Posse accepts a native research result only from the bound child of a registered read-only attempt; a write-capable, untracked, cancelled or unverified child contributes nothing, and cancellation signals only the recorded process instances.

## 22. Testing

- **Unit**: config merge and validation, dispatch resolution, state machine, reconcile, stall rule, merging decisions, canonical path and Git-ref leases, concurrent acquisition, crash persistence and snapshot rebuild, against an in-memory fake of the Herdr adapter.
- **E2E**: an isolated Herdr server, temporary repositories and directories, and a fake agent. Covers spawn to teardown for each Delivery Mode, blocked, stall, Worker death, Herdr server restart and Lead replacement. E2E and app tests cover removed Directory Project and in-place entry points, legacy Task readability and Teardown, interruption/relaunch recovery, and preservation of existing work. CI pins Herdr 0.9.1. On Linux, Workers can download the same release binary into a temporary tools directory, verify it, and make it executable before running the suite:

  ```sh
  tool_dir=$(mktemp -d "${TMPDIR:?}/posse-e2e-tools.XXXXXX")
  herdr="$tool_dir/herdr"
  curl -fsSL \
    https://github.com/herdrdev/herdr/releases/download/v0.9.1/herdr-linux-x86_64 \
    -o "$herdr"
  printf '%s  %s\n' \
    2a02fed16beb651ef006e1d43f048f652ca4dc58ad053cd2d44450563d5c54b7 \
    "$herdr" | sha256sum --check
  chmod 755 "$herdr"
  export PATH="$tool_dir:$PATH"
  ```

  Downloading or copying the binary does not contact a Herdr server. Herdr commands are allowed only when their resolved socket differs from the User's session. To run the suite, isolate Herdr by starting `herdr server` with `XDG_CONFIG_HOME` pointing at a test dir, with every inherited `HERDR_*` variable unset. `HOME`, `POSSE_HOME`, `CLAUDE_CONFIG_DIR`, `CODEX_HOME` and `PI_CODING_AGENT_DIR` point into the same dir. This separates the socket, `plugins.json` and session state from the User's live Herdr, so the test plugin never sees real panes. Keep that path short: the socket path must fit `sun_path` (about 108 bytes). For a Lead-side CLI lab with an isolated Herdr pane and Posse database, follow [Run Lead-side commands in an isolated lab](lead-lab.md#run-lead-side-commands-in-an-isolated-lab).
  - In the test `config.toml`, set `[terminal] default_shell = "/bin/sh"` so panes keep the server's `PATH`, and point `[worktrees] directory` into the test dir.
  - The fake agent is an executable named after a known kind (for example `claude`) placed first on the server's `PATH`. `agent.start` launches it, and `agent.prompt` only accepts panes whose foreground process Herdr identifies as a known kind. It reports its own state with `herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent claude --state idle|working|blocked`, which fires the plugin's `pane.agent_status_changed` hook the same way a real agent does.
- **Observation**: `TestObservationWorkloadDiscoversForgeResultsWithoutModelTurns` counts forge calls, poller and handoff arms, actionable wakes and Notices against a fake forge, separately from model usage, and asserts one Notice per observed fact across producers, repeats, a new head, outage and claim expiry. [The coverage matrix](proof/140-observation-continuity.md) maps each harness and fault to its test. A release that changes Notice delivery must keep it passing; Z01 (#106) requires it as its observation exit gate.
- **Smoke**: manual runs with real `claude` and `codex` Workers before each release.

## 23. Open risks

- **Timers need a caller**: stall and idle rules run on `posse` calls, plugin events and inside the daemon pass. A codex or `prompt` Lead that is idle, with silent Workers that emit no Herdr events, gets no Notice until the next call. Add an optional timer if this delays Notices in practice.
- **Focus as the typing guard**: it assumes a User cannot type into an unfocused pane. Herdr's `focused` is layout focus, not client attachment; multi-client setups may break the assumption.
- **Herdr is not confined**: a Worker can reach the User's Herdr session. Enforcement needs server-side per-pane API permissions.
- **Herdr API churn**: protocol moved from 16 to 22 in months. The adapter is the only place to change; `posse doctor` reports incompatibility.
- **Plugin command limit**: Herdr allows 32 plugin commands in flight; `_ingest` must stay fast (target under 200 ms).

## 24. Workspace and Directory Projects

**Directory Projects** ([ADR 0038](adr/0038-directory-projects-start-a-lead-without-execution.md)). A folder that is not inside a Git repository and has no repository directly inside it registers as kind `directory`. Its Lead explores and plans; `capabilities` reports `interaction: ready` and `execution: none`, and `start`, `dispatch`, `sync`, `merge`, and Worker publication refuse with `execution_unavailable`. Nothing confines the Lead shell; its reading and editing rules are instructions. `posse project scan` converts the Project in place (same id, name, root and UUID) to `repo` when its root becomes a Git top level, or to `workspace` when direct child repositories appear; it refuses with `project_scan_blocked` while legacy Tasks are unfinished. `posse project show` for directory and workspace Projects lists `nested_repositories`: repositories at depth 2 or 3 below the root, never descending into a repository, hidden folder, symlink, unreadable folder or folder excluded by Git ignore rules, with at most 64 results and 4096 directory entries read (`truncated: true` when a bound stops it).


A workspace Project is a folder that is not inside a Git repository and holds several repositories of one stack, recorded in [ADR 0008](adr/0008-workspace-projects-span-member-repositories.md), with Task scope defined by [ADR 0020](adr/0020-selected-workspace-member-scope.md). Its members are the direct subfolders that are the top level of their own repository; hidden folders and linked worktrees (such as those under `.worktrees/`) are skipped. The Lead runs at the workspace root and sees every member.

**Registration.** `posse up` shows the detection before it asks:

```text
detected:
  project: sample-stack
  kind: workspace
  root: /home/user/projects/sample-stack
repos[3]{name,default_branch,remote,delivery}:
  backend,main,git.example.com,pr
  worker,main,git.example.com,pr
  e2e-tool,main,none,local
Register /home/user/projects/sample-stack as a workspace Project? [Y/n]
```

Inside one member of an unregistered workspace, `posse up` registers that repository alone and its detection carries a `hint` to run `posse up` in the parent folder instead. Commands resolve their Project from any folder: a repo Project by its Git top level, else the nearest registered workspace that contains the folder, else the Task whose Sandbox contains it. A member name is its folder name made safe (`[a-z0-9_-]`, 32 characters); two folders that map to one name refuse with `repo_name_conflict`.

**Members.** Each member keeps its own default branch (detected like a repo Project's), saved origin host, and Delivery Mode: `repositories.<repo>.delivery`, else `local` without an `origin`, else `defaults.delivery`. Workspace Members map `greenhouse` to the PR path. `defaults.target_branch` selects the optional shared PR/MR target; `repositories.<repo>.target_branch` overrides it for one member. Both are optional and are not User-only keys. Delivery is frozen per Member and cannot be lightened by a Brief without recorded User consent. `posse project show` lists the members and their last checkout status; `posse project scan` adds new ones, refreshes their saved repository facts and marks vanished ones `missing`; `posse sync` fast-forwards each member separately, and a `root_behind` Notice names the member. Repeated origin-fetch failures use one Project-level `root_fetch_failing` Notice.

**Briefs.** `repos:` lists the members a Task works on (`[a, b]` or `a, b`). A Change Brief must list at least one; a Research Brief may list none; a Review Brief defaults to the reviewed Task's Members and may name only those. Unselected Members are not mounted or read through the live Project path. `root_context: read-only` explicitly selects a bounded shared-root copy; omitting it gives new Tasks no shared-root copy. A root-only Research may select this context without editable Members. The copy is read-only, changes are rejected at completion, symlinks are refused, and size/count limits apply. `root_context` is invalid for repository Projects. A Brief's `delivery` tightens each member separately unless a scoped User choice permits lighter delivery. All Member choices are checked before branch resolution; `pr` without an `origin` remains incompatible even with consent. A repository Project without an origin Merges locally; a Change Brief selecting `pr` there refuses with `remote_missing` before admission. `base:` selects the Task's start branch and `target:` selects the PR/MR target; each may be a scalar for all members or an inline member map such as `{backend: staging, worker: master}`. Either branch may name another published Task branch. A YAML list is not a valid branch selection and returns `brief_invalid` with the required scalar or member-map form. A member-specific target overrides the configured target. Each member's base and frozen target are saved on its Task row; a pinned base stores the admitted commit for subsequent diff, proof, publish and teardown checks, while the plan retains both its branch name and pinned commit. Sandbox acquisition fetches only after admission and refuses if a pinned commit is unavailable rather than substituting a later branch tip. Authorized feature/release targets do not change the repository's default branch.

**Selected Brief inputs.** `inputs: [path=purpose, member:name/path=purpose]` selects exact files from the Project root or explicitly selected workspace Members. Admission freezes their bytes, SHA-256 digests, paths and purposes in the plan; queued launch and relaunch use those bytes. Selection refuses traversal, symlinks, ignored or non-regular files, reserved metadata, more than 64 files, and files over 1 MiB each or 8 MiB total. Inputs are delivered read-only under the managed Task output `inputs/` directory as `<sha256>.data` files and described as data, not agent instructions. They are not copied into the Task worktree unless the Worker deliberately adds their contents through normal Task changes.

**Sandboxes.** `~/.posse/pool/<project>/sandbox-<n>` is a folder. Acquire creates or reuses worktrees only for selected Members. New Tasks copy no shared-root files by default; with `root_context: read-only`, Posse copies shared-root files up to 64 MiB and 10,000 entries, skips Member and nested Git repository directories, refuses symlinks, and removes write permissions. Each requested member gets a worktree at its own path in the Sandbox, created on first use with `git worktree add --detach` from the member and kept afterwards, reset like a repo Sandbox and put on the Task's recorded branch from its `base_ref` (or the member default branch when no base was selected). Clean unselected worktrees left by legacy all-Member Sandboxes are drained with `git worktree remove`, never reset; a dirty, attached or unavailable legacy checkout quarantines that Sandbox and acquisition tries another without discarding its data. `[pool] setup` runs at the Sandbox root. The admitted Task plan freezes selected Member and root-context scope. Before a Worker starts, Posse records a per-Task fingerprint snapshot of the Sandbox's shared-root files and each present Member's `HEAD`. Legacy Research/Review Teardown compares selected Members against their Task base and unrequested Members against those captured commits, and compares shared-root files against the snapshot rather than the mutable live Project. New Tasks reject shared-root edits or additions at completion; root-only Research Tasks have no Member worktrees. It enumerates nested Git repositories through Git, recognizes nested repository directory entries, excludes `.git` metadata and ignored untracked files, and refuses Teardown if a required baseline or repository listing is unavailable. New scoped Tasks release by resetting only selected Members and safely removing clean legacy extras without resetting them; legacy-plan Tasks retain their historical all-Member reset after evidence preservation. Both remove shared copies; prune removes each Member worktree with `git worktree remove`, then the folder. A Workspace Project Sandbox opens as a tab of the Lead's workspace, unlike repository Sandboxes, which open as Herdr worktree children. A Workspace Project root is not a Git worktree. `claude-trust` trusts the Sandbox folder after checking each member worktree belongs to its member.

**Adding a workspace Member.** `posse task add-member <task> <repo> --user-approved <quote> [--base <ref>] [--target <ref>]` adds an active Project Member to a running workspace Change Task. The selected base and target follow `posse start` branch resolution and Project overrides. Posse adds the Member worktree to the Task's Sandbox and records its branches, delivery settings and the exact approval quote in a new admitted plan revision scoped to that Member. The quote does not grant merge or discard authority. Posse then sends the Worker the Member's Sandbox path. The command refuses an already-selected Member, a repository outside the Project, a non-workspace Project, or a Task that is not a running workspace Change Task.

**Worker protocol.** `launch.md` adds a Workspace section that lists only the selected Member worktrees and states whether bounded shared-root context was selected. New Tasks have no shared-root copy by default. A selected `root_context: read-only` copy cannot be changed; completion checks its files and directories against the acquisition baseline. Legacy Tasks retain the old workspace-wide copy and Report preservation behavior. It also lists which members are on the Task branch with their base, Delivery Mode, and frozen target branch, and tells the Worker to commit inside each selected Member it changes and leave every other folder unchanged; no unselected Member checkout is provided. Each changed PR member must be published with `posse publish --repo <member> "<summary>" [--verify "<command> -> <result>"] [--proof "<markdown>"] [--risk "<markdown>"]`; verification lists commands and results, proof uses screenshots/images for UI changes or test/log evidence otherwise, and risk includes rollback details. `posse signal done` records a dirty Member, no commits or a missing PR as facts.

**Merge.** `posse merge <task>` on a `done` Workspace Task handles each changed Member; unchanged Members remain `unchanged`. For `local`, Posse requires a clean worktree and fast-forward, then records the Task branch tip as the merge pin. It runs no verification; the User is responsible for checking local changes before approving the Merge. For `pr`, Posse validates the Worker's PR and remote head, records the exact PR head, then starts watching the request. Older completed Tasks without a Member PR still push and open one at Merge. The Task enters `merging` once every changed Member is ready, with one `merge_ready` Notice naming local Members. The persisted Member state `gated` means the merge head is recorded; it does not imply a command check ran. `posse merge` and `posse show` list each Member's `gated_sha` next to `pr_head`, the head last observed on its PR/MR. `--execute` (approval rules of section 14) fast-forwards each local Member's frozen target to its recorded head or merges each PR/MR pinned to its recorded head. PR Merge still requires green forge CI at `gated_sha`, no outstanding `changes_requested` Review verdict, forge mergeability, and existing merge authority. The watch reads each Member through its forge (`gh` or `glab`) and applies the Notices of section 14 with the Member named in the summary and `repo` in the data. The Task becomes `merged`, with `merged_ref` listing `repo@commit` per Member, only when every changed Member has Merged. A moved Member branch (`branch_moved`) sends the Task back to `done` and that Member to `open`; Members already merged stay merged. A Member PR closed without merging raises one `pr_closed` Decision to reopen and relaunch or discard, with its Task and other Members unchanged. A merged Member is recorded as merged even if the Task is `working`, `blocked`, `stalled`, `failed` or `lost`; the Task Merges once every changed Member has Merged. A Worker fix after `posse send` requires recording a new merge head for each Member not already merging through an open PR. Teardown deletes each recorded Task branch when it is merged into the Member's frozen target or matches the exact merged PR head; later branch commits are preserved. For PR/MR delivery, it also deletes the recorded remote Task head only after a fresh forge read confirms the request is merged and the remote ref still equals the merged head; an advanced ref is preserved. `posse teardown --keep-branch`, or a frozen `delete_branch_on_merge = false` for that Member, preserves local and remote Task branches. `posse clean --yes` retries this guarded remote cleanup for older torn-down Tasks. An approved discard records every Member's branch tip as `repo=sha` pairs first. Reconcile settles interrupted `merge --workspace` intents by checking whether each recorded local head reached its frozen target.

## 25. Delivery

`delivery` replaces the former merge and review settings; W1 removed the built-in Review Loop and validation commands, and Tasks admitted with that machinery must be discarded with User approval (#1413, #1414).

### 25.1 Modes and ownership

| Mode | Worker completes with | Verification owner |
|---|---|---|
| `greenhouse` (default) | The green PR from the Greenhouse pipeline | Greenhouse, run by the Worker in its Sandbox |
| `pr` | The PR opened or updated by `posse publish` | Forge CI at the exact `gated_sha` |
| `local` | A clean, committed Task branch | The User; Posse runs no automated verification |

Config selects `defaults.delivery`, with `repositories.<member>.delivery` overrides. Briefs select `delivery:`. Admission freezes the selection. Older config migrates once, preserving comments and a `.v034` backup; config output and doctor point to the `.delivery-migration` report until the User deletes it. A repository without an origin defaults to `local`; an explicit PR delivery requires an origin. Workspace Members use the PR path for either remote delivery selection; Greenhouse pipeline execution is currently single-repository only.

Greenhouse must be installed before selecting it: `go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest`. The Worker follows the generated `launch.md`: start `greenhouse axi pipeline` with the Brief intent and frozen target, follow its stream, and relay parked decisions to the Lead. The Worker makes no concurrent commits while the pipeline runs. Before completion, inspection must report `ci-ready` with current delivery. After any required handback, the Task branch, origin, PR head, and checks must name the pipeline's final commit. The Worker signals done with `--pr <delivery.pr_url>`; it does not use `posse publish` for this mode. Posse neither runs nor watches Greenhouse reviews.

For `pr`, the Worker supplies verification, proof, and rollback details to `posse publish`, then signals done with the PR URL. For a Workspace, publish each changed PR Member with `--repo <member>` and signal done without `--pr`. For `local`, completion records the clean Task head without a PR. Merge still requires User approval or `autonomy.merge`, and refuses a moved head in every mode.

### 25.2 Explicit Review Tasks

Review is a Task type, not a delivery mode. The Lead writes a Brief with `type: review` and `review_of: <task>`, then runs `posse start <brief>`. Posse never starts a Review automatically. The Reviewer reports `pass`, `changes_requested`, or `inconclusive` with its Report. The newest decisive verdict requesting changes blocks Merge until a later Review passes, under all delivery modes. An inconclusive verdict does not clear that block.

### 25.3 Failed checks

For `pr` delivery, the first `pr_checks_failed` Notice of a head also queues one message to the Worker of a `done` or `merging` Task: "Required checks failed on `<sha>`: `<names>`. Fix them, run `posse publish`, then `posse signal done`." Later polls of the same head queue nothing. A `working` Worker learns of the failure when `posse signal done` refuses it. Posse runs no automatic fix round and no rerun; the Lead reruns a flaky check with `gh-axi`. For `greenhouse` delivery, the Lead decides what to send.

### 25.4 Head continuity

Automatic fix instructions record `expected_base_head`. The Worker's next done Signal must descend from that head; otherwise `head_discontinuity` names both heads. Publication refuses non-fast-forward pushes unless the User approves a single-repository rewrite through `posse publish --rewrite --user-approved "<User's words>"`. Merge requires the forge head, `gated_sha`, and the newest green observation to name the same commit.

## 26. Native research children

A Lead or Worker may delegate bounded read-only research to a native child of its harness. Posse registers every child as a research attempt before accepting any result ([ADR 0029](adr/0029-tracked-read-only-native-research.md)). Children are not Workers: they create no Task, do not count against `defaults.max_workers`, never claim a Task or adopt a worktree, and are not review evidence or a Report by implication.

- **Attempt.** Each attempt records its parent (the Lead or one Task), parent harness session and process instance, harness and verified version, native child identity, agent type, model, tools, `read-only` access, scope, prompt digest, state, resumability, session reference, runner and child process instances, usage, and a result pointer with byte size, digest and truncation. States are `registered`, `running`, `completed`, `interrupted`, `cancelled`, `failed` and `refused`. Refusals are recorded. At most `research.max_active` attempts per parent are registered or running.
- **Files.** Prompts, bounded `events.jsonl` logs, results and Pi sessions live under `projects/<name>/research/r<id>/` in the Posse home; runner logs live under `research-runs/`. Nothing is written to the checkout.
- **Reconcile.** Every `posse research` command reconciles active attempts. A Claude attempt whose parent process instance exited becomes `interrupted`, resumable only by the same parent session when the child transcript exists. A Codex or Pi attempt whose runner and child exited becomes `interrupted`, resumable when a Codex thread or persisted Pi session exists. Nothing is relaunched automatically.
- **Cancel.** `posse research cancel` records `cancelled` before signalling, so later output is discarded. It accepts an attempt id or a harness and idempotency key. It signals only the recorded runner and child instances after pidfd verification, plus the child's own process group.
- **Claude.** With `research.native = "tracked"`, Claude Lead and Worker launches add `--plugin-dir projects/<name>/claude-research`, whose PreToolUse, SubagentStart and SubagentStop hooks call `posse _research-hook claude`. Launching never runs the Claude binary; the hook probes the parent Claude executable's version only when an Agent call needs admission and caches it per executable file under `research-versions/`. An Agent call is admitted only for Explore, Plan or a project or user definition with an explicit read-only tool list (Bash allowed) and no bypass or accept-edits permission mode, MCP servers or isolation. Same-named overriding definitions are checked, not trusted. General and plugin agents, isolation worktrees, named teammates, an unknown or pre-2.1.0 Claude, a scope outside the parent's checkout, an exhausted budget, and a second unbound child of the same type in one session are refused. SubagentStart binds the agent ID. Inside the child, write tools, nested agents and shell commands the read-only parser does not accept are refused regardless of permission mode, and unregistered children are refused all tools. The shell parser admits `gh` only as `issue list|view`, `pr list|view|diff|checks`, `run list|view` (without `--web`) and `api` with one REST endpoint, GET and no body flags; every other `gh` command and `gh api graphql` is refused. SubagentStop stores the bounded final message and transcript usage. A completed child resumed by its own parent session returns to `running` under the same attempt when the active budget allows, and its next SubagentStop replaces the stored result; a foreign session or an exhausted budget is refused. A cancelled child's next tool call is refused.
- **Codex.** `posse research start --harness codex` runs `codex exec --json --sandbox read-only -c sandbox_mode="read-only" -c approval_policy="never" --cd <scope>` from a detached `posse _research-run` supervisor; follow-ups use `codex exec resume` with the same settings and thread ID. Posse never passes the parent's launch arguments. It reads the sandbox policy recorded for each child turn in the thread's rollout under `CODEX_HOME`; a thread that ran with another sandbox or recorded none is stopped and `refused`. Codex before 0.160.0 or without a readable version is refused before launch.
- **Pi.** `posse research start --harness pi` runs `pi --mode json -p --no-extensions --no-skills --no-prompt-templates --no-mcp --no-approve --offline --tools read,grep,find,ls` with `--session-dir` under the attempt and a Posse-chosen `--session-id`. A child announcing another session is `refused`. A follow-up opens the recorded session file and is `completed` only when Pi appended to it; otherwise it is `interrupted` with an unverified resume. Pi before 1.2.0 or without a readable version is refused. The Pi Lead extension's `posse_research` tool requires an explicit scope, keys each start by session and tool call ID, and cancels exactly its own attempts on abort or session shutdown.
- **Bounds.** `--scope` is required and must resolve inside the Lead's Project root or Task Sandboxes, or the Worker's own Sandbox. Prompts are at most 64 KiB. A process-launched child is stopped when its event stream exceeds `research.max_output_bytes` or it runs past `research.timeout`. Results beyond `research.max_result_bytes` are truncated and marked. The child's environment drops Herdr and parent-session bindings and is marked as a Worker of the Posse home.
- **Limits.** These checks are cooperative same-user hardening, not a sandbox. Mutating native execution is unsupported.
