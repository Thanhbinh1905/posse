//go:build posse_e2e_harness

package app

// e2eHarnessBuild marks a binary built by the E2E suite, whose fake harnesses
// record evidence outside their Sandbox.
const e2eHarnessBuild = true
