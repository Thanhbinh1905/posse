# posse

Posse: Personal Orchestrated Supervised Separated Executors.

A lightweight harness where one person talks to a single agent that dispatches and supervises other coding agents running in Herdr.

## Language

**User**:
The one person who states intent and makes the decisions only a human can make.
_Avoid_: Owner, operator

**Lead**:
The single agent the User talks to in a Project; it plans, dispatches and supervises Workers.
_Avoid_: Primary, orchestrator, supervisor

**Worker**:
An agent that carries out exactly one Task on the Lead's behalf. Formerly: Rider.
_Avoid_: Subagent, child

**Task**:
One unit of delegated work with an explicit contract, carried out by one Worker. Its type is `change`, `research`, or `review`.
_Avoid_: Job, ticket, run

**Task ID**:
The handle `t<n>` that names one Task everywhere the User or the Lead refers to it; never reused within a Project.
_Avoid_: Internal id, seq

**Task Name**:
An optional human-facing label, supplied by the Lead or generated from the title; it does not identify the Task or determine its branch, and may repeat.
_Avoid_: Id, handle, nickname

**Task Branch**:
The Git branch that holds a Task's code; it is independent of the Task Name.
_Avoid_: Task Name, slug

**Change Task**:
A Task whose outcome is a change to the Project, integrated through its Delivery Mode. Formerly: Ship Task.
_Avoid_: Fix task, build task

**Closing Issue**:
The one forge issue a Change Task may name for closure when its PR Merges. A Brief uses `ticket:`; legacy `issues: [N]` is accepted only as the same singleton, and `refs:` stays non-closing.
_Avoid_: ticket (when naming a Task)

**Research Task**:
A Task whose outcome is a Report and never a change to the Project. Formerly: Scout Task.
_Avoid_: Investigation

**Review Task**:
A Task the Lead starts explicitly to examine a Change and return a Report with a Review Verdict.
_Avoid_: Code review, audit

**Review Verdict**:
The outcome of a Review Task: `pass`, `changes_requested` or `inconclusive`. If the latest verdict is `changes_requested`, Posse blocks Merge.
_Avoid_: Approval, review result

**Review Loop**:
The Lead starts a Review Task, sends requested changes to the Change Worker and starts a fresh Review after the fix. Posse does not schedule further rounds.

**Report**:
The written findings of a Research or Review Task. Posse keeps `report.md` and the files the Worker lists when the Task closes.
_Avoid_: Summary, output

**Signal**:
A Worker's declaration through `posse signal`. `done` reports an outcome, `ask` opens a question Decision and `fail` explains why the Worker cannot finish. A Signal does not close the Task. A new instruction makes an earlier `done` stale.
_Avoid_: Status, report, event

**Decision**:
A question the User answers once, with the answer and its authority recorded.
_Avoid_: Approval (for the question itself), prompt, ask (that is a Signal to the Lead)

**Brief**:
The written contract a Task starts from: its type, what done means, and how it Merges.
_Avoid_: Prompt, spec, plan

**Notice**:
An outcome or problem the Lead needs to act on, such as a Worker exit or a Change ready for Merge. `posse inbox` claims Notices for the Project. The Lead sends no separate acknowledgement.
_Avoid_: Alert, event, wake, notification

**Pool**:
Formerly a set of reusable Sandboxes. Each Task now gets a fresh Sandbox. `max_workers` limits concurrent Workers.

**Sandbox**:
A Task's worktree and process scope. A Workspace Task gets a worktree for each selected Member. Relaunch keeps the same Sandbox. Closing the Task removes it.

**Merge**:
To integrate a Change Task's change into the Project through its Delivery Mode, either a pull request or a local merge. A pull request has Merged once the forge reports it merged, whatever its Worker is doing at the time.
Formerly: Land.
_Avoid_: Deliver

**Merge Queue**:
The former mechanism for serializing Merges to a target. The Lead now requests each Merge directly. If the branch needs a refresh, Posse sends the Worker an instruction instead of merging.

**Steward**:
The former role responsible for a published PR. Posse no longer assigns a Steward. The daemon checks the PR and raises Notices. The Lead follows up with the Worker and requests Merge when the Change is ready.

**Delivery**:
The durable record of one forge pull request or merge request of a Change Task or Workspace Member. It outlives the Worker pane that opened it.
_Avoid_: PR lifetime, Worker PR

**Orphan**:
Work a Worker made on a merged Task beyond what merged, such as later commits or uncommitted changes; the User decides whether it becomes a new Task or is discarded. Formerly: Leftover.
_Avoid_: Follow-up (that is a message to a Worker), residue, diff

**Delivery Mode**:
How a Change Task reaches Merge: `greenhouse` runs the Greenhouse pipeline through the Worker, `pr` uses forge CI, and `local` fast-forwards on this machine without automated verification.
_Avoid_: Merge mode, review mode

**Autonomy**:
The Project's Merge policy. `autonomy.merge = auto` lets the Lead request Merge without asking the User. With `ask`, the User must approve the declared heads.
_Avoid_: Permission, auto mode

**Watch**:
The work of observing Tasks and deliveries. One daemon per Posse home watches all running Projects and writes Notices to their inboxes.

**Stall**:
A Worker in a turn with no harness event or worktree progress for `stall_after`.
_Avoid_: Hang, freeze, wedge

**Teardown**:
The cleanup that follows Task closure. Posse stops the Worker and removes its Sandbox after Merge, reporting or discard. Discarding unmerged work requires the User's quote.

**Restore**:
What happens to a Project that is up after a Herdr or machine restart: the daemon relaunches its unfinished Workers once and reports the cause and each result in one Notice, and the Lead setup makes the reopened agent the Lead again, also in a new pane. The daemon never restores the Lead.
_Avoid_: Auto-recovery, recover

**Project**:
One Git repository, one Workspace of repositories or one Directory Project, with its own Lead, Tasks, state and policy.
_Avoid_: Repo (in prose), home

**Workspace**:
A Project whose root is a plain folder and whose Members are the repositories directly inside it; one Task may change several Members.
_Avoid_: Monorepo, stack, multi-repo

**Directory Project**:
A Project whose root is a folder without Git; its Lead explores and plans with the User, and no Task runs there. Once the folder is a Git repository or holds some, the next command turns it into a repo Project or Workspace.
_Avoid_: Plain folder project, non-Git project

**Member**:
One repository of a Workspace, with its own default branch, remote, and Delivery Mode.
_Avoid_: Subproject, submodule, child repo

**Profile**:
A named Worker configuration, or an implicit resolution to the Lead's agent kind; a named Profile can also provide model, effort, arguments and a fallback Profile that continues its Tasks when its quota runs out, unless the same Claude account limit covers both.
_Avoid_: Preset, agent config

**Workflow profile**:
An optional User-defined ordered recipe of stages over the three core frames and Git delivery; the User decides each transition. It is distinct from a Worker Profile.
_Avoid_: Mandatory lifecycle, Worker Profile, bundle

**Frame**:
One of Posse's three work boundaries: Plan -> tickets, Implement, or Review. Ship is Git delivery after these frames, not a fourth frame.
_Avoid_: Stage, phase, Task type

**Platform skills**:
The embedded skills every Posse-launched Lead and Worker loads: `posse`, `posse-setup`, `posse-down`, `posse-update` and `posse-better-each-day`.
_Avoid_: Default skills, core skills

**Workflow skills**:
Skills a session loads on top of the platform skills, chosen per role (`lead`, `change`, `review`, `research`) in the `[skills]` config block as bundled names or skill directory paths, and frozen into each Task's plan.
_Avoid_: Skill deltas, hidden defaults

**Recommended skill set**:
The embedded workflow skills Posse suggests for each role; Posse writes them into `[skills]` only on request or once when upgrading an install that loaded them all, and the User edits the block from then on.
_Avoid_: Default skill set, bundle

**Launch Identity Record**:
A Task's launch number, Profile name and configured model value or unknown status, derived from that launch's arguments and persisted with its Task id.
_Avoid_: Runtime identity, provider identity

**Dispatch Rule**:
A User-written rule that says which Profile a kind of Task should use.
_Avoid_: Routing rule, policy

**Identity**:
The User-chosen Lead name and message language. Both apply only to messages to the User; artifact prose is always neutral English, and quoted User intent stays exact.
_Avoid_: Alias, nickname

**Knowledge**:
Opt-in curated facts and lessons for a Lead or Worker, with a source, a last-verified date and a User or Project scope, stored under `<POSSE_HOME>/knowledge/` and `<POSSE_HOME>/projects/<project>/knowledge/`. Knowledge is reference context, not authority: it cannot answer Decisions, grant Autonomy or run commands. Task outcomes point to their Report instead of being copied. User notes and Project notes, each counting preferences plus knowledge, have their own startup limit; a write past it is saved and the Lead then shortens that layer. Loading never truncates.
_Avoid_: Memory, learnings, notes

**Conversation handoff**:
A bounded, one-time transfer of conversation-only context to a replacement Lead. The pending Project note is loaded into the next Lead's startup instructions and archived. It does not replace Preferences or Knowledge, or duplicate Tasks, Decisions, Notices, Reports or PRs.
_Avoid_: Memory, Notice handoff, conversation history

**Preferences**:
User-authored how-to-work guidance for a Lead or Worker, layered from `<POSSE_HOME>/preferences/` and `<POSSE_HOME>/projects/<project>/preferences/`. Project guidance follows User guidance and can change default workflow advice, but cannot grant authority or override runtime obligations. The User writes it with `posse config set preferences`; a Lead's write requires User consent recorded with the quote, except shortening a full layer, which is recorded as standing consent, and Workers cannot write it.
_Avoid_: Playbook, workflow framework, policy
