---
name: posse
description: "Work inside posse, the CLI where one Lead agent dispatches and supervises Worker agents in Herdr. Use when your session context or pane says you are a posse Lead or Worker, when the User asks to start posse in a repo or mentions its Leads, Workers, Tasks or Briefs, or when a `posse` command returns an error you must act on."
---

# posse

Your role comes from the pane you run in. Find it before acting:

1. Run `posse status --context`. It prints your role, your Task (for a Worker) and the next command. Empty output means this pane is neither a posse Lead nor a Worker.
2. Take the path for that role:
   - **Lead**: run `posse up --instructions` and follow it for the whole session. Run it again after a restart or whenever a rule is unclear.
   - **Worker**: run `posse brief` and follow your launch Brief. Report results only through `posse signal`.
   - **Neither, and the User wants posse here**: the User runs `posse up` inside Herdr in the Project folder.

The step is done when you follow `posse up --instructions` or `posse brief`, or the User has the next command.

## Commands

| Who | Command | Purpose |
|---|---|---|
| User | `posse up` | Register a Project and open its agent, which sets up the Lead |
| User | `posse down` | Stop a Project |
| User | `posse update` | Install a release, refresh hooks and skills |
| Lead | `posse start <brief.md|->` | Admit a Task; use `-` to read the Brief from stdin |
| Lead | `posse send tN [--interrupt] <text> [--pause]` | Queue an instruction; `--interrupt` first stops the current turn, `--pause` keeps the Worker quiet until the next instruction |
| Lead | `posse status [tN]` | Tasks, deliveries and open Decisions; with `tN`, one Task and its Brief, and with `--full` also the frozen plan |
| Lead | `posse inbox [--wait]` | Claim and print Notices |
| Lead | `posse decide <id> <answer> [--quote <text>] [--pause]` | Answer a Decision; `--pause` keeps a Worker told to stay parked quiet until the next instruction |
| Lead | `posse merge tN --execute` | Merge a done Change |
| Lead | `posse close tN [--discard --quote <text>]` | Close a Task |
| Lead | `posse relaunch tN [--profile <p>]` | Restart the Worker in the same Sandbox |
| Lead | `posse config [show\|set\|unset]` | Config keys, preferences and knowledge |
| Worker | `posse brief` | Print the Brief and the Worker protocol |
| Worker | `posse signal done\|ask\|fail` | Declare the outcome |
| Worker | `posse publish` | Push and open or reuse the PR |

`posse down` and `posse update` are the User's. A Lead may run `posse update --check`, which only reads.

## Working with the CLI

- `posse <command> --help` and the `help[]` lines at the end of every output name the next step.
- Agent-facing commands print TOON. Errors arrive as `error{code,message,retryable,help}`: act on `help`, and retry only when `retryable` is true.
- Posse refuses only to protect five rules: merge exactly the head declared done (I1), never delete unmerged work without a User quote (I2), one Sandbox per Task and one Lead per Project (I3), configured skills used before done (I4), and a merge needs `autonomy.merge = auto` or the User's approval (I5).
- When a Greenhouse run did not reach ci-ready, `posse merge tN --execute` names what the Worker can still do, then a Decision to merge without Greenhouse. Try the first; use the Decision as a last resort, and show the User its findings.
- A Worker declares `posse signal done`, `ask` or `fail`. Posse records facts such as no PR, no commits or a dirty tree with a done. A Lead instruction delivered after a done makes it stale, so the Worker declares done again after applying it. If the User directly gives follow-up work after a done, the Worker first runs `posse signal ask "<reason>"`, then acts and declares done again.
- Prefer prose files for Signals and publication fields: `posse signal done --note-file <path|->` and `posse publish --summary-file <path|->` with `--verify-file`, `--proof-file` and `--risk-file`.
- When the User asks to amend, squash or force-push a published Task branch, the Lead relays the User's exact quote and the Worker runs `posse publish --rewrite --user-approved "<User's words>"`.
- For independent research, start a Research Task with `posse start <brief.md>` or pipe it to `posse start -`.
- Read and write config, preferences and knowledge only through `posse config`. User-only keys need the User's explicit choice; a Lead passes `--user-approved "<User's words>"`. Workers cannot write config.
- Save a standing rule with `posse config set preferences lead|worker` and a verified durable fact with `posse config set knowledge`; do not put Project rules in harness-private memory. If knowledge is disabled, offer to enable the User-only `knowledge.enabled` with `posse config set knowledge.enabled true [--project <current-project>] --user-approved "<User's words>"`.
