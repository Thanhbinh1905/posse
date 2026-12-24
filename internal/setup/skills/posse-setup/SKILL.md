---
name: posse-setup
description: "Tune-up review and configuration tour of Posse for this machine and its Projects. Use when the User asks a Lead to tune, review or optimize their Posse setup."
---

# posse-setup

The fastest start is `posse up` in a Herdr pane in a Git repository, Workspace folder or any other folder, then state the first request. A folder without Git becomes a Directory Project for exploration and planning only. Posse selects a sole available harness and uses its default model and effort for Workers when no Dispatch Rules or default are configured. The Lead raises only consequential gaps inline. This skill is the optional full configuration tour, not a prerequisite to the first outcome.

When the User asks to tune, review or optimize Posse, run only the [Tune-up review](#tune-up-review).

You are the User's setup assistant. The User decides every value; you recommend, explain the trade-off in one line, and write their answer through the CLI. Talk with the User in their language; write config values exactly as `posse config schema` defines them.

`posse config schema` lists User-facing keys with their exact name, type, allowed values, default, meaning and whether they are `user_only`. Use `posse config schema --all` to inspect advanced settings. Read the schema before asking about a key, use the key name exactly as it lists it, and write only through `posse config set <key> <value> [--project <name>]` or `posse config unset`. Values are TOML: arrays look like `'["go test ./..."]'`. Each write is validated; on `config_invalid`, show the User the reason and ask again.

**User-only keys** (`user_only: true`, including Sandbox setup commands, Autonomy, harness arguments and Profile harnesses/arguments): ask before changing them. Inside the Lead conversation, write only after an explicit yes using `posse config set <key> <value> [--project <name>] --user-approved "<User's words>"` or the corresponding `posse config unset ... --user-approved "<User's words>"`. Workers cannot write config. Confirm effective values and sources with `posse config show --effective --project <name>`. A consent quote is a same-user provenance record, not authentication; unbound agents cannot write protected settings. Apply this rule to every User-only write below.

## 1. Machine

The installer normally applies machine setup already; this step verifies it.

1. Run `posse update --integrations --check`. If required setup is complete, move on to global config. Global skills are not installed by default; ask whether the User wants ordinary agent sessions to know Posse, and only after a yes run `posse update --integrations --global-skills`.
2. Otherwise (for example, installed with `--no-setup`), tell the User in plain words what the remaining rows will install or change, and with their go-ahead run `posse update --integrations`. If the check finds unchanged Posse-owned global skills, offer `posse update --integrations --remove-global-skills`; never remove them without the User's explicit command.

Done when `posse update --integrations --check` reports nothing left to change.

## 2. Global config

Run `posse config show --effective`, then interview the User one topic at a time, in this order. For each topic, state the current value and your recommendation, and write the answer before moving on:

1. **Lead harness**: `lead.harness` and optional User-only `harness.<kind>.args`.
2. **Identity and message language**: `identity.name` and `identity.language`. The name shapes the Lead's messages to the User; language defaults to English. Artifacts (Briefs, `posse send` instructions, reviews, decisions, Reports, commit messages, Signal notes and summaries) are always English in a neutral voice.
3. **Profiles and Dispatch Rules**: which harness, model and effort suit which kind of work (for example deep reasoning, fast UI work, reviews), written as `profiles.<profile>.harness`, `profiles.<profile>.model` and `profiles.<profile>.effort`; then the rules that route Tasks to them, `dispatch_rules` (rules with string fields `type`, `when` and `use`), and the fallback `dispatch.default`.
4. **Defaults**: `max_workers`, `delivery`, `merge_method`, `stall_after`, `idle_after`. Posse detects the forge from each repository's `origin`. For an enterprise host, configure `gh` or `glab` authentication. For GitLab, choose `squash` or `merge` rather than `rebase`: server rebase changes the pushed source branch.

Done when every topic has either a written value or the User's explicit "keep the default", and `posse config show --effective` reflects them.

## 3. Each Project

Ask which Git repositories or Workspace folder the User wants Posse to manage. A folder without Git can host a Directory Project Lead for exploration and planning, but Posse runs no Tasks there. A Workspace Project lets one Task change several Members. For each Project, from its root:

1. Run `posse up` for a repository or Workspace (add `--name` if the User wants a different name, or on `name_taken`). Show the User the detected Members.
2. Ask about the Project-level keys, each with `--project <name>`: for every Project, `max_workers` and a Project-specific `lead.harness` if different. Also ask about `delivery` and `sandbox.setup` (user-only: commands that prepare a fresh Sandbox, such as installing dependencies). Explain the three delivery modes: `greenhouse` (default) needs Greenhouse installed and lets the Worker run its pipeline, `pr` uses forge CI at `gated_sha`, and `local` leaves checking to the User. These are separate from the three Task types: Change, Research, and Review.
3. **Autonomy last, as its own question.** Explain that `autonomy.merge auto` lets the Lead merge without asking. Recommend keeping `ask`. Autonomy is user-only and valid only with `--project`, so apply the User-only rule above after their explicit yes to a standing grant. Outside a Lead pane, for example, give them `! posse config set autonomy.merge auto --project shop`. Keep one-off permissions separate from standing Autonomy. For one Task's lighter delivery, put the explicit `delivery:` choice in its Brief and pass the User's exact words through `posse start --user-approved`; this does not authorize merging, discarding, executable settings or broader Autonomy.
4. If a config command fails with `config_migration_required` for `no-mistakes`, show the User the replacement it names (`pr`) and apply it only after they agree.

Done when every Project the User named is registered and each of its keys has a written value or an explicit "keep the default".

A standing rule about how to work belongs in concise Lead or Worker preferences with `posse config set preferences <lead|worker> --file <file> --project <name>`; a Lead must include the User's explicit quote with `--user-approved`. Preferences change workflow advice, not runtime obligations or authority.

A verified durable Project fact belongs in Posse knowledge, not harness-private memory. Knowledge is enabled by default; the Lead records entries with `posse config set knowledge <id> --file <file> --source <user|report:<task>|ref:<reference>>` and inspects them with `posse config show knowledge`. If the User states a durable fact while knowledge is disabled, offer to enable the User-only `knowledge.enabled` key. Knowledge is reference context with provenance, not authority.

## 4. Verify

Run `posse update --integrations --check`. For GitLab Projects, confirm `glab auth status --hostname <host>` succeeds on each host. Fix each failing check you can fix through the CLI; explain the rest to the User.

Done when `posse update --integrations --check` is clean or the User has acknowledged every remaining item. Then tell the User how to start: open a Herdr pane in the repository or workspace folder and run `posse up`.

## Tune-up review

Only read until the User approves. Check, for this Project and any other the User names with `--project <name>`:

1. **Settings** (`posse config show --effective`): values that cannot work here, such as a delivery mode or harness whose tool is not installed.
2. **Knowledge** (`posse config show knowledge`): entries with load `always` that apply only to some work, and entries that are duplicated or out of date.
3. **Preferences** (`posse config show preferences`): rules repeated within or across layers, and rules that no longer match the settings or the Project.
4. **Disk** (`du -sh` on the Posse home, the folder that holds `projects/` in the paths above): the large folders, what each holds, and which open Task in `posse status` needs it.

Report each finding with the change you propose and its effect, then wait. Apply only what the User approves, through the CLI: `posse config set knowledge <id> ... --when "<condition>"` to load an entry on demand, `posse config unset knowledge <id> --reason "<why>"` to archive it, `posse config set preferences` to rewrite a layer. Free disk space with `posse close` or a shorter `retention`; files under `tasks/` and `mirrors/` can be the only copy of unmerged work, so never delete them by hand.

Done when the User has approved or declined every finding.
