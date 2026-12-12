package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
)

func TestSetupRemovesTheRetiredWorkerGuardOnce(t *testing.T) {
	home := t.TempDir()
	binDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	dirs := setupDirs{claude: filepath.Join(home, "claude"), codex: filepath.Join(home, "codex"), agents: filepath.Join(home, ".agents", "skills"), pi: filepath.Join(home, "pi")}
	binary := "/opt/posse/bin/posse"
	guardCommand := hookCommand(binary, hookSpec{Event: "PreToolUse", Subcommand: "_guard"})
	user := []byte("{\n  \"hooks\": {\n    \"PreToolUse\": [\n      {\"matcher\": \"Bash\", \"hooks\": [{\"type\": \"command\", \"command\": \"echo user\"}]}\n    ]\n  }\n}\n")
	withGuard, _, _, _, _, err := installHookBytes(user, hookSpec{Event: "PreToolUse", Subcommand: "_guard"}, guardCommand, "")
	if err != nil {
		t.Fatal(err)
	}
	claudePath, codexPath := filepath.Join(dirs.claude, "settings.json"), filepath.Join(dirs.codex, "hooks.json")
	for _, path := range []string{claudePath, codexPath} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, withGuard, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	piGuard := filepath.Join(dirs.pi, "extensions", "posse-worker-guard.ts")
	piContents := []byte("spawnSync(posse, [\"_guard\"])\n")
	if err := os.MkdirAll(filepath.Dir(piGuard), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(piGuard, piContents, 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := setupManifest{Version: "old", Binary: binary, PiGuardPath: piGuard, PiGuardHash: fileHash(piContents),
		Hooks: []setupHookRecord{{Event: "PreToolUse", Path: claudePath, Command: guardCommand, Version: "old", HookMade: true, CreatedGroup: true}}}
	manifestPath := filepath.Join(home, setupManifestName)
	if err := writeSetupManifest(manifestPath, manifest); err != nil {
		t.Fatal(err)
	}
	adapter := herdr.NewFake()
	adapter.RunOut["plugin link "+filepath.Join(home, "plugin", "herdr-plugin.toml")] = []byte("{}")
	service := &Service{Herdr: adapter}
	removals := map[string]bool{}
	for _, row := range service.setupPlan(home, binary, "1", dirs, manifest, true, setupInspection{}) {
		if row["step"] == "guard_hook" || row["step"] == "pi_guard" {
			removals[fmt.Sprint(row["target"])] = row["action"] == "remove"
		}
	}
	if len(removals) != 3 || !removals[claudePath] || !removals[codexPath] || !removals[piGuard] {
		t.Fatalf("setup plan removals = %v, want the two hooks and the pi extension", removals)
	}
	changed, err := service.applySetup(context.Background(), home, manifestPath, manifest, binary, "1", dirs, setupInspection{})
	if err != nil {
		t.Fatal(err)
	}
	if !containsValue(changed, "guard_hook_removed:"+claudePath) || !containsValue(changed, "guard_hook_removed:"+codexPath) || !containsValue(changed, "pi_guard_removed") {
		t.Fatalf("setup changed = %v, want both guard hooks and the pi guard removed", changed)
	}
	for _, path := range []string{claudePath, codexPath} {
		data, err := os.ReadFile(path)
		if err != nil || bytes.Contains(data, []byte("_guard")) || !bytes.Contains(data, []byte("echo user")) || !json.Valid(data) {
			t.Fatalf("%s after setup = %s, %v; want the User hook without the guard", path, data, err)
		}
	}
	if _, err := os.Stat(piGuard); !os.IsNotExist(err) {
		t.Fatalf("setup kept the pi Worker guard: %v", err)
	}
	manifest, _, err = readSetupManifest(manifestPath)
	if err != nil || manifest.PiGuardPath != "" || slices.ContainsFunc(manifest.Hooks, func(record setupHookRecord) bool { return record.Event == "PreToolUse" }) {
		t.Fatalf("manifest after setup = %#v, %v; want no guard records", manifest, err)
	}
	changed, err = service.applySetup(context.Background(), home, manifestPath, manifest, binary, "1", dirs, setupInspection{})
	if err != nil || slices.ContainsFunc(changed, func(value any) bool { return strings.Contains(fmt.Sprint(value), "guard") }) {
		t.Fatalf("second setup changed = %v, %v; want no guard removal", changed, err)
	}
}

func containsValue(values []any, want any) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
