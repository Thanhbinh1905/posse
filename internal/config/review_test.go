package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeliveryDefaultsAndMemberOverrides(t *testing.T) {
	home := t.TempDir()
	cfg, err := Load(home, "shop")
	if err != nil || cfg.Defaults.Delivery != "pr" || cfg.MemberReview("api") != "none" || cfg.EffectiveReviewProvider("api") != "builtin" {
		t.Fatalf("defaults: %#v %v", cfg.Defaults, err)
	}
	path := ConfigPath(home, "shop")
	if _, err := SetFile(path, "defaults.delivery", "pr", true); err != nil {
		t.Fatal(err)
	}
	if _, err := SetFile(path, "repositories.api.delivery", "local", true); err != nil {
		t.Fatal(err)
	}
	if _, err := SetFile(path, "repositories.worker.delivery", "greenhouse", true); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(home, "shop")
	if err != nil || cfg.Repositories["api"].Delivery != "local" || cfg.MemberReview("api") != "none" || cfg.MemberReview("worker") != "full-pipeline" || cfg.EffectiveReviewProvider("worker") != "greenhouse" {
		t.Fatalf("overrides: %#v %v", cfg, err)
	}
	for _, setting := range [][2]string{{"defaults.merge_mode", "local"}, {"defaults.review", "none"}, {"repositories.api.review_provider", "builtin"}} {
		if _, err := SetFile(path, setting[0], setting[1], true); err != nil {
			t.Errorf("legacy key %s was not mapped to delivery: %v", setting[0], err)
		}
	}
	cfg, err = Load(home, "shop")
	if err != nil || cfg.Defaults.Delivery != "pr" || cfg.Repositories["api"].Delivery != "pr" {
		t.Fatalf("legacy writes did not map to delivery: %#v %v", cfg, err)
	}
}

func TestLegacyReviewProviderWritesPreserveGreenhouseSelection(t *testing.T) {
	for _, tc := range []struct {
		key, value, want string
	}{
		{"review_provider", "greenhouse", "greenhouse"},
		{"review_provider", "builtin", "pr"},
		{"repositories.api.review_provider", "greenhouse", "greenhouse"},
		{"repositories.api.review_provider", "builtin", "pr"},
	} {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			home := t.TempDir()
			path := ConfigPath(home, "shop")
			if _, err := SetFile(path, tc.key, tc.value, true); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(home, "shop")
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.Defaults.Delivery
			if strings.HasPrefix(tc.key, "repositories.") {
				got = cfg.Repositories["api"].Delivery
			}
			if got != tc.want {
				t.Fatalf("legacy write produced delivery %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCandidateFileConfigSupportsProjectAndWorkspaceMemberLists(t *testing.T) {
	home := t.TempDir()
	path := ConfigPath(home, "shop")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	contents := "[pipeline]\ncandidate_files = [\"config/local.yaml\"]\n\n[repositories.api]\ncandidate_files = [\"app.yaml\"]\n"
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "shop")
	if err != nil || len(cfg.Pipeline.CandidateFiles) != 1 || cfg.Pipeline.CandidateFiles[0] != "config/local.yaml" || len(cfg.Repositories["api"].CandidateFiles) != 1 || cfg.Repositories["api"].CandidateFiles[0] != "app.yaml" {
		t.Fatalf("candidate file config = %#v, err=%v", cfg, err)
	}
}

func TestDeliveryDefaultsToPRAndAcceptsEveryDeliveryMode(t *testing.T) {
	cfg, err := Load(t.TempDir(), "shop")
	if err != nil || cfg.Defaults.Delivery != "pr" {
		t.Fatalf("default delivery = %q, err=%v", cfg.Defaults.Delivery, err)
	}
	for _, mode := range []string{"greenhouse", "pr", "local"} {
		if err := ValidateMergeMode(mode); err != nil {
			t.Errorf("ValidateMergeMode(%q): %v", mode, err)
		}
	}
}

func TestDeliveryCanBeSelectedWithoutChangingAnotherHome(t *testing.T) {
	home := t.TempDir()
	if _, err := SetFile(ConfigPath(home, "shop"), "defaults.delivery", "pr", true); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(home, "shop")
	if err != nil || cfg.Defaults.Delivery != "pr" || cfg.Defaults.Review != "none" {
		t.Fatalf("PR delivery selection = %#v, err=%v", cfg.Defaults, err)
	}
	global, err := Load(t.TempDir(), "")
	if err != nil || global.Defaults.Delivery != "pr" {
		t.Fatalf("delivery changed the default: %q, err=%v", global.Defaults.Delivery, err)
	}
}

func TestLocalWorkflowExecutionNeedsExplicitUserConfig(t *testing.T) {
	home := t.TempDir()
	cfg, err := Load(home, "shop")
	if err != nil || cfg.FullPipeline.RunWorkflows {
		t.Fatalf("workflow execution must default off: %#v err=%v", cfg.FullPipeline, err)
	}
	if !IsUserOnly("full_pipeline.run_workflows") {
		t.Fatal("local workflow execution permission is not User-only")
	}
	if _, err := SetFile(ConfigPath(home, "shop"), "full_pipeline.run_workflows", "true", true); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(home, "shop")
	if err != nil || !cfg.FullPipeline.RunWorkflows {
		t.Fatalf("Project User config did not enable workflow execution: %#v err=%v", cfg.FullPipeline, err)
	}
}

func TestProjectDeliveryCanBeRepaired(t *testing.T) {
	for _, action := range []string{"set", "unset"} {
		t.Run(action, func(t *testing.T) {
			home := t.TempDir()
			path := ConfigPath(home, "shop")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("delivery = 'unsafe'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			var err error
			if action == "set" {
				_, err = SetFile(path, "defaults.delivery", "pr", true)
			} else {
				err = UnsetFile(path, "defaults.delivery", true)
			}
			if err != nil {
				t.Fatalf("repair Project delivery with %s: %v", action, err)
			}
			if _, err := Load(home, "shop"); err != nil {
				t.Fatalf("Project delivery still invalid after %s: %v", action, err)
			}
		})
	}
}

func TestLegacyReviewPoliciesMigrateWithoutBlockingStartup(t *testing.T) {
	for _, value := range []string{"always", "on_risk", "never"} {
		t.Run(value, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", filepath.Join(home, "missing-home"))
			t.Setenv("PATH", t.TempDir())
			path := ConfigPath(home, "")
			if err := os.WriteFile(path, []byte("[defaults]\nreview='"+value+"'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(home, "")
			if err != nil || cfg.Defaults.Delivery != "pr" {
				t.Fatalf("legacy review policy blocked startup or failed safe fallback: %#v %v", cfg.Defaults, err)
			}
			if len(cfg.Warnings) == 0 {
				t.Fatal("legacy review migration was not reported")
			}
		})
	}
}

func TestNoMistakesDeliveryRequiresExplicitMigration(t *testing.T) {
	for _, tc := range []struct{ scope, key, replacement string }{
		{"global", "defaults.delivery", "pr"},
		{"project", "defaults.delivery", "pr"},
		{"member", "repositories.api.delivery", "pr"},
	} {
		t.Run(tc.scope+"/"+tc.key, func(t *testing.T) {
			home := t.TempDir()
			path, wantKey := ConfigPath(home, "shop"), tc.key
			table, name := "", tc.key
			switch {
			case strings.HasPrefix(tc.key, "defaults."):
				table, name = "[defaults]\n", strings.TrimPrefix(tc.key, "defaults.")
			case strings.HasPrefix(tc.key, "repositories.api."):
				table, name = "[repositories.api]\n", strings.TrimPrefix(tc.key, "repositories.api.")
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
