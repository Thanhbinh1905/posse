package app

import (
	"path/filepath"
	"strings"
)

// Profile assertions exclude the lifecycle hooks covered by the live harness E2Es.
func withoutEventArgs(args []string) []string {
	var result []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--dangerously-bypass-hook-trust" {
			continue
		}
		if i+1 < len(args) {
			value := args[i+1]
			if args[i] == "-c" && strings.HasPrefix(value, "hooks.") || args[i] == "--enable" && value == "hooks" || args[i] == "--plugin-dir" && filepath.Base(value) == "events" || args[i] == "--extension" && filepath.Base(value) == "events.ts" {
				i++
				continue
			}
		}
		result = append(result, args[i])
	}
	return result
}
