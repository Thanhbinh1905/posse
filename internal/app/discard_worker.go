package app

import (
	"github.com/thanhbinh1905/posse/internal/cli"
)

type discardActionPayload struct {
	Discard          bool   `json:"discard"`
	UserQuote        string `json:"user_quote"`
	KeepPullRequests bool   `json:"keep_pull_requests,omitempty"`
	KeepBranch       bool   `json:"keep_branch"`
}

func discardIdentityRefused(reason string) error {
	return cli.Fail("ownership_uncertain", reason, "Inspect `posse status <task>` and preserve any replacement or unrelated work", "Retry `posse close <task> --discard --user-approved \"<User's original words>\"` only after verifying Worker ownership").WithRetry(true)
}
