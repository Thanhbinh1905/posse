package harness

import (
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed pi.ts
var piExtension string

//go:embed opencode.js
var openCodePlugin string

func Install(root, binary, source string, args []string) ([]string, error) {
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
		for _, name := range names {
			command := "'" + strings.ReplaceAll(binary, "'", "'\\''") + "' _event " + source + " " + name
			hooks[name] = []any{map[string]any{"hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 2}}}}
			if source == "codex" {
				// JSON strings are TOML strings; encode the array as a TOML inline table.
				args = append(args, "-c", "hooks."+name+"=[{hooks=[{type=\"command\",command="+strconv.Quote(command)+",timeout=2}]}]")
			}
		}
		if source == "codex" {
			return append(args, "--enable", "hooks", "--dangerously-bypass-hook-trust"), nil
		}
		data, _ := json.Marshal(map[string]any{"hooks": hooks})
		if err := os.MkdirAll(filepath.Join(root, "hooks"), 0700); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Join(root, ".claude-plugin"), 0700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(root, ".claude-plugin", "plugin.json"), []byte(`{"name":"posse-events","version":"1.0.0"}`), 0600); err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(root, "hooks", "hooks.json"), data, 0600); err != nil {
			return nil, err
		}
		return append(args, "--plugin-dir", root), nil
	}
	return args, nil
}
