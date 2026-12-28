package harness

import (
	"cmp"
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

//go:embed pi.ts
var piExtension string

//go:embed opencode.js
var openCodePlugin string

func Install(root, binary, source string, args []string, leadWakes ...bool) ([]string, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	switch source {
	case "pi":
		path := filepath.Join(root, "events.ts")
		if err := os.WriteFile(path, []byte(strings.ReplaceAll(piExtension, "POSSE_BINARY", strconv.Quote(binary))), 0600); err != nil {
			return nil, err
		}
		return append(args, "--extension", path), nil
	case "opencode":
		return args, os.WriteFile(filepath.Join(root, "events.js"), []byte(strings.ReplaceAll(openCodePlugin, "POSSE_BINARY", strconv.Quote(binary))), 0600)
	case "claude", "codex":
		hooks := map[string]any{}
		names := []string{"SessionStart", "UserPromptSubmit", "Stop", "SessionEnd", "PostToolUse"}
		if source == "claude" {
			names = append(names, "Notification", "StopFailure")
		} else {
			names = append(names, "PermissionRequest")
		}
		quotedBinary := "'" + strings.ReplaceAll(binary, "'", "'\\''") + "'"
		for _, name := range names {
			command := quotedBinary + " _event " + source + " " + name
			hook := map[string]any{"type": "command", "command": command, "timeout": 2}
			if name == "SessionStart" && source == "claude" && slices.Contains(leadWakes, true) {
				// Release the previous session's claims before starting the waiter.
				hook = claudeWakeHook(command + " && exec " + quotedBinary + " inbox --hook")
			}
			hooks[name] = []any{map[string]any{"hooks": []any{hook}}}
			if source == "codex" {
				// JSON strings are TOML strings; encode the array as a TOML inline table.
				args = append(args, "-c", "hooks."+name+"=[{hooks=[{type=\"command\",command="+strconv.Quote(command)+",timeout=2}]}]")
			}
		}
		if source == "codex" {
			return append(args, "--enable", "hooks", "--dangerously-bypass-hook-trust"), nil
		}
		if slices.Contains(leadWakes, true) {
			wake := claudeWakeHook("exec " + quotedBinary + " inbox --hook")
			for _, name := range []string{"Stop", "StopFailure"} {
				hooks[name] = append(hooks[name].([]any), map[string]any{"hooks": []any{wake}})
			}
		}
		data, _ := json.Marshal(map[string]any{"hooks": hooks})
		for file, content := range map[string][]byte{".claude-plugin/plugin.json": []byte(`{"name":"posse-events","version":"1.0.0"}`), "hooks/hooks.json": data} {
			file = filepath.Join(root, file)
			if err := cmp.Or(os.MkdirAll(filepath.Dir(file), 0700), os.WriteFile(file, content, 0600)); err != nil {
				return nil, err
			}
		}
		return append(args, "--plugin-dir", root), nil
	}
	return args, nil
}

func claudeWakeHook(command string) map[string]any {
	// Claude's hook timer overflows above 2147483 seconds.
	return map[string]any{"type": "command", "command": command, "asyncRewake": true, "rewakeMessage": "[posse] Notices:", "rewakeSummary": "Posse Notices", "timeout": 2000000}
}
