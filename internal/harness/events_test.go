package harness

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestProviderErrorSkipsEmptyLaterError(t *testing.T) {
	payload := []byte(`{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"stream disconnected"},{"role":"assistant","stopReason":"error"}]}`)
	if got := ProviderError(payload); got != "stream disconnected" {
		t.Fatalf("ProviderError() = %q, want prior non-empty error", got)
	}
}

func TestProviderErrorKeepsOnlyOneLineWithinLimit(t *testing.T) {
	errorText := " provider error\n" + strings.Repeat("x", 250)
	payload, err := json.Marshal(map[string]any{"messages": []any{map[string]string{"role": "assistant", "stopReason": "error", "errorMessage": errorText}}})
	if err != nil {
		t.Fatal(err)
	}
	got := ProviderError(payload)
	if len([]rune(got)) != 200 || got[:14] != "provider error" {
		t.Fatalf("ProviderError() = %q, want one normalized line of 200 characters", got)
	}
}

func TestUsageLimitEventsRequireLimitEvidence(t *testing.T) {
	for _, tc := range []struct {
		source, name, payload string
		want                  string
	}{
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"stream error: stream disconnected before completion"}]}`, "provider_error"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"OpenAI API error (503): auth_unavailable: no auth available; model_not_found (reset after 8m)"}]}`, "provider_error"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"quota configuration could not be loaded"}]}`, "provider_error"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"billing service unavailable"}]}`, "provider_error"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"Connection error: connect ECONNREFUSED 127.0.0.1:20128"}]}`, "provider_error"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"OAuth refresh failed (HTTP 400): invalid_grant"}]}`, "provider_error"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"You have hit your ChatGPT usage limit"}]}`, "usage_limit"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"billing_error: account billing limit reached"}]}`, "usage_limit"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"OpenAI API error (429): rate_limit"}]}`, "usage_limit"},
		{"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"request id 1429, retry the connection"}]}`, "provider_error"},
		{"pi", "after_provider_response", `{"status":200}`, "turn_start"},
		{"opencode", "session.error", `{"properties":{"error":{"name":"APIError","data":{"message":"You exceeded your current quota"}}}}`, "usage_limit"},
		{"opencode", "session.error", `{"properties":{"error":{"name":"MessageAbortedError","data":{"message":"Aborted"}}}}`, "unknown"},
		{"opencode", "session.status", `{"properties":{"status":{"type":"retry","message":"provider request failed"}}}`, "unknown"},
		{"opencode", "session.status", `{"properties":{"status":{"type":"retry","message":"HTTP 429 Too Many Requests"}}}`, "usage_limit"},
		{"opencode", "session.status", `{"properties":{"status":{"type":"retry","message":"usage_limit_reached: limit exceeded"}}}`, "usage_limit"},
		{"opencode", "session.status", `{"properties":{"status":{"type":"retry","message":"You exceeded your current quota"}}}`, "usage_limit"},
		{"opencode", "session.status", `{"properties":{"status":{"type":"retry","message":"billing error: payment required"}}}`, "usage_limit"},
	} {
		t.Run(tc.source+"/"+tc.name+"/"+tc.want, func(t *testing.T) {
			if got, _ := Map(tc.source, tc.name, []byte(tc.payload)); got != tc.want {
				t.Fatalf("Map() = %q, want %q", got, tc.want)
			}
		})
	}
}
