# E2E tests

## Rebuild contract

`contract_*_test.go` is the behavior contract for [the Posse rebuild (#1618)](https://github.com/Thanhbinh1905/posse/issues/1618). Later waves must keep all eight `TestContract*` tests green:

- PR delivery: Brief, Worker commit, publish, done, approved merge of that head, and Task closure.
- Local delivery: the same lifecycle without a PR.
- I1: a later PR push cannot land under the earlier done declaration.
- I2: discard requires a User quote and leaves unmerged work recoverable from a Git bundle.
- I3: concurrent Tasks have separate Sandboxes; a second Lead for the Project is refused.
- I4: a configured skill must be used before done.
- Research: teardown leaves no Task branch or PR, and the Lead can read `report.md`.
- Review: `review_of` records a verdict; `changes_requested` blocks merge until a later pass.

The suite invokes the built `posse` binary and reads CLI output, Git results, and Report files. It does not seed Tasks or assert database rows, Notice kinds, or message wording. The shared PR lifecycle fixture supplies an isolated Herdr server, fake agents, and a fake forge. Its setup currently discovers the Lead through the store; the contract closes that handle before running any scenario. Preserve or replace this setup seam when deleting the older E2E tests.

The forge fake records merge requests; the PR test checks the requested head before simulating the forge's accepted fast-forward. No real forge or model is required. Commands use today's config keys and terminal states; rebuild waves can update those CLI details without weakening the outcomes.

Run the suite with Go, Git, Herdr, and Python 3 on `PATH`:

```sh
go test -tags=e2e ./internal/e2e -run '^TestContract' -count=1 -v
```

`scripts/run-e2e-shard.sh` discovers these tests automatically. They run in the PR E2E matrix and the duplicate main-branch matrix; no separate CI test list is needed.
