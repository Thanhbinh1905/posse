![Posse: One Lead. A whole crew. Running on Herdr.](docs/banner.svg)

# Posse

**One Lead. A whole crew. Running on Herdr.**

The name stands for Personal Orchestrated Supervised Separated Executors. Posse coordinates coding agents in Git repositories. You describe an outcome to a Lead in Herdr. The Lead delegates work to Workers in separate Git worktrees, tracks their progress, and brings their changes back for review and delivery.

## Install

You need [Herdr](https://github.com/herdrdev/herdr) with protocol 22 or newer, Git, and an agent supported by your Herdr installation. To open pull requests, authenticate the forge CLI for your repository (`gh` for GitHub or `glab` for GitLab).

Review the [installer](install.sh), then run:

```sh
curl -fsSL https://raw.githubusercontent.com/Thanhbinh1905/posse/main/install.sh | sh
```

The installer downloads the `posse` binary to `~/.local/bin` by default. It asks where posse keeps its data (press Enter for `~/.posse`), then prepares your agents: hooks, the Herdr plugin and the recommended workflow skills. To install only the binary, add `--no-setup` after `sh -s --`; run `posse update --integrations` later.

## Updating

Direct home upgrades are supported from v0.33.0. Update homes from an older release to v0.33.0 before upgrading further.

## Delegate your first task

1. Create a new Herdr workspace: press `Ctrl+B`, then `Shift+N`.
2. In the new workspace's shell, change to your Git repository and run `posse up`. If Posse has not registered the Project, it shows what it found and asks before registering it. The agent opens right away and sets up the Lead itself: it tells you when it is ready, or what is wrong and what to do next. If the Project already has a Lead, the agent only shows you the status and asks whether to take over. The Lead resumes its last conversation when that conversation exists for the same agent; otherwise, it starts a new one.
3. Tell the Lead what outcome you want, for example: "Fix the CSV export bug; open a PR, don't merge." When the Lead starts a Worker, you should see it in a tab. The Worker uses a separate Git worktree.

Run `posse up` from a shell pane, not a live Worker pane. Posse refuses to start a Lead from a Worker pane. When a queued message waits past `stall_after` for a missing or idle, unfocused Worker, Posse raises a Notice. Posse does not raise that Notice while the Worker is busy or its pane is focused.

To create the workspace from a Herdr shell instead, run `herdr workspace create --cwd /path/to/your/repository --focus`. Then run `posse up` in a shell in the new workspace. `posse down` refuses while Tasks remain and names each one with what it waits for.

Each Herdr workspace holds one Project and its Lead. Workers use tabs inside that workspace. To work on another Project, create another workspace, not another tab or pane. Task types are `change`, `research`, and `review`. Delivery modes are `greenhouse`, `pr`, and `local`: the Worker runs the Greenhouse pipeline, publishes a PR checked by forge CI, or leaves a committed branch for local integration without automated verification. A Brief may make delivery stricter, but loosening it from `greenhouse` to `pr` or `local`, or from `pr` to `local`, requires `posse start --user-approved "<User's words>"`. A single-repository Project configured for `pr` cannot select `greenhouse` in its Brief; set Project delivery to `greenhouse` first. Greenhouse also refuses a repository mirror with a pre-push hook it did not write. A Workspace member without its own delivery setting uses the Project setting; a member without a Git origin falls back to local delivery. Merge approval follows the Project's configured policy. When a merged Task's cleanup is still running after 10 seconds, `posse merge` and `posse close` report `in_progress` and the daemon finishes cleanup. If cleanup fails, the command returns the failure. `posse close <task> --keep-branch` keeps the local Task branch, and a retry of a failed cleanup keeps it too. Approved discard Decisions retain that choice. `posse close`, `posse merge`, and `posse down` report `branch_removed` from what Git holds; Workspace Projects include one `member_branches` row per repository. `posse down` reports each torn-down Task with its branch state. Posse cannot restore a branch that an earlier cleanup removed.

## Documentation

- [Architecture and decisions](docs/rebuild/architecture.md)
- [Recommended skills](docs/skills.md)
- [Archived decisions and specification](docs/adr/archive/)
- [GitHub Releases](https://github.com/Thanhbinh1905/posse/releases)

## Acknowledgements

Inspired by [firstmate](https://github.com/kunchenguid/firstmate). The CLI follows [AXI](https://axi.md).

## License

[MIT](LICENSE).
