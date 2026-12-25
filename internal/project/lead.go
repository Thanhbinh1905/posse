// Package project owns what a Project's Lead is told at launch.
package project

import (
	_ "embed"
	"strings"

	"github.com/thanhbinh1905/posse/internal/config"
)

//go:embed assets/lead.md
var leadTemplate string

//go:embed assets/delegation.md
var Delegation string

const fallbackWake = " If Posse types `[posse] <n> items: run posse inbox`, run `posse inbox` and handle what it prints."

var wakes = map[string]string{
	"claude-hook":                       "A Claude Code `Stop` hook brings each batch of Notices into this conversation as a `[posse] Notices:` message. Do not run `posse inbox --wait`; end your turn and let that message wake you.",
	config.NoticeDeliveryWatch:          "Keep exactly one `posse inbox --wait` running as a background command without a timeout. When it completes, handle the Notices it printed, start the next one in the background and end your turn. Start it only as its own background command, never with `&` inside another command. To stop a stray waiter, stop its background task in your harness. If it has none, run `kill <pid>` for the one PID whose working directory is this Project. Never use `pkill` or `killall`: they also stop other Projects' waiters.",
	config.NoticeDeliveryCodexQueue:     "Posse queues each batch of Notices into this conversation as a `[posse] Notices:` message. Do not run `posse inbox --wait`; end your turn and let that message wake you.",
	config.NoticeDeliveryPiExtension:    "The Pi extension forwards each batch of Notices into this conversation. Do not run `posse inbox --wait`; end your turn and let that message wake you.",
	config.NoticeDeliveryOpenCodePlugin: "The OpenCode plugin forwards each batch of Notices into this conversation once the session is idle. Do not run `posse inbox --wait`; end your turn and let that message wake you.",
	config.NoticeDeliveryPrompt:         "Run `posse inbox` before you answer the User so waiting Notices are not missed, then end your turn.",
}

// Lead holds the values the Lead file leaves open.
type Lead struct {
	Project  string
	Identity string
	Language string
	Delivery string
}

// LeadInstructions renders the shipped Lead file.
func LeadInstructions(lead Lead) string {
	return strings.NewReplacer(
		"{{project}}", lead.Project,
		"{{identity}}", lead.Identity,
		"{{language}}", lead.Language,
		"{{delegation}}", strings.TrimSpace(Delegation),
		"{{wake}}", wakes[lead.Delivery]+fallbackWake,
	).Replace(leadTemplate)
}
