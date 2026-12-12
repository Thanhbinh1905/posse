package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfigFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readConfigFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDeliveryReplacesOldKeysOnceWithReport(t *testing.T) {
	home := t.TempDir()
	globalPath := filepath.Join(home, "config.toml")
	global := "# posse vocabulary: 2\n# keep this comment\nreview_provider = \"greenhouse\"\n[defaults]\n  idle_after = \"3m\"\n  merge_mode = \"pr\"\n[repositories.ops]\nreview = \"none\"\n[repositories.web]\nmerge_mode = \"local\"\nreview = \"quick\"\n"
	writeConfigFile(t, globalPath, global)
	projectPath := filepath.Join(home, "projects", "shop", "config.toml")
	project := "[defaults]\nreview = \"full-pipeline\"\nmax_workers = 6\n"
	writeConfigFile(t, projectPath, project)
	shorthandPath := filepath.Join(home, "projects", "notes", "config.toml")
	writeConfigFile(t, shorthandPath, "review = \"quick\"\nmerge_mode = \"pr\"\n")

	cfg, err := Load(home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.Delivery != "greenhouse" || cfg.Repositories["web"].Delivery != "local" || cfg.Repositories["ops"].Delivery != "" {
		t.Fatalf("delivery = %q, web %q, ops %q", cfg.Defaults.Delivery, cfg.Repositories["web"].Delivery, cfg.Repositories["ops"].Delivery)
	}
	if !strings.Contains(strings.Join(cfg.Warnings, "\n"), "merge_mode, review and review_provider were replaced by delivery") {
		t.Fatalf("migrating load did not report: %q", cfg.Warnings)
	}
	migrated := readConfigFile(t, globalPath)
	for _, want := range []string{"# posse vocabulary: 3\n", "# keep this comment\n", "idle_after = \"3m\"", "delivery = \"pr\""} {
		if !strings.Contains(migrated, want) {
			t.Fatalf("global config lacks %q:\n%s", want, migrated)
		}
	}
	for _, old := range []string{"merge_mode", "review", "vocabulary: 2"} {
		if strings.Contains(migrated, old) {
			t.Fatalf("global config keeps %q:\n%s", old, migrated)
		}
	}
	if got := readConfigFile(t, projectPath); strings.Contains(got, "review") || !strings.Contains(got, "delivery = \"greenhouse\"") || !strings.Contains(got, "max_workers = 6") {
		t.Fatalf("Project config not migrated:\n%s", got)
	}
	if got := readConfigFile(t, globalPath+".v034"); got != global {
		t.Fatalf("backup = %q, want the original", got)
	}
	report := readConfigFile(t, globalPath+".delivery-migration")
	for _, want := range []string{
		`review_provider = "greenhouse" -> removed`,
		`defaults.merge_mode = "pr" -> defaults.delivery = "pr"`,
		`repositories.ops.review = "none" -> removed`,
		`repositories.web.review = "quick" -> repositories.web.delivery = "local"`,
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("report lacks %q:\n%s", want, report)
		}
	}
	if !strings.Contains(readConfigFile(t, projectPath+".delivery-migration"), `defaults.review = "full-pipeline" -> defaults.delivery = "greenhouse"`) {
		t.Fatal("Project report does not explain its new delivery")
	}

	cfg, err = Load(home, "notes")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.Delivery != "greenhouse" {
		t.Fatalf("shorthand review = quick gave delivery %q", cfg.Defaults.Delivery)
	}
	if got := readConfigFile(t, shorthandPath); strings.Contains(got, "review") || strings.Contains(got, "merge_mode") || !strings.Contains(got, "delivery = \"greenhouse\"") {
		t.Fatalf("shorthand not migrated:\n%s", got)
	}

	for _, path := range []string{globalPath, projectPath} {
		if err := os.Remove(path + ".delivery-migration"); err != nil {
			t.Fatal(err)
		}
	}
	again, err := Load(home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Warnings) != 0 || readConfigFile(t, globalPath) != migrated {
		t.Fatalf("second load migrated again or kept warning after the reports were deleted: %q", again.Warnings)
	}
}

func TestReadOnlyLoadAppliesDeliveryWithoutWriting(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "# posse vocabulary: 2\n[defaults]\nmerge_mode = \"local\"\n"
	writeConfigFile(t, path, original)
	cfg, err := LoadReadOnly(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.Delivery != "local" || readConfigFile(t, path) != original {
		t.Fatalf("read-only load: delivery %q, file %q", cfg.Defaults.Delivery, readConfigFile(t, path))
	}
	if err := ValidateAll(home); err != nil {
		t.Fatalf("an unmigrated home fails validation: %v", err)
	}
}

func TestOldDeliveryKeysAreRefusedOnWrite(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	for key, replacement := range map[string]string{
		"defaults.merge_mode":                 "defaults.delivery",
		"defaults.review":                     "defaults.delivery",
		"review_provider":                     "defaults.delivery",
		"repositories.api.merge_mode":         "repositories.api.delivery",
		"repositories.api.review":             "repositories.api.delivery",
		"repositories.api.review_provider":    "repositories.api.delivery",
		"repositories.my.api.review_provider": "repositories.my.api.delivery",
	} {
		_, err := SetFile(path, key, "pr", false)
		if err == nil || !strings.Contains(err.Error(), "was removed; use "+replacement) {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	projectPath := filepath.Join(home, "projects", "shop", "config.toml")
	for _, key := range []string{"merge_mode", "review"} {
		if _, err := SetFile(projectPath, key, "pr", true); err == nil || !strings.Contains(err.Error(), "was removed; use defaults.delivery") {
			t.Fatalf("set Project %s: %v", key, err)
		}
	}
	for _, key := range []string{"defaults.delivery", "repositories.api.delivery"} {
		if _, err := SetFile(path, key, "local", false); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}
	if _, err := SetFile(projectPath, "delivery", "pr", true); err != nil {
		t.Fatalf("set Project delivery shorthand: %v", err)
	}
	if _, err := SetFile(path, "defaults.delivery", "quick", false); err == nil || !strings.Contains(err.Error(), "must be greenhouse, pr or local") {
		t.Fatalf("invalid delivery accepted: %v", err)
	}
}
