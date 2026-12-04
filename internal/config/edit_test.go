package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSetDeliveryRepairRemovesLegacyAssignments(t *testing.T) {
	for _, tc := range []struct {
		name, legacyKey, original, want string
	}{
		{name: "root review", legacyKey: "defaults.delivery", original: "review = 'no-mistakes'\n", want: "defaults"},
		{name: "defaults merge mode and review", legacyKey: "defaults.delivery", original: "[defaults]\nmerge_mode = 'local'\nreview = 'no-mistakes'\n", want: "defaults"},
		{name: "repository merge mode and review", legacyKey: "repositories.api.delivery", original: "[repositories.api]\nmerge_mode = 'local'\nreview = 'no-mistakes'\n", want: "repository"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := ConfigPath(home, "shop")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(tc.original), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(home, "shop"); err == nil || !strings.Contains(err.Error(), "no-mistakes was removed") {
				t.Fatalf("legacy config did not require repair: %v", err)
			}
			if _, err := SetFile(path, tc.legacyKey, "pr", true); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(home, "shop")
			if err != nil {
				t.Fatalf("repaired config did not load: %v", err)
			}
			if tc.want == "defaults" && cfg.Defaults.Delivery != "pr" || tc.want == "repository" && cfg.Repositories["api"].Delivery != "pr" {
				t.Fatalf("repaired config has wrong delivery: defaults=%q api=%q", cfg.Defaults.Delivery, cfg.Repositories["api"].Delivery)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "merge_mode") || strings.Contains(string(data), "review =") {
				t.Fatalf("repair retained legacy assignments: %s", data)
			}
		})
	}
}

func TestSetFilePreservesUntouchedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# user header\n[defaults]\n# workers comment\nmax_workers = 4 # keep inline comment\nstall_after = \"20m\" # keep this exact\n\n[identity.lead]\nname = \"Guide\"\n"
	if err := os.WriteFile(path, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := SetFile(path, "defaults.max_workers", "8", false); err != nil {
		t.Fatal(err)
	}
	want := "# user header\n[defaults]\n# workers comment\nmax_workers = 8 # keep inline comment\nstall_after = \"20m\" # keep this exact\n\n[identity.lead]\nname = \"Guide\"\n"
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("file bytes changed beyond the selected value:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("file mode = %o, want 640", info.Mode().Perm())
	}
}

func TestSetAndUnsetDynamicSchemaKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("# retained\n[lead]\nkind = \"claude\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SetFile(path, "lead.profiles.claude", `"reviewer"`, false); err != nil {
		t.Fatal(err)
	}
	if _, err := SetFile(path, "kinds.custom.resume_args", ` ["resume", "{session}"] `, false); err != nil {
		t.Fatal(err)
	}
	values, _, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lead := values["lead"].(map[string]any)
	if profiles := lead["profiles"].(map[string]any); profiles["claude"] != "reviewer" {
		t.Fatalf("Lead profile mapping = %#v", profiles)
	}
	kinds := values["kinds"].(map[string]any)
	args := kinds["custom"].(map[string]any)["resume_args"]
	if !reflect.DeepEqual(args, []any{"resume", "{session}"}) {
		t.Fatalf("resume args = %#v", args)
	}
	if err := UnsetFile(path, "lead.profiles.claude", false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# retained\n[lead]\nkind = \"claude\"\n[lead.profiles]\n[kinds.custom]\nresume_args = [\"resume\", \"{session}\"]\n" {
		t.Fatalf("unset changed unrelated content:\n%s", got)
	}
}

func TestSetFileRejectsTOMLTableInjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "[defaults]\nmax_workers = 4\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := "8\n[pool]\nsetup = \"enabled\""
	if _, err := SetFile(path, "defaults.max_workers", payload, false); err == nil {
		t.Fatal("SetFile accepted an extra TOML table in the value")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("rejected value changed the config file:\n%s", got)
	}
}

func TestSetDispatchArrayTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# retain\n[defaults]\nmax_workers = 4\n\n[[dispatch]]\ntype = \"research\"\nuse = \"old\"\n\n[identity.lead]\nname = \"Guide\"\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SetFile(path, "dispatch", `[{type = "change", use = "new"}]`, true); err != nil {
		t.Fatal(err)
	}
	values, _, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dispatch, ok := values["dispatch"].([]map[string]any)
	if !ok {
		if raw, arrayOK := values["dispatch"].([]any); arrayOK {
			for _, item := range raw {
				if table, tableOK := item.(map[string]any); tableOK {
					dispatch = append(dispatch, table)
				}
			}
		}
	}
	if len(dispatch) != 1 || dispatch[0]["type"] != "change" || dispatch[0]["use"] != "new" {
		t.Fatalf("dispatch = %#v", dispatch)
	}
	if err := UnsetFile(path, "dispatch", true); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# retain\n[defaults]\nmax_workers = 4\n\n[identity.lead]\nname = \"Guide\"\n\n" {
		t.Fatalf("dispatch unset changed unrelated sections:\n%s", got)
	}
}

func TestSetDispatchRejectsFieldsItCannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, literal := range []string{`[{when = {type = "change"}, use = "deep"}]`, `[{type = "change", use = "deep", model = "x"}]`} {
		if _, err := SetFile(path, "dispatch", literal, false); err == nil {
			t.Errorf("SetFile accepted dispatch rule %s", literal)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected dispatch rules wrote the config file: %v", err)
	}
}

func TestSchemaDrivesUserOnlyAndNewKeys(t *testing.T) {
	for _, key := range []string{"review_loop.enabled", "review_loop.max_rounds", "review_loop.block_at", "review_loop.auto_start", "review_loop.docs", "review_loop.guidance", "review_loop.profile", "ci_loop.max_fix_rounds", "ci_loop.rerun_cancelled", "pool.setup", "kinds.claude.lead_auto_approve", "autonomy.review", "autonomy.merge", "autonomy.yolo"} {
		if !IsUserOnly(key) {
			t.Errorf("%s is not User-only", key)
		}
	}
	for _, key := range []string{"lead.kind", "lead.profiles.claude", "defaults.idle_after", "kinds.codex.resume_args", "kinds.pi.interrupt_keys"} {
		if _, ok := Lookup(key); !ok {
			t.Errorf("schema does not recognize %s", key)
		}
	}
	if err := ValidateSetting("defaults.idle_after", "0s", false); err == nil {
		t.Fatal("accepted a nonpositive idle duration")
	}
	if err := ValidateSetting("review_loop.max_rounds", int64(4), false); err == nil {
		t.Fatal("accepted review_loop.max_rounds=4")
	}
	for _, key := range []string{"gate", "defaults.gate", "gate_loop.max_fix_rounds", "repositories.backend.gate"} {
		if !IsRemovedGateKey(key) {
			t.Errorf("%s is not identified as removed", key)
		}
	}
	for _, key := range []string{"ci_loop.max_fix_rounds", "ci_loop.rerun_cancelled"} {
		if err := ValidateSetting(key, int64(-1), false); err == nil {
			t.Errorf("accepted negative %s", key)
		}
	}
	if !IsUserOnly("ci_loop.flake_window") || ValidateSetting("ci_loop.flake_window", "0", false) != nil || ValidateSetting("ci_loop.flake_window", "-1h", false) == nil {
		t.Error("ci_loop.flake_window must be User-only, accept 0 to disable and refuse a negative window")
	}
}
