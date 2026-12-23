package harness

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Map translates native hook names without inferring state from terminal output.
func Map(source, name string, raw []byte) (kind, skill string) {
	var p map[string]any
	if json.Unmarshal(raw, &p) != nil || p == nil {
		return "unknown", ""
	}
	kind = "unknown"
	switch source {
	case "claude", "codex":
		if text(p, "agent_id") != "" {
			return kind, ""
		}
		switch name {
		case "UserPromptSubmit":
			kind = "turn_start"
		case "Stop":
			kind = "turn_end"
		case "notify":
			if text(p, "type") == "agent-turn-complete" {
				kind = "turn_end"
			}
		case "PermissionRequest":
			kind = "approval_wait"
		case "Notification":
			if text(p, "notification_type") == "permission_prompt" {
				kind = "approval_wait"
			}
		case "SessionStart":
			if source := text(p, "source"); source == "startup" || source == "resume" {
				kind = "session_start"
			}
		case "SessionEnd":
			kind = "exit"
		case "StopFailure":
			if e := text(p, "error"); e == "rate_limit" || e == "billing_error" {
				kind = "usage_limit"
			}
		case "PostToolUse":
			skill = toolSkill(text(p, "tool_name"), object(p, "tool_input"))
		}
	case "pi":
		switch name {
		case "agent_start":
			kind = "turn_start"
		case "agent_settled":
			kind = "turn_end"
		case "ui_prompt_start":
			kind = "approval_wait"
		case "session_shutdown":
			kind = "exit"
		case "after_provider_response":
			kind = "turn_start"
			if p["status"] == float64(429) {
				kind = "usage_limit"
			}
		case "agent_end":
			messages, _ := p["messages"].([]any)
			for _, m := range messages {
				v, _ := m.(map[string]any)
				message := text(v, "errorMessage")
				if text(v, "role") != "assistant" || text(v, "stopReason") != "error" || message == "" {
					continue
				}
				if isUsageLimit(message) {
					kind = "usage_limit"
				} else if kind != "usage_limit" {
					kind = "provider_error"
				}
			}
		case "tool_call":
			kind = "tool_call"
			skill = toolSkill(text(p, "toolName"), object(p, "input"))
		}
	case "opencode":
		props := object(p, "properties")
		switch name {
		case "session.status":
			status := object(props, "status")
			switch text(status, "type") {
			case "busy":
				kind = "turn_start"
			case "retry":
				if isUsageLimit(text(status, "message")) {
					kind = "usage_limit"
				}
			}
		case "session.error":
			if isUsageLimit(text(object(object(props, "error"), "data"), "message")) {
				kind = "usage_limit"
			}
		case "session.idle":
			kind = "turn_end"
		case "permission.asked", "question.asked":
			kind = "approval_wait"
		case "server.instance.disposed", "dispose":
			kind = "exit"
		case "tool.execute.after":
			skill = toolSkill(text(p, "tool"), object(p, "args"))
		}
	case "herdr":
		switch name {
		case "pane.exited", "pane.closed", "workspace.closed":
			kind = "pane_exit"
		}
	}
	if skill != "" {
		kind = "skill"
	}
	return kind, skill
}

var usageLimit429 = regexp.MustCompile(`(?i)(?:\b(?:error|status|http)\b[^\n]{0,16}\b429\b|\b429\b[^\n]{0,16}\b(?:error|status|too many requests)\b|\(429\))`)
var usageLimitEvidence = regexp.MustCompile(`(?i)(?:\b(?:hit|reached|exceeded|exhausted)\b[^\n]{0,40}\b(?:usage[ _]limit|quota|rate[ _]limit)\b|\b(?:usage[ _]limit|quota|rate[ _]limit)\b[^\n]{0,40}\b(?:reached|exceeded|exhausted|hit)\b|\busage_limit_reached\b|\brate_limit\b|\binsufficient_quota\b|\binsufficient credit\b|\bmodel_cooldown\b|\bbilling_error\b|\bpayment required\b|\bbilling\b[^\n]{0,40}\b(?:limit reached|error|payment required)\b)`)

func isUsageLimit(message string) bool {
	return usageLimit429.MatchString(message) || usageLimitEvidence.MatchString(message)
}

func ProviderError(raw []byte) string {
	var p map[string]any
	if json.Unmarshal(raw, &p) != nil {
		return ""
	}
	messages, _ := p["messages"].([]any)
	for i := len(messages) - 1; i >= 0; i-- {
		if v, ok := messages[i].(map[string]any); ok && text(v, "role") == "assistant" && text(v, "stopReason") == "error" && text(v, "errorMessage") != "" {
			errorText := strings.Join(strings.Fields(text(v, "errorMessage")), " ")
			if runes := []rune(errorText); len(runes) > 200 {
				return string(runes[:200])
			}
			return errorText
		}
	}
	return ""
}

func text(p map[string]any, key string) string           { s, _ := p[key].(string); return s }
func object(p map[string]any, key string) map[string]any { v, _ := p[key].(map[string]any); return v }

func toolSkill(tool string, input map[string]any) string {
	switch strings.ToLower(tool) {
	case "skill":
		name := text(input, "skill")
		if name == "" {
			name = text(input, "name")
		}
		return name[strings.LastIndex(name, ":")+1:]
	case "read":
		for _, key := range []string{"file_path", "path", "filePath"} {
			path := text(input, key)
			if filepath.Base(path) == "SKILL.md" {
				return filepath.Base(filepath.Dir(path))
			}
		}
	case "bash", "shell", "exec_command":
		command := text(input, "command")
		if command == "" {
			command = text(input, "cmd")
		}
		// Only file-reading commands count, not mentions in output or writes.
		match := regexp.MustCompile(`(?:^|[;&|]\s*)\s*(?:cat|head|tail|sed|less|more)\s+[^\n;&|]*?([^\s'"/]+)/SKILL\.md`).FindStringSubmatch(command)
		if len(match) > 1 {
			return match[1]
		}
	}
	return ""
}

func Background(raw string) bool {
	var p struct {
		Tasks []struct {
			Status string `json:"status"`
		} `json:"background_tasks"`
	}
	_ = json.Unmarshal([]byte(raw), &p)
	for _, task := range p.Tasks {
		if task.Status == "running" {
			return true
		}
	}
	return false
}

// NextRetry is when OpenCode sends the request of a retry status again.
func NextRetry(raw string) time.Time {
	var p map[string]any
	_ = json.Unmarshal([]byte(raw), &p)
	next, _ := object(object(p, "properties"), "status")["next"].(float64)
	return time.UnixMilli(int64(next))
}

var resetPattern = regexp.MustCompile(`(?i)"reset_time"\s*:\s*"([^"]+)"|\b(?:resets?(?: after| at| in)?|try again(?: in| at)?)\s+([^()"\\]+?)\s*(?:[()".\\]|$)`)

func UsageLimit(source, raw string) (message, resets string) {
	var p map[string]any
	_ = json.Unmarshal([]byte(raw), &p)
	switch source {
	case "claude":
		message = text(p, "last_assistant_message")
	case "pi":
		messages, _ := p["messages"].([]any)
		for _, m := range messages {
			if v, _ := m.(map[string]any); text(v, "errorMessage") != "" {
				message = text(v, "errorMessage")
			}
		}
	case "opencode":
		props := object(p, "properties")
		message = text(object(props, "status"), "message") + text(object(object(props, "error"), "data"), "message")
	}
	message = strings.Join(strings.Fields(message), " ")
	if match := resetPattern.FindStringSubmatch(message); match != nil {
		resets = strings.TrimSpace(match[1] + match[2])
	}
	return message, resets
}

const nudgeText = "Posse: you ended your turn without a done, ask or fail Signal. Keep working until the Task is done, then run `posse signal done`. If you are blocked or need a decision, run `posse signal ask \"<question>\"`; if the work cannot be done, run `posse signal fail \"<reason>\"`."

// Nudge is what a turn-end hook prints to continue the turn: a Claude or
// Codex Stop hook decision, or text that pi.ts sends as a user message.
func Nudge(source, name string, raw []byte) string {
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	switch {
	case (source == "claude" || source == "codex") && name == "Stop" && !Background(string(raw)):
		data, _ := json.Marshal(map[string]string{"decision": "block", "reason": nudgeText})
		return string(data)
	case source == "pi" && name == "agent_settled" && p["aborted"] != true:
		return nudgeText
	}
	return ""
}
