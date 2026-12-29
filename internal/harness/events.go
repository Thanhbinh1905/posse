package harness

import (
	"cmp"
	"encoding/json"
	"io"
	"path"
	"regexp"
	"strings"
	"time"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"
)

// eventKinds holds the native events whose name alone gives the kind.
var eventKinds = map[string]string{
	"claude UserPromptSubmit": "turn_start", "claude Stop": "turn_end", "claude PermissionRequest": "approval_wait", "claude SessionEnd": "exit",
	"pi agent_start": "turn_start", "pi agent_settled": "turn_end", "pi ui_prompt_start": "approval_wait", "pi session_shutdown": "exit",
	"opencode session.idle": "turn_end", "opencode permission.asked": "approval_wait", "opencode question.asked": "approval_wait",
	"opencode server.instance.disposed": "exit", "opencode dispose": "exit",
	"herdr pane.exited": "pane_exit", "herdr pane.closed": "pane_exit", "herdr workspace.closed": "pane_exit",
}

// Map translates native hook names without inferring state from terminal output.
func Map(source, name string, raw []byte) (kind string, skills []string) {
	var p map[string]any
	if json.Unmarshal(raw, &p) != nil || p == nil {
		return "unknown", nil
	}
	if source == "codex" {
		source = "claude"
	}
	if source == "claude" && text(p, "agent_id") != "" {
		return "unknown", nil
	}
	event, props := source+" "+name, object(p, "properties")
	kind = cmp.Or(eventKinds[event], "unknown")
	switch event {
	case "claude notify":
		if text(p, "type") == "agent-turn-complete" {
			kind = "turn_end"
		}
	case "claude Notification":
		if text(p, "notification_type") == "permission_prompt" {
			kind = "approval_wait"
		}
	case "claude SessionStart":
		if from := text(p, "source"); from == "startup" || from == "resume" {
			kind = "session_start"
		}
	case "claude StopFailure":
		if e := text(p, "error"); e == "rate_limit" || e == "billing_error" {
			kind = "usage_limit"
		} else if e == "authentication_failed" || e == "oauth_org_not_allowed" {
			kind = "approval_wait"
		} else if e == "server_error" {
			// Claude Code reports a lost connection and an HTTP 5xx response with this one code.
			kind = "provider_error"
		}
	case "claude PostToolUse":
		skills = toolSkills(text(p, "tool_name"), object(p, "tool_input"))
	case "pi after_provider_response":
		kind = "turn_start"
		if p["status"] == float64(429) {
			kind = "usage_limit"
		}
	case "pi agent_end":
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
	case "pi tool_call":
		kind = "tool_call"
		skills = toolSkills(text(p, "toolName"), object(p, "input"))
	case "opencode session.status":
		status := object(props, "status")
		if text(status, "type") == "busy" {
			kind = "turn_start"
		} else if text(status, "type") == "retry" && isUsageLimit(text(status, "message")) {
			kind = "usage_limit"
		}
	case "opencode session.error":
		if isUsageLimit(text(object(object(props, "error"), "data"), "message")) {
			kind = "usage_limit"
		}
	case "opencode tool.execute.after":
		skills = toolSkills(text(p, "tool"), object(p, "args"))
	}
	if len(skills) > 0 {
		kind = "skill"
	}
	return kind, skills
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
	message := text(p, "last_assistant_message")
	messages, _ := p["messages"].([]any)
	for i := len(messages) - 1; i >= 0 && message == ""; i-- {
		if v, ok := messages[i].(map[string]any); ok && text(v, "role") == "assistant" && text(v, "stopReason") == "error" {
			message = text(v, "errorMessage")
		}
	}
	message = strings.Join(strings.Fields(message), " ")
	if runes := []rune(message); len(runes) > 200 {
		return string(runes[:200])
	}
	return message
}

func text(p map[string]any, key string) string           { s, _ := p[key].(string); return s }
func object(p map[string]any, key string) map[string]any { v, _ := p[key].(map[string]any); return v }

func toolSkills(tool string, input map[string]any) []string {
	switch strings.ToLower(tool) {
	case "skill":
		if name := cmp.Or(text(input, "skill"), text(input, "name")); name != "" {
			return []string{name[strings.LastIndex(name, ":")+1:]}
		}
	case "read":
		for _, key := range []string{"file_path", "path", "filePath"} {
			if file := text(input, key); path.Base(file) == "SKILL.md" {
				return []string{path.Base(path.Dir(file))}
			}
		}
	case "bash", "shell", "exec_command":
		return shellSkills(cmp.Or(text(input, "command"), text(input, "cmd")), "")
	}
	return nil
}

// attachedScript matches a flag that carries the sed, rg or awk script with it.
var attachedScript = regexp.MustCompile(`^(-[nErsz]*[ef].|--(regexp|expression|file)=)`)

// shellSkills names every skill file the command reads, not those it writes or mentions.
func shellSkills(command, dir string) (skills []string) {
	defer func() { _ = recover() }() // An expansion that panics must not lose the hook event.
	script, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil
	}
	config := &expand.Config{
		CmdSubst:  func(io.Writer, *syntax.CmdSubst) error { return nil },
		ProcSubst: func(*syntax.ProcSubst) (string, error) { return "", nil },
	}
	literal := func(word *syntax.Word) string { s, _ := expand.Literal(config, word); return s }
	syntax.Walk(script, func(node syntax.Node) bool {
		stmt, _ := node.(*syntax.Stmt)
		if stmt == nil {
			return true
		}
		call, _ := stmt.Cmd.(*syntax.CallExpr)
		if call == nil || len(call.Args) == 0 {
			return true
		}
		var args, files []string
		for _, word := range call.Args {
			args = append(args, literal(word))
		}
		switch name := path.Base(args[0]); name {
		case "cd":
			if to := args[len(args)-1]; path.IsAbs(to) {
				dir = to
			} else {
				dir = path.Join(dir, to)
			}
		case "bash", "sh", "zsh":
			for i := 1; i+1 < len(args); i++ {
				if strings.HasPrefix(args[i], "-") && strings.HasSuffix(args[i], "c") {
					skills = append(skills, shellSkills(args[i+1], dir)...)
				}
			}
		case "cat", "head", "tail", "less", "more", "nl", "sed", "rg", "awk":
			// The first operand of sed, rg and awk is a script or a pattern.
			pattern := name == "sed" || name == "rg" || name == "awk"
			for _, arg := range args[1:] {
				switch {
				case (name == "sed" || name == "awk") && strings.HasPrefix(arg, "-") && (strings.HasPrefix(arg, "--in-place") || strings.HasPrefix(strings.TrimLeft(arg[1:], "nErsz"), "i")):
					return true
				case strings.HasPrefix(arg, "-"):
					pattern = pattern && !attachedScript.MatchString(arg)
				case pattern:
					pattern = false
				default:
					files = append(files, arg)
				}
			}
			for _, redirect := range stmt.Redirs {
				if redirect.Op == syntax.RdrIn {
					files = append(files, literal(redirect.Word))
				}
			}
		}
		for _, file := range files {
			if !path.IsAbs(file) {
				file = path.Join(dir, file)
			}
			if skill := path.Base(path.Dir(file)); path.Base(file) == "SKILL.md" && skill != "." && skill != "/" {
				skills = append(skills, skill)
			}
		}
		return true
	})
	return skills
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
