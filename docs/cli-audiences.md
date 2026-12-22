# CLI command audiences

[Architecture, section 10](rebuild/architecture.md#10-surface) lists the commands by audience. The User runs `posse up`, `posse down` and `posse update`. The Lead and Workers use agent-only commands, which emit TOON and reject `--json` and `--format`.

## Agent relays

The Pi and OpenCode Lead adapters run `posse inbox --wait` and forward its AXI output verbatim. They do not inspect Notice fields. CLI tests decode agent output with `axi.DecodeCLIOutput`.

When `posse inbox` has no unclaimed Notices, it returns the newest fully read batch as `already_read` with its `already_read_at` time. `posse inbox --wait` does not return already-read Notices.

## JSON interfaces

The board is a browser page, not an agent. Its refresh script reads JSON from `posse _adapter dashboard`, the only supported machine-data endpoint. Hidden compatibility routes serve resident adapters until restart.

Forge and reviewer protocols, update preflight and Herdr plugin inventory use JSON. These program interfaces do not change agent output.
