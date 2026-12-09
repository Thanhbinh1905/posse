# CLI command audiences

The User-facing CLI is limited to commands the User invokes directly. The Lead and Workers use agent-only commands, which emit TOON and reject `--json` and `--format`. The `HumanOutput` command property marks commands that may render human output. Hidden `_adapter watch` and `_adapter research` compatibility routes remain available only to a matching, recorded Lead harness so already-running adapters continue working until restart; they are not supported User commands.

| Command | Audience | Reason |
| --- | --- | --- |
| `posse` | human-facing | The User starts or checks a Project from the terminal. |
| `posse up` | human-facing | The User runs it directly for Project lifecycle, setup or diagnosis. |
| `posse attach` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse down` | human-facing | The User runs it directly for Project lifecycle, setup or diagnosis. |
| `posse lead` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse lead send` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse knowledge` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse knowledge show` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse knowledge set` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse knowledge archive` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse handoff` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse handoff write` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse preferences` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse preferences show` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse preferences path` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse preferences set` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse preferences move` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse lowkey` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse list` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse queue` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse queue move` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse queue profile` | agent-only | A Lead explicitly selects a Profile of the same agent kind for a queued Task. |
| `posse queue prerequisites` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse heavy` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse show` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse diff` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse accept` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse ask` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse decisions` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse decide` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse apply` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse dispatch` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse stats` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse start` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse task` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse task add-member` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse task amend` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse signal` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse publish` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse validate` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse candidate` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse candidate abandon` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse retitle` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse pr` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse pr inspect` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse pr reply` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse pr refresh` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse pr rerun` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse pr release` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse brief` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse status` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse send` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse unsend` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse peek` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse keys` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse interrupt` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse relaunch` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse merge` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review start` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review recover` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review fix` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review waive` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review carry` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review dispose` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review dispute` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review merge` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review followups` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review followups defer` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse review followups resolve` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse research` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse research list` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse research show` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse research start` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse research follow-up` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse research wait` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse research cancel` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse sync` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse teardown` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse watch` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse pool` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse clean` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse ack` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse project` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse project add` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse project init` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse project scan` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse project show` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse project move` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse project remove` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse config` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse config schema` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse config show` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse config set` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse config unset` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse skills` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse skills add` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse update` | human-facing | The User runs it directly for Project lifecycle, setup or diagnosis. |
| `posse _update-preflight` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse _greenhouse` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse _greenhouse review` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse _greenhouse stop` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse setup` | human-facing | The User runs it directly for Project lifecycle, setup or diagnosis. |
| `posse _home` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse recover` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse _herdr_started` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse _watch-pass` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse _context` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse _pi-lead` | agent-only | A Lead, Worker or integration runs it to inspect or operate Posse state. |
| `posse doctor` | human-facing | The User runs it directly for Project lifecycle, setup or diagnosis. |
| `posse ride` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |
| `posse holler` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |
| `posse unsaddle` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |
| `posse lookout` | agent-only | This hidden legacy spelling is rejected except for stored adapter traffic. |
| `posse remuda` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |
| `posse roster` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |
| `posse land` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |
| `posse sweep` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |
| `posse playbook` | agent-only | This hidden legacy spelling is rejected and directs callers to its replacement. |

## Existing JSON interfaces

| Program | Interface | Reason to keep JSON in this PR |
| --- | --- | --- |
| `internal/setup/skills/posse-board/refresh.sh` and its browser page | `posse _adapter dashboard` JSON output | The browser page consumes the sole supported machine-data endpoint. |
| Already-running Pi/OpenCode Lead adapters | Hidden `_adapter watch` and `_adapter research` JSON output | Caller-guarded compatibility until the Lead restarts; not a supported machine-data interface. |
| `notify.command` | JSON on stdin | This is a configured integration contract, not Posse CLI output. |
| `internal/app/greenhouse.go`, `internal/app/greenhouse_delivery.go`, and forge command adapters | JSON from `gh` and reviewer protocols | These are external program interfaces, not Posse CLI output. |
| `internal/app/update.go` and `internal/app/setup.go` subprocesses | JSON from Posse self-exec and Herdr CLI | These are private machine-to-machine interfaces used for update preflight, setup and Herdr plugin inventory. |
| Go CLI tests and E2E fixtures | TOON from agent-only commands | Tests decode command output with the shared `axi.DecodeCLIOutput` decoder. |

## Agent relays

The Pi and OpenCode adapters invoke `posse watch` and forward its AXI output verbatim. The Lead acknowledges handled Notice IDs with `posse ack`; the adapters do not inspect Notice or receipt fields.

## Human-facing output

Human-facing commands retain their explicit output formats. The board dashboard remains the only supported CLI machine-data JSON endpoint; hidden compatibility routes serve only resident adapters until restart.
