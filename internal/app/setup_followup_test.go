package app

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestFreshSetupLeavesLeadAndProfilesImplicit(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		kinds    []string
		leadKind string
	}{
		{name: "explicit claude with several available", kinds: []string{"claude", "codex"}, leadKind: "claude"},
		{name: "codex only", kinds: []string{"codex"}, leadKind: "codex"},
		{name: "pi only", kinds: []string{"pi"}, leadKind: "pi"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			root := t.TempDir()
			setupFollowupAgentPath(t, testCase.kinds...)
			repo := filepath.Join(root, "repo")
			initRepo(t, repo)
			home := filepath.Join(root, "posse-home")
			userHome := filepath.Join(root, "user-home")
			t.Setenv("HOME", userHome)
			t.Setenv("POSSE_HOME", home)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(userHome, ".claude"))
			t.Setenv("CODEX_HOME", filepath.Join(userHome, ".codex"))

			adapter := herdr.NewFake()
			adapter.RunOut["plugin list --json"] = []byte(`{"id":"cli:plugin","result":{"type":"plugin_list","plugins":[]}}`)
			adapter.RunOut["plugin link "+filepath.Join(home, "plugin", "herdr-plugin.toml")] = []byte("{}")
			adapter.RunOut["integration status"] = []byte("claude: not installed\ncodex: not installed\n")
			adapter.RunOut["integration install claude"] = []byte("installed")
			adapter.RunOut["integration install codex"] = []byte("installed")
			service := testService(home, adapter)
			setupOutput := &bytes.Buffer{}
			cli := service.CLI()
			cli.Out, cli.ErrOut = setupOutput, setupOutput
			if code := cli.Run([]string{"update", "--integrations", "--binary", "/usr/bin/true"}); code != 0 {
				t.Fatalf("fresh setup exit=%d output=%s", code, setupOutput)
			}

			cfg, err := config.Load(home, "")
			if err != nil {
				t.Fatalf("load generated config: %v", err)
			}
			if cfg.Lead.Kind != "" || cfg.DispatchDefault.Use != "" || len(cfg.Profiles) != 0 || len(cfg.Dispatch) != 0 {
				t.Fatalf("setup persisted detected selections: %#v", cfg)
			}
			if !cfg.LeadLanguageDefault {
				t.Fatal("setup persisted a language preference")
			}
			adapter.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1"}}}

			cli = service.CLI()
			projectOutput := &bytes.Buffer{}
			cli.Out, cli.ErrOut = projectOutput, projectOutput
			t.Chdir(repo)
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", "w1:p1")
			t.Setenv("HERDR_WORKSPACE_ID", "w1")
			if code := cli.Run([]string{"up", "--name", "fresh", "--yes", "--" + testCase.leadKind}); code != 0 {
				t.Fatalf("start explicit Lead: %s", projectOutput)
			}
		})
	}
}

func TestStartAndDispatchExplainMissingDefaultWithUnmatchedConfiguredRules(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse-home")
	service := testService(home, nil)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateProject(context.Background(), "missing-default", repo, "main"); err != nil {
		t.Fatal(err)
	}
	t.Chdir(repo)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[profiles.review]\nharness='claude'\n[[dispatch_rules]]\ntype='review'\nuse='review'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	briefPath := filepath.Join(root, "change-brief.md")
	brief := "---\ntype: change\ntitle: Missing default\ndone_when: report setup guidance\n---\nThis should not start without a Profile.\n"
	if err := os.WriteFile(briefPath, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, command := range []string{"start"} {
		t.Run(command, func(t *testing.T) {
			output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
			cli := service.CLI()
			cli.Out, cli.ErrOut = output, errorsOut
			args := []string{command, "--brief", briefPath}
			if command == "start" {
				args = []string{command, "--brief", briefPath, "--name", "missing-default"}
			}
			if code := cli.Run(args); code != 1 {
				t.Fatalf("%s exit=%d output=%s stderr=%s", command, code, output, errorsOut)
			}
			for _, want := range []string{"config_invalid", "posse config set dispatch.default <profile>", "/posse-setup"} {
				if !strings.Contains(output.String(), want) {
					t.Errorf("%s output omitted %q: %s", command, want, output)
				}
			}
		})
	}
}

func setupFollowupAgentPath(t *testing.T, kinds ...string) string {
	t.Helper()
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("find git for isolated test PATH: %v", err)
	}
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	for _, name := range append([]string{"herdr", "greenhouse"}, kinds...) {
		path := filepath.Join(binDir, name)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", binDir)
	return binDir
}
