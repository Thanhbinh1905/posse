package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	setupassets "github.com/thanhbinh1905/posse/internal/setup"
)

func TestSkillsResolveBundledNamesAndSkillDirectories(t *testing.T) {
	home := t.TempDir()
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	writeConfig(t, filepath.Join(userHome, "my-skills", "go-style", "SKILL.md"), "---\nname: go-style\ndescription: Go style.\n---\n")
	absolute := filepath.Join(userHome, "other")
	writeConfig(t, filepath.Join(absolute, "SKILL.md"), "---\ndescription: Named by its directory.\n---\n")
	writeConfig(t, filepath.Join(home, "config.toml"), `[skills]
lead = ["posse-spec"]
change = ["posse-unslop", "~/my-skills/go-style", "`+absolute+`", "posse-unslop"]
`)
	cfg, err := Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	change, err := cfg.RoleSkills("change")
	if err != nil {
		t.Fatal(err)
	}
	want := []SkillSource{{Name: "posse-unslop"}, {Name: "go-style", Path: filepath.Join(userHome, "my-skills", "go-style")}, {Name: "other", Path: absolute}}
	if !reflect.DeepEqual(change, want) {
		t.Fatalf("change skills = %#v, want %#v", change, want)
	}
	if review, err := cfg.RoleSkills("review"); err != nil || len(review) != 0 {
		t.Fatalf("review skills without a list = %#v, %v", review, err)
	}
}

func TestSkillsProjectListReplacesGlobalListForThatRole(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, filepath.Join(home, "config.toml"), "[skills]\nlead = [\"posse-spec\"]\nchange = [\"posse-unslop\", \"posse-deslop\"]\n")
	writeConfig(t, filepath.Join(home, "projects", "shop", "config.toml"), "[skills]\nchange = [\"posse-unslop\"]\n")
	cfg, err := Load(home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Skills.Change, []string{"posse-unslop"}) || !reflect.DeepEqual(cfg.Skills.Lead, []string{"posse-spec"}) {
		t.Fatalf("merged skills = %#v", cfg.Skills)
	}
}

func TestSkillsBadEntryIsSkippedWithAWarningNamingIt(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	if err := os.MkdirAll(filepath.Join(userHome, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, filepath.Join(userHome, "clash", "SKILL.md"), "---\nname: posse-unslop\ndescription: Shadows a bundled skill.\n---\n")
	for _, test := range []struct {
		name, list, key, entry string
	}{
		{name: "unknown bundled name", list: `change = ["posse-nope"]`, key: "skills.change", entry: "posse-nope"},
		{name: "relative path", list: `review = ["my-skills/go-style"]`, key: "skills.review", entry: "my-skills/go-style"},
		{name: "missing directory", list: `lead = ["~/missing"]`, key: "skills.lead", entry: "~/missing"},
		{name: "directory without SKILL.md", list: `research = ["~/empty"]`, key: "skills.research", entry: "~/empty"},
		{name: "path shadowing a bundled skill", list: `change = ["~/clash"]`, key: "skills.change", entry: "~/clash"},
	} {
		t.Run(test.name, func(t *testing.T) {
			home := t.TempDir()
			writeConfig(t, filepath.Join(home, "config.toml"), "[skills]\n"+test.list+"\n")
			cfg, err := Load(home, "")
			if warned := strings.Join(cfg.Warnings, " "); err != nil || !strings.Contains(warned, test.key) || !strings.Contains(warned, test.entry) {
				t.Fatalf("Load = %v, warnings %q, want one naming %s and %q", err, warned, test.key, test.entry)
			}
		})
	}
	for key, line := range map[string]string{"skills.worker": `worker = ["posse-unslop"]`, "skills.change": `change = "posse-unslop"`} {
		home := t.TempDir()
		writeConfig(t, filepath.Join(home, "config.toml"), "[skills]\n"+line+"\n")
		if _, err := Load(home, ""); err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("%s error = %v", line, err)
		}
	}
}

func TestSkillsBadEntryWarningNamesTheFileThatHoldsTheKey(t *testing.T) {
	home := t.TempDir()
	globalPath := filepath.Join(home, "config.toml")
	projectPath := filepath.Join(home, "projects", "shop", "config.toml")
	writeConfig(t, globalPath, "[skills]\nchange = [\"posse-nope\"]\n")
	if err := os.MkdirAll(filepath.Dir(projectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(home, "shop"); err != nil || !strings.Contains(strings.Join(cfg.Warnings, " "), globalPath+": skills.change") {
		t.Fatalf("global key warnings = %q, %v, want file %s", cfg.Warnings, err, globalPath)
	}
	writeConfig(t, globalPath, "[skills]\nchange = [\"posse-unslop\"]\n")
	writeConfig(t, projectPath, "[skills]\nreview = [\"posse-nope\"]\n")
	if cfg, err := Load(home, "shop"); err != nil || !strings.Contains(strings.Join(cfg.Warnings, " "), projectPath+": skills.review") {
		t.Fatalf("project key warnings = %q, %v, want file %s", cfg.Warnings, err, projectPath)
	}
}

func TestWriteRecommendedSkillsAppendsTheBlockOnce(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	original := "# keep this comment\nmax_workers = 3\n"
	writeConfig(t, path, original)
	written, err := WriteRecommendedSkills(path)
	if err != nil || !written {
		t.Fatalf("WriteRecommendedSkills = %v, %v", written, err)
	}
	contents, err := os.ReadFile(path)
	if err != nil || !strings.HasPrefix(string(contents), original) {
		t.Fatalf("config lost its contents: %s err=%v", contents, err)
	}
	cfg, err := Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	recommended := setupassets.RecommendedSkills()
	for _, role := range SkillRoles {
		if !reflect.DeepEqual(cfg.Skills.Role(role), recommended[role]) {
			t.Fatalf("skills.%s = %v, want %v", role, cfg.Skills.Role(role), recommended[role])
		}
	}
	writeConfig(t, path, "[skills]\nchange = []\n")
	if written, err := WriteRecommendedSkills(path); err != nil || written {
		t.Fatalf("WriteRecommendedSkills over an existing [skills] block = %v, %v", written, err)
	}
}
