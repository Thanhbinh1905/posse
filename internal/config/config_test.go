package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestKnowledgeEnabledByDefaultAndExplicitFalse(t *testing.T) {
	home := t.TempDir()
	cfg, err := Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Knowledge.Enabled {
		t.Fatal("knowledge.enabled default = false, want true")
	}
	writeConfig(t, filepath.Join(home, "config.toml"), "[knowledge]\nenabled = false\n")
	cfg, err = Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Knowledge.Enabled {
		t.Fatal("explicit knowledge.enabled = false was ignored")
	}
}

func TestLoadMergesProjectOverridesAndPrependsDispatchRules(t *testing.T) {
	home := t.TempDir()
	global := `[identity.lead]
name = "Lead"
language = "vi"

[defaults]
max_workers = 5
delivery = "pr"
gate = ["go test ./..."]

[profiles.deep]
kind = "claude"
model = "opus"

[profiles.fast]
kind = "codex"

[[dispatch]]
type = "review"
use = "deep"

[dispatch.default]
use = "deep"
`
	project := `[defaults]
delivery = "local"
gate = ["go test ./...", "go vet ./..."]

[autonomy]
merge = "auto"

[[dispatch]]
type = "change"
use = "fast"
`
	writeConfig(t, filepath.Join(home, "config.toml"), global)
	writeConfig(t, filepath.Join(home, "projects", "shop", "config.toml"), project)
	cfg, err := Load(home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.MaxWorkers != 5 || cfg.Defaults.Delivery != "local" || !reflect.DeepEqual(cfg.Warnings, []string{"ignored removed config keys: defaults.gate"}) {
		t.Fatalf("merged defaults = %#v", cfg.Defaults)
	}
	if cfg.Identity.Lead.Name != "Lead" || cfg.Identity.Lead.Language != "vi" {
		t.Fatalf("merged Identity = %#v", cfg.Identity.Lead)
	}
	if len(cfg.Dispatch) != 2 || cfg.Dispatch[0].Type != "change" || cfg.Dispatch[1].Type != "review" {
		t.Fatalf("Dispatch Rules = %#v", cfg.Dispatch)
	}
	if cfg.DispatchDefault.Use != "deep" {
		t.Fatalf("default Profile = %q", cfg.DispatchDefault.Use)
	}
	if cfg.Autonomy.Merge != "auto" {
		t.Fatalf("merge grant = %#v", cfg.Autonomy)
	}
	if cfg.Kinds["claude"].Prepare != "claude-trust" || cfg.Kinds["codex"].AutoApproveArgs[0] != "--dangerously-bypass-approvals-and-sandbox" {
		t.Fatalf("built-in Worker kinds were lost: %#v", cfg.Kinds)
	}
}

func TestLeadDeliveryDefaultsByKind(t *testing.T) {
	cfg, err := Load(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		delivery        string
		systemPrompt    []string
		leadAutoApprove bool
	}{
		"claude":   {NoticeDeliveryWatch, []string{"--append-system-prompt-file", "{file}"}, true},
		"codex":    {NoticeDeliveryCodexQueue, []string{"-c", "developer_instructions={text}"}, true},
		"pi":       {NoticeDeliveryPiExtension, []string{"--append-system-prompt", "{file}"}, false},
		"opencode": {NoticeDeliveryOpenCodePlugin, nil, true},
	}
	for kind, expected := range want {
		got := cfg.Kinds[kind]
		if got.NoticeDelivery != expected.delivery || !reflect.DeepEqual(got.SystemPromptArgs, expected.systemPrompt) || got.LeadAutoApprove != expected.leadAutoApprove {
			t.Errorf("%s Lead defaults = delivery %q system prompt %#v lead auto-approve %t, want %q %#v %t", kind, got.NoticeDelivery, got.SystemPromptArgs, got.LeadAutoApprove, expected.delivery, expected.systemPrompt, expected.leadAutoApprove)
		}
	}
}

func TestHarnessCapabilityDefaultsByKind(t *testing.T) {
	cfg, err := Load(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Kinds["claude"].BackgroundCommands || cfg.Kinds["codex"].BackgroundCommands || cfg.Kinds["pi"].BackgroundCommands {
		t.Fatalf("background_commands defaults = %#v", cfg.Kinds)
	}
	if !reflect.DeepEqual(cfg.Kinds["codex"].LeadArgs, []string{"--sandbox", "danger-full-access"}) || len(cfg.Kinds["claude"].LeadArgs) != 0 || len(cfg.Kinds["pi"].LeadArgs) != 0 || len(cfg.Kinds["opencode"].LeadArgs) != 0 {
		t.Fatalf("lead_args defaults = %#v", cfg.Kinds)
	}
	open := cfg.Kinds["opencode"]
	if !reflect.DeepEqual(open.ModelArgs, []string{"--model", "{model}"}) || !reflect.DeepEqual(open.ResumeArgs, []string{"--session", "{session}"}) || !reflect.DeepEqual(open.AutoApproveArgs, []string{"--auto"}) || !open.LeadAutoApprove || len(open.EffortArgs) != 0 || open.Prepare != "" || open.Steer || open.BackgroundCommands {
		t.Fatalf("OpenCode capability defaults = %#v", open)
	}
}

func TestGlobalAutonomyIsRejected(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, filepath.Join(home, "config.toml"), "[autonomy]\nland='auto'\n")
	_, err := Load(home, "")
	invalid, ok := err.(*InvalidError)
	if !ok || invalid.Key != "autonomy" {
		t.Fatalf("expected autonomy config error, got %v", err)
	}
}

func TestLoadRejectsUnknownAndInvalidKeys(t *testing.T) {
	for _, tc := range []struct{ contents, key string }{
		{"[defaults]\nmax_workers=0\n", "defaults.max_workers"},
		{"[defaults]\ndelivery='unsafe'\n", "defaults.delivery"},
		{"[defaults]\nunknown=true\n", "defaults.unknown"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			home := t.TempDir()
			writeConfig(t, filepath.Join(home, "config.toml"), tc.contents)
			_, err := Load(home, "")
			invalid, ok := err.(*InvalidError)
			if !ok || invalid.Key != tc.key {
				t.Fatalf("expected %q config error, got %#v", tc.key, err)
			}
		})
	}
}

func TestDispatchDefaultOnly(t *testing.T) {
	home := t.TempDir()
	writeConfig(t, filepath.Join(home, "config.toml"), "[profiles.fast]\nkind='codex'\n[dispatch.default]\nuse='fast'\n")
	cfg, err := Load(home, "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DispatchDefault.Use != "fast" {
		t.Fatalf("dispatch.default.use = %q", cfg.DispatchDefault.Use)
	}
}

func TestProfileModelAndEffortRequireKindTemplatesInTheOwningFile(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		profile string
		key     string
		project bool
	}{
		{name: "global model", profile: "model = \"x1\"\n", key: "profiles.deep.model"},
		{name: "global effort", profile: "effort = \"high\"\n", key: "profiles.deep.effort"},
		{name: "project model", profile: "model = \"x1\"\n", key: "profiles.deep.model", project: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			globalPath := filepath.Join(home, "config.toml")
			global := "[kinds.custom]\nauto_approve_args = []\n"
			if !testCase.project {
				global += "\n[profiles.deep]\nkind = \"custom\"\n" + testCase.profile
			}
			writeConfig(t, globalPath, global)
			wantFile := globalPath
			if testCase.project {
				wantFile = filepath.Join(home, "projects", "shop", "config.toml")
				writeConfig(t, wantFile, "[profiles.deep]\nkind = \"custom\"\n"+testCase.profile)
			}
			_, err := Load(home, "shop")
			invalid, ok := err.(*InvalidError)
			if !ok || invalid.Key != testCase.key || invalid.File != wantFile {
				t.Fatalf("template-less Profile value error = %#v, want key=%q file=%q", err, testCase.key, wantFile)
			}
		})
	}
}

func writeConfig(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParseByteSize(t *testing.T) {
	for text, want := range map[string]int64{"1": 1, "2B": 2, "3KiB": 3 << 10, "4 MiB": 4 << 20, "8GiB": 8 << 30, "1TiB": 1 << 40} {
		got, err := ParseByteSize(text)
		if err != nil || got != want {
			t.Errorf("ParseByteSize(%q) = %d, %v; want %d", text, got, err, want)
		}
	}
	if _, err := ParseByteSize("9999999999TiB"); err == nil {
		t.Error("overflowing size should be refused")
	}
}

func TestProfileFallbackMustNameAKnownProfileWithoutALoop(t *testing.T) {
	for _, testCase := range []struct {
		name     string
		profiles string
		key      string
		reason   string
	}{
		{name: "chain", profiles: "[profiles.a]\nkind = \"claude\"\nfallback = \"b\"\n[profiles.b]\nkind = \"codex\"\nfallback = \"c\"\n[profiles.c]\nkind = \"pi\"\n"},
		{name: "unknown", profiles: "[profiles.a]\nkind = \"claude\"\nfallback = \"missing\"\n", key: "profiles.a.fallback", reason: "references unknown Profile missing"},
		{name: "self", profiles: "[profiles.a]\nkind = \"claude\"\nfallback = \"a\"\n", key: "profiles.a.fallback", reason: "fallback chain returns to a"},
		{name: "loop", profiles: "[profiles.a]\nkind = \"claude\"\nfallback = \"b\"\n[profiles.b]\nkind = \"codex\"\nfallback = \"a\"\n", key: "profiles.a.fallback", reason: "fallback chain returns to a"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			home := t.TempDir()
			writeConfig(t, filepath.Join(home, "config.toml"), testCase.profiles)
			cfg, err := Load(home, "")
			if testCase.key == "" {
				if err != nil {
					t.Fatalf("valid fallback chain rejected: %v", err)
				}
				if cfg.Profiles["a"].Fallback != "b" || cfg.Profiles["b"].Fallback != "c" || cfg.Profiles["c"].Fallback != "" {
					t.Fatalf("fallbacks = %#v", cfg.Profiles)
				}
				return
			}
			invalid, ok := err.(*InvalidError)
			if !ok || invalid.Key != testCase.key || invalid.Reason != testCase.reason {
				t.Fatalf("fallback error = %#v, want key=%q reason=%q", err, testCase.key, testCase.reason)
			}
		})
	}
}
