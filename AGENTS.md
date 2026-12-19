# Posse repository instructions

When the User asks to publish or update a Posse release, follow [the release skill](.agents/skills/posse-release/SKILL.md). A release request authorizes its commit, tag, push, and publication steps; do not ask for approval again.

Create new Goose migrations with timestamp versions (`YYYYMMDDHHMMSS`, using `goose create` without `-s`); leave existing `000NN` migration files unchanged. Out-of-order application is enabled for branches that merge in a different order.

Before `posse publish`, run `scripts/preflight.sh`. It runs the same pull request gate as CI: lint, line ceilings, generated code, migration timestamp versions against `origin/main`, the build, tests of changed packages and the E2E tests that execute the changed code. Fix every failure first.

## Agent skills

### Issue tracker

GitHub Issues in `Thanhbinh1905/posse`, managed with the `gh` CLI. See `docs/agents/issue-tracker.md`.

### Triage labels

The five canonical labels, used as-is: `needs-triage`, `needs-info`, `ready-for-agent`, `ready-for-human`, `wontfix`. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: `CONTEXT.md` and `docs/adr/` at the repo root. See `docs/agents/domain.md`.
