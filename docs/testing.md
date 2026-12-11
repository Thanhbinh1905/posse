# Tests and CI

CI has two tiers, plus a nightly flake run.

- **Pull request gate**, within 5 minutes. `scripts/preflight.sh` defines it and CI runs each step as one job: `lint` (format, vet, staticcheck, generated code, line ceilings, migration versions), `build` (the four release targets), `test` (tests of the packages the PR changes, without the race detector) and `contract` (`internal/e2e/contract_*`). Run `scripts/preflight.sh` before `posse publish`. A change that makes the gate take longer than 5 minutes must delete or speed up tests until it fits.
- **Push to `main`**: the full suite, `go test -race ./...` and every E2E test. A release tag publishes only a commit whose full suite passed.
- **Nightly**: `.github/workflows/flakes.yml` runs the race suite three times and the E2E suite twice on `main`. Every test already passed on `main`, so a failure marks a flaky test; the job summary counts failures per test.

A Go file may have at most 1,000 lines. `scripts/file-length-ceilings` records `<lines> <path>` for each file that was longer when the limit started, and `scripts/rebuild-metrics.sh --check <base>` fails when a file exceeds its ceiling or the PR raises a ceiling. Lower a ceiling when its file shrinks.

Run the full suite locally, from the repo root:

```sh
go test -race -count=1 -timeout=60m ./...
go test -tags=e2e,perf -count=1 -timeout=2h ./internal/e2e
```

E2E needs the Herdr release pinned in `.github/actions/herdr/action.yml` on `PATH`.

A test may be quarantined only while an open GitHub issue assigned to a named owner records the test, the reason, and an expiry date. Quarantine is a tracking label, not a CI exclusion: quarantined tests keep running in their normal jobs and their failures stay visible. Do not add skip directives, filters or allow-failure rules for quarantined tests.

## Run the full race suite in a Worker

On Linux with a systemd user manager, run this from the repo root:

```sh
posse heavy -- systemd-run --user --scope -p TasksMax=400 -p MemoryMax=6G \
  env GOMAXPROCS=4 go test -race -p 2 -parallel 2 -count=1 -timeout 35m ./...
```

`-p` limits concurrent package builds and test binaries. `-parallel` limits tests that use `t.Parallel` within each binary. `GOMAXPROCS` also limits how many subprocesses the unfiltered `internal/app` suite starts. Keep all three limits: the scope counts threads and subprocesses, not just package test binaries.

## Codex memory regression

`go test -tags=e2e ./internal/e2e -run '^TestCodexMemoryCannotReopenCompletedAuthorDuringReview$' -count=1 -v` uses the installed Codex CLI, an isolated Herdr server, and a loopback Responses provider. It makes no paid model calls and uses synthetic memory state. CLI 0.166.0 generates the real Phase 2 prompt in a separate memory thread. A request barrier holds its tool response until the author completes and Review starts. The response policy does not inspect launch flags. The test also delivers an authorized Lead follow-up to the root Worker.

The test skips when Codex is absent. CI without that binary therefore covers the launch contract but cannot verify the real memory-thread behavior. The deterministic provider verifies prompt, tool, Signal, and Task boundaries; it does not predict live-model intent or establish general filesystem containment.
