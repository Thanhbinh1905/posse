---
name: posse-update
description: "Check for Posse updates and guide safe installation and Lead restarts."
disable-model-invocation: true
---

# posse update

`posse up` offers a newer release with `[Y/n]`; Enter updates before opening the Lead. Declining opens the Lead and suppresses that release's prompt; a later release prompts again. A dev build gets the offer only when the release includes its commit.

After an update, a running Lead keeps its old instructions until restarted. Run `posse up --replace` from a User shell in each Project with a running Lead. If you exit the Lead first, run `posse up` in that pane.

You may run `posse update --check` and `posse update --integrations --check` to report available releases and integration changes. The User runs `posse update` to install the latest release, or uses `--version vX.Y.Z` to select one. If the integration check lists Posse-owned global skills, the User runs `posse update --integrations --global-skills` from a User shell to refresh them.

Follow the CLI's current error output for recovery. Never run the command yourself when it installs a release or refreshes global skills.
