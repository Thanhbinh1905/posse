package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSandboxConfineDefaultsAndValidation(t *testing.T) {
	home := t.TempDir()
	cfg, err := Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sandbox.Confine != "auto" {
		t.Fatalf("sandbox.confine default = %q, want auto", cfg.Sandbox.Confine)
	}
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("[sandbox]\nconfine = \"strict\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(home, "")
	if err != nil || cfg.Sandbox.Confine != "strict" {
		t.Fatalf("strict sandbox.confine = %q, %v", cfg.Sandbox.Confine, err)
	}
	if err := os.WriteFile(path, []byte("[sandbox]\nconfine = \"unknown\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, ""); err == nil || !strings.Contains(err.Error(), "sandbox.confine") {
		t.Fatalf("invalid sandbox.confine error = %v", err)
	}
}

func TestProjectCannotSetSandboxConfine(t *testing.T) {
	home := t.TempDir()
	project := "shop"
	if err := os.MkdirAll(filepath.Join(home, "projects", project), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "projects", project, "config.toml")
	if err := os.WriteFile(path, []byte("[sandbox]\nconfine = \"strict\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(home, project); err == nil || !strings.Contains(err.Error(), "sandbox is valid only in the User config") {
		t.Fatalf("Project sandbox.confine error = %v", err)
	}
}
