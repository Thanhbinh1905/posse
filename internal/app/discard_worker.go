package app

import "github.com/thanhbinh1905/posse/internal/axi"

type discardIntentPayload struct {
	Discard          bool   `json:"discard"`
	UserQuote        string `json:"user_quote"`
	KeepPullRequests bool   `json:"keep_pull_requests,omitempty"`
}

func discardIdentityRefused(reason string) error {
	return axi.Failure("discard_agent_identity_unavailable", reason, true, "Inspect `posse peek <task>` and preserve any replacement or unrelated work", "Retry `posse teardown <task> --discard --user-approved \"<User's original words>\"` only after verifying Worker ownership")
}
