# Tests and CI

CI has two tiers, plus a nightly flake run.

- **Pull request gate**, within 5 minutes. `scripts/preflight.sh` defines it: `lint` (format, vet, staticcheck, generated code, line ceilings, migration versions), `build` (the four release targets), `test` (tests of the packages the PR changes, without the race detector) and `e2e` (the E2E tests that execute the changed code, below). CI runs each step as one job and splits the E2E tests into shards. Run `scripts/preflight.sh` before `posse publish`. A change that makes the gate take longer than 5 minutes must delete or speed up tests until it fits.
- **Push to `main`**: the full suite, `go test -race ./...` and every E2E test. A release tag publishes only a commit whose full suite passed. Main can break when a test the selection missed fails; fix it forward with a new PR.
- **Nightly**: `.github/workflows/flakes.yml` runs the race suite three times and the E2E suite twice on `main`. Every test already passed on `main`, so a failure marks a flaky test; the job summary counts failures per test.

## E2E selection

The `e2e-map` job on every push to `main` runs each top-level E2E test in its own process, with the test binary and every `posse` binary the test builds compiled with coverage. It uploads `e2e-map-<commit>`: for each test, the file:line blocks it executed and its duration. Test results in that job do not gate anything.

On a pull request, `scripts/e2e-select.py select` downloads the map of the nearest of the last 50 first-parent commits of the base, diffs the PR against that commit and selects:

- in a changed Go file: tests that executed a changed block; a change outside any executed block selects the tests that executed its function, and a changed `type`, `var` or `const` selects every test that executed code in that package. Comment-only and import changes select nothing. A new Go file selects the tests that executed its package; a deleted one, the tests that executed it.
- in a changed E2E test file: the test containing the change, or every test that reaches a changed helper through the package's identifiers.
- a non-Go file inside a Go package (an embedded asset or migration): the tests that executed that package.
- any other file, including `internal/e2e/testdata`: the tests whose code names the file in a string literal. Markdown outside Go packages selects nothing, and `testdata` outside `internal/e2e` belongs to unit tests.
- `go.mod`, `go.sum` or `.github/actions/`: every test.
- no map found: every test.

It prints every selected test with its reasons, also in the job summary, and assigns them longest first to the fewest shards (at most 10) whose estimated time is at most 150 seconds. A shard's estimate is its serial tests' durations plus its parallel tests' durations divided by 4.

Coverage is written when a process exits normally or calls `os.Exit`. A process killed by a signal, such as a daemon a test stops, records nothing, so code that runs only there can be under-selected. Main's full run covers it.

`scripts/preflight.sh e2e` runs the same selection locally with `gh`, in one `go test` process. Without `gh` access or a map it runs every E2E test.

A Go file may have at most 1,000 lines. `scripts/file-length-ceilings` records `<lines> <path>` for each file that was longer when the limit started, and `scripts/rebuild-metrics.sh --check <base>` fails when a file exceeds its ceiling or the PR raises a ceiling. Lower a ceiling when its file shrinks.

Run the full suite locally, from the repo root:

```sh
go test -race -count=1 -timeout=60m ./...
go test -tags=e2e,perf -count=1 -timeout=2h ./internal/e2e
```

E2E needs the Herdr release pinned in `.github/actions/herdr/action.yml` on `PATH`.

A test may be quarantined only while an open GitHub issue assigned to a named owner records the test, the reason, and an expiry date. Quarantine is a tracking label, not a CI exclusion: quarantined tests keep running in their normal jobs and their failures stay visible. Do not add skip directives, filters or allow-failure rules for quarantined tests.

## Run the full race suite in a Worker

Run this from the repo root:

```sh
env GOMAXPROCS=4 go test -race -p 2 -parallel 2 -count=1 -timeout 35m ./...
```

A confined Worker cannot reach the systemd user manager. Outside a Worker, prefix the command with `systemd-run --user --scope -p TasksMax=400 -p MemoryMax=6G` to also cap threads and memory.

`-p` limits concurrent package builds and test binaries. `-parallel` limits tests that use `t.Parallel` within each binary. `GOMAXPROCS` also limits how many subprocesses the unfiltered `internal/app` suite starts. Keep all three limits: `TasksMax` counts threads and subprocesses, not just package test binaries.

## Codex memory regression

`go test -tags=e2e ./internal/e2e -run '^TestCodexMemoryCannotReopenCompletedAuthorDuringReview$' -count=1 -v` uses the installed Codex CLI, an isolated Herdr server, and a loopback Responses provider. It makes no paid model calls and uses synthetic memory state. CLI 0.166.0 generates the real Phase 2 prompt in a separate memory thread. A request barrier holds its tool response until the author completes and Review starts. The response policy does not inspect launch flags. The test also delivers an authorized Lead follow-up to the root Worker.

The test skips when Codex is absent. CI without that binary therefore covers the launch contract but cannot verify the real memory-thread behavior. The deterministic provider verifies prompt, tool, Signal, and Task boundaries; it does not predict live-model intent or establish general filesystem containment.
