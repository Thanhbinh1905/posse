package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStoredVocabularyMigratesOnceAndRejectsReintroducedKeys(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "# preserve this for rollback\n[remuda]\nclean = 'warm'\nkeep_idle = 7\n[defaults]\nlanding_mode = 'pr'\nauto_unsaddle = 'landed'\n[[dispatch]]\ntype = 'ship'\nuse = 'builder'\n[profiles.builder]\nkind = 'pi'\n[kinds.claude]\nnotice_delivery = 'lookout'\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pool.KeepIdle != 7 || cfg.Defaults.MergeMode != "pr" || cfg.Defaults.AutoTeardown != "merged" || cfg.Dispatch[0].Type != "change" || cfg.Kinds["claude"].NoticeDelivery != "watch" {
		t.Fatalf("migrated config: %#v", cfg)
	}
	backup, err := os.ReadFile(path + ".v014")
	if err != nil || string(backup) != original {
		t.Fatalf("rollback backup lost original bytes: %q %v", backup, err)
	}
	data, _ := os.ReadFile(path)
	for _, old := range []string{"remuda", "landing_mode", "auto_unsaddle", "lookout", "ship"} {
		if strings.Contains(string(data), old) {
			t.Errorf("persisted config retains %s", old)
		}
	}
	for old, replacement := range map[string]string{"remuda.keep_idle": "pool.keep_idle", "defaults.landing_mode": "defaults.merge_mode", "defaults.auto_unsaddle": "defaults.auto_teardown", "autonomy.land": "autonomy.merge"} {
		if _, err := SetFile(path, old, "never", false); err == nil || !strings.Contains(err.Error(), replacement) {
			t.Errorf("old key %s: %v", old, err)
		}
	}
	if err := os.WriteFile(path, append(data, []byte("\n[remuda]\nkeep_idle = 9\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, ""); err == nil || !strings.Contains(err.Error(), "use pool") {
		t.Fatalf("old key became a working alias: %v", err)
	}
}

func TestDeliveryMigrationUnifiesLegacySettingsAndReportsChanges(t *testing.T) {
	home := t.TempDir()
	globalPath := filepath.Join(home, "config.toml")
	projectPath := ConfigPath(home, "shop")
	if err := os.MkdirAll(filepath.Dir(projectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	installTestGreenhouse(t)
	if err := os.WriteFile(globalPath, []byte("[defaults]\nmerge_mode = 'pr'\nreview = 'quick'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectPath, []byte("review_provider = 'greenhouse'\n[defaults]\nmerge_mode = 'pr'\nreview = 'full-pipeline'\n[repositories.api]\nmerge_mode = 'local'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.Delivery != "greenhouse" || cfg.Repositories["api"].Delivery != "local" {
		t.Fatalf("delivery migration = defaults %q, api %q", cfg.Defaults.Delivery, cfg.Repositories["api"].Delivery)
	}
	warnings := strings.Join(cfg.Warnings, "\n")
	for _, want := range []string{globalPath, projectPath, "defaults.merge_mode", "defaults.review", "review_provider", "repositories.api.merge_mode"} {
		if !strings.Contains(warnings, want) {
			t.Errorf("migration report %q omits %q", warnings, want)
		}
	}
	if again, err := Load(home, "shop"); err != nil || len(again.Warnings) != 0 {
		t.Fatalf("migration repeated on second load: warnings=%v err=%v", again.Warnings, err)
	}
	for _, key := range []string{"defaults.merge_mode", "defaults.review", "review_provider", "repositories.api.merge_mode", "repositories.api.review_provider"} {
		if _, err := SetFile(projectPath, key, "pr", true); err != nil {
			t.Errorf("legacy key write %s was not mapped: %v", key, err)
		}
	}
	for _, path := range []string{globalPath, projectPath} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "merge_mode") || strings.Contains(string(data), "review_provider") || strings.Contains(string(data), "review =") {
			t.Errorf("legacy key remains in %s: %s", path, data)
		}
	}
}

func TestDeliveryMigrationRejectsNoMistakesReviewWithLegacyLocalMergeMode(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "[defaults]\nmerge_mode = 'local'\nreview = 'no-mistakes'\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(home, "")
	if err == nil || !strings.Contains(err.Error(), "defaults.delivery") || !strings.Contains(err.Error(), "no-mistakes was removed; use pr") {
		t.Fatalf("Load error = %v, want a refusal requiring explicit repair of defaults.delivery to pr", err)
	}
	persisted, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(persisted) != original {
		t.Fatalf("refused legacy config was rewritten:\n%s", persisted)
	}
}

func TestDeliveryMigrationPreservesExplicitLocalOverReviewNone(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("[defaults]\nmerge_mode = 'local'\nreview = 'none'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.Delivery != "local" {
		t.Fatalf("delivery = %q, want explicit local", cfg.Defaults.Delivery)
	}
}

func TestDeliveryMigrationRejectsMalformedLegacyValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		key  string
	}{
		{name: "merge mode type", text: "[defaults]\nmerge_mode = 7\n", key: "defaults.merge_mode"},
		{name: "merge mode value", text: "[defaults]\nmerge_mode = 'remote'\n", key: "defaults.merge_mode"},
		{name: "review type", text: "[defaults]\nreview = 7\n", key: "defaults.review"},
		{name: "review value", text: "[defaults]\nreview = 'thorough'\n", key: "defaults.review"},
		{name: "provider type", text: "[defaults]\nreview_provider = 7\n", key: "defaults.review_provider"},
		{name: "provider value", text: "[defaults]\nreview_provider = 'unknown'\n", key: "defaults.review_provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			if err := os.WriteFile(path, []byte(tc.text), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(home, "")
			if err == nil || !strings.Contains(err.Error(), tc.key) {
				t.Fatalf("Load error = %v, want invalid legacy key %s", err, tc.key)
			}
			persisted, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if string(persisted) != tc.text {
				t.Fatalf("invalid legacy config was rewritten:\n%s", persisted)
			}
		})
	}
}

func TestDeliveryMigrationDropsQuickReviewGateWhenGreenhouseIsUnavailable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", filepath.Join(home, "user"))
	t.Setenv("PATH", filepath.Join(home, "bin"))
	path := ConfigPath(home, "shop")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(vocabularyMarkerV2+"[defaults]\nreview = 'quick'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "shop")
	if err != nil {
		t.Fatalf("legacy config blocked startup: %v", err)
	}
	if cfg.Defaults.Delivery != "pr" {
		t.Fatalf("delivery = %q, want pr when Greenhouse is unavailable", cfg.Defaults.Delivery)
	}
	report := strings.Join(cfg.Warnings, "\n")
	for _, want := range []string{"review gate was dropped", "Greenhouse is unavailable", "go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest"} {
		if !strings.Contains(report, want) {
			t.Errorf("migration report %q omits %q", report, want)
		}
	}
}

func TestDeliveryMigrationMapsQuickReviewToGreenhouseWhenAvailable(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "greenhouse"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", filepath.Join(home, "user"))
	t.Setenv("PATH", bin)
	path := ConfigPath(home, "shop")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(vocabularyMarkerV2+"[defaults]\nreview = 'quick'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "shop")
	if err != nil || cfg.Defaults.Delivery != "greenhouse" {
		t.Fatalf("quick review migration = %q, err=%v", cfg.Defaults.Delivery, err)
	}
}

func TestDeliveryMigrationPreservesExplicitGreenhouseWhenUnavailable(t *testing.T) {
	for _, setting := range []string{"merge_mode = 'greenhouse'"} {
		t.Run(setting, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", filepath.Join(home, "user"))
			t.Setenv("PATH", filepath.Join(home, "bin"))
			path := ConfigPath(home, "shop")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(vocabularyMarkerV2+setting+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(home, "shop")
			if err != nil || cfg.Defaults.Delivery != "greenhouse" {
				t.Fatalf("explicit Greenhouse selection was lost: delivery=%q err=%v", cfg.Defaults.Delivery, err)
			}
			if report := strings.Join(cfg.Warnings, "\n"); !strings.Contains(report, "Greenhouse is unavailable") || !strings.Contains(report, "explicit selection remains greenhouse") {
				t.Fatalf("missing Greenhouse dependency was not reported: %s", report)
			}
		})
	}
}

func TestRepairingLegacyReviewPreservesOriginalVocabularyBackup(t *testing.T) {
	installTestGreenhouse(t)
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "[defaults]\nreview = 'on_risk'\nlanding_mode = 'pr'\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "")
	if err != nil || cfg.Defaults.Delivery != "greenhouse" {
		t.Fatalf("load migrated config: delivery=%q err=%v", cfg.Defaults.Delivery, err)
	}
	backup, err := os.ReadFile(path + ".v014")
	if err != nil || string(backup) != original {
		t.Fatalf("migration backup = %q err=%v; want original %q", backup, err, original)
	}
}

func installTestGreenhouse(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "greenhouse"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestVocabularyMigrationPreservesCommentsAndLayout(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "# User comment\n[remuda] # Pool settings\nkeep_idle   = 7 # Keep four extra Sandboxes\n\n[defaults]\nlanding_mode = 'pr' # Selected merge mode\nauto_unsaddle = 'landed'\n"
	want := "# posse vocabulary: 3\n# User comment\n[pool] # Pool settings\nkeep_idle   = 7 # Keep four extra Sandboxes\n\n[defaults]\ndelivery = \"pr\" # Selected merge mode\nauto_teardown = 'merged'\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("migrated config = %q, err %v; want %q", data, err, want)
	}
}

func TestValidateAllChecksProjectConfigWithoutWriting(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "projects", "shop", "config.toml")
	original := "[defaults]\nreview = 'on_risk'\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAll(home); err != nil {
		t.Fatalf("ValidateAll rejected a safely migratable Project config: %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != original {
		t.Fatalf("read-only validation changed config: %q err=%v", data, err)
	}
	for _, suffix := range []string{".v014", ".vocabulary", ".vocabulary-lock"} {
		if _, err := os.Stat(path + suffix); !os.IsNotExist(err) {
			t.Fatalf("read-only validation created %s: %v", suffix, err)
		}
	}
}

func TestVocabularyMigrationPreservesInlineDispatchComments(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "# Keep ship in this comment\ndispatch = [\n  { type = 'ship', use = 'builder' }, # legacy rule\n]\n"
	want := "# posse vocabulary: 3\n# Keep ship in this comment\ndispatch = [\n  { type = 'change', use = 'builder' }, # legacy rule\n]\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, ""); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != want {
		t.Fatalf("migrated config = %q, err %v; want %q", data, err, want)
	}
}

func TestVocabularyUpgradeRejectsConflictingKeysWithoutWriting(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "[defaults]\nlanding_mode = 'pr'\nmerge_mode = 'local'\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, ""); err == nil || !strings.Contains(err.Error(), "both defaults.landing_mode") {
		t.Fatalf("conflict: %v", err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != original {
		t.Fatal("failed migration changed config")
	}
}
