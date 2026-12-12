package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeliveryDefaultsToGreenhouseAndAcceptsEveryMode(t *testing.T) {
	cfg, err := Load(t.TempDir(), "shop")
	if err != nil || cfg.Defaults.Delivery != "greenhouse" {
		t.Fatalf("default delivery = %q, err=%v", cfg.Defaults.Delivery, err)
	}
	for _, mode := range []string{"greenhouse", "pr", "local"} {
		if err := ValidateDelivery(mode); err != nil {
			t.Errorf("ValidateDelivery(%q): %v", mode, err)
		}
	}
}

func TestNoMistakesRefusesEveryConfigLayerWithItsReplacement(t *testing.T) {
	for _, tc := range []struct{ scope, key, replacement string }{
		{"global", "defaults.merge_mode", "pr"}, {"project", "defaults.merge_mode", "pr"}, {"alias", "merge_mode", "pr"},
		{"member", "repositories.api.merge_mode", "pr"},
	} {
		t.Run(tc.scope+"/"+tc.key, func(t *testing.T) {
			home := t.TempDir()
			path, wantKey := ConfigPath(home, "shop"), strings.Replace(tc.key, "merge_mode", "delivery", 1)
			table, name := "", tc.key
			switch {
			case strings.HasPrefix(tc.key, "defaults."):
				table, name = "[defaults]\n", strings.TrimPrefix(tc.key, "defaults.")
			case strings.HasPrefix(tc.key, "repositories.api."):
				table, name = "[repositories.api]\n", strings.TrimPrefix(tc.key, "repositories.api.")
			default:
				wantKey = "defaults.delivery"
			}
			if tc.scope == "global" {
				path = ConfigPath(home, "")
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(table+name+" = 'no-mistakes'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(home, "shop")
			var invalid *InvalidError
			var migration *MigrationError
			if !errors.As(err, &invalid) || !errors.As(err, &migration) || invalid.File != path || invalid.Key != wantKey || migration.Replacement != tc.replacement {
				t.Fatalf("no-mistakes loaded or lost its migration details: %v", err)
			}
			if want := path + ": " + wantKey + ": no-mistakes was removed; use " + tc.replacement; !strings.HasPrefix(err.Error(), want) {
				t.Fatalf("error = %q, want prefix %q", err, want)
			}
		})
	}
}
