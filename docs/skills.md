# Recommended skill set

Posse ships two kinds of skills.

- **Platform skills** (`posse`, `posse-setup`, `posse-down`, `posse-update`, `posse-better-each-day`) come with the runtime and always load into Posse-launched sessions.
- **Workflow skills** are the recommended set below. They load only when listed in the `[skills]` config block, so you decide what each Lead and Worker carries.

Install Posse first (see the README), then adopt as much of the set as you want.

## Choose skills for a role

Ask the Lead to check `posse config show --effective` first. A write replaces the role's entire list, so include the skills you want to keep. For example, to use only these two skills for Change Tasks in `shop`:

```sh
posse config set skills.change '["posse-deslop", "posse-unslop"]' --project shop --user-approved "<User's words>"
```

## The `[skills]` block

```toml
[skills]
lead     = ["posse-whats-next", "posse-catch-up", "posse-enlighten-me", "posse-research",
            "posse-brainstorming", "posse-sharpen", "posse-spec", "posse-tickets",
            "posse-build", "posse-board", "posse-arena", "posse-triage",
            "posse-diagnose", "posse-technical-writing", "posse-unslop"]
change   = ["posse-diagnose", "posse-deslop", "posse-no-comments",
            "posse-technical-writing", "posse-unslop", "~/my-skills/go-style"]
review   = ["posse-technical-writing", "posse-unslop"]
research = ["posse-research", "posse-technical-writing", "posse-unslop"]
```

Each entry is a bundled skill name or an absolute or `~/` path to a directory holding `SKILL.md`. An entry that does not resolve is skipped with a warning naming it and the file that holds it; `posse config set` rejects a new one. A Project list replaces the global list for that role. A Task's skills are frozen when it starts, so edits affect new Tasks and Leads only. `posse start` warns for each bundled skill the Brief names that the Task's role does not load. The Lead prompt routes the User's words only to the Intake skills the Lead loads. Edit the block to remove skills or add your own.

| Key | Loaded into | Purpose |
|---|---|---|
| `lead` | the Lead session | talk with the User, clarify, plan, split, supervise |
| `change` | Workers of Change Tasks, including CI fix turns | edit code, test, open a PR |
| `review` | Review Task Workers | review a Change and record a verdict |
| `research` | read-only Research Workers | read sources, write a Report |

A Worker's protocol lists its role skills and the step each one belongs to: `posse-diagnose` at the start of a Change (investigate only when the Change fixes a reported bug), `posse-deslop` and `posse-no-comments` before the `done` Signal, and `posse-technical-writing` and `posse-unslop` on PR text, commit messages and Reports before `posse publish` and `done`. `posse publish` and `posse signal done` print a `skill_checklist` of the role skills for that step. Launch-installed hooks record skill invocations and reads of `SKILL.md` for Claude Code, Codex, Pi, and OpenCode. The checklist marks each skill `yes` or `no`, and `posse status <task>` lists use counts. Tasks launched without hook support show `skills_unverified`.

A role skill listed in `[skills]` is required. While one has 0 recorded uses, `posse signal done` fails with `role_skills_unused` naming it, and the `merge_ready` Notice names it. There is no setting to relax this. Tasks launched without skill-use recording are not refused, because their uses are unknown.

Worker-written Signal Notice summaries are limited to 2,048 bytes. A truncated summary ends with a pointer to `posse status <task>`, which shows the full Signal note.

## Skills

Say the plain words in the Lead pane and the matching skill starts.

| Skill | Role | Say |
|---|---|---|
| `posse-whats-next` | lead | "what should I do now?" |
| `posse-catch-up` | lead | "where are we?" |
| `posse-enlighten-me` | lead | "explain X" |
| `posse-research` | lead, research | "research X" |
| `posse-brainstorming` | lead | "develop this idea" |
| `posse-sharpen` | lead | "lock this idea" |
| `posse-spec` | lead | "write the spec" |
| `posse-arena` | lead | "compare designs for this one-way door" |
| `posse-tickets` | lead | "break it into tickets" |
| `posse-triage` | lead | "triage these issues" |
| `posse-build` | lead | "build the tickets" |
| `posse-board` | lead | "open the board" (needs [Lavish](board.md)) |
| `posse-diagnose` | lead, change | "this is broken" |
| `posse-deslop` | change | Workers clean their own diff before publishing |
| `posse-no-comments` | change | Workers drop needless comments before publishing |
| `posse-technical-writing` | lead, change, review, research | prose in any language |
| `posse-unslop` | lead, change, review, research | removes AI tells from prose |
