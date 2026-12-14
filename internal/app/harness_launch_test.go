package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func recordNativeEvent(t *testing.T, db *store.DB, pane, kind string) {
	t.Helper()
	name := map[string]string{"approval_wait": "PermissionRequest", "turn_end": "Stop"}[kind]
	if err := db.RecordHarnessEvent(context.Background(), "claude", name, kind, "", "", "", pane, `{}`); err != nil {
		t.Fatal(err)
	}
}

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
