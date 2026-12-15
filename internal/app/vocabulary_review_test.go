package app

import (
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
)

func TestLegacyWatchRejectsNonAdapterInvocations(t *testing.T) {
	service := testService(t.TempDir(), herdr.NewFake())
	for _, args := range [][]string{
		{}, {"--json"}, {"--json", "--ack", "all"}, {"--poll-only"}, {"--json", "--poll-only"}, {"--json", "--repair"},
		{"--handoff", "--destination", "pi:old"}, {"--json", "--handoff", "--destination", "claude:old"},
		{"--json", "--handoff", "--destination", "pi:old", "--repair"},
		{"--json", "--receipt", "old", "--receipt-outcome", "accepted", "--ack", "all"},
		{"--json", "--handoff", "--destination", "pi:old", "--help"},
	} {
		code, output := runCLI(t, service, append([]string{"lookout"}, args...)...)
		if code != 2 || !strings.Contains(output, "was removed; use posse inbox --wait") {
			t.Fatalf("legacy User invocation %v escaped tombstone: %d %s", args, code, output)
		}
	}
}
