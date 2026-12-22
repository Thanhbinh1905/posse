package config

import (
	"os"
	"path/filepath"
	"testing"
)

func writeSetting(path, key, text string, projectFile bool) error {
	_, updated, err := SetFileContents(path, key, text, projectFile)
	if err != nil {
		return err
	}
	return os.WriteFile(path, updated, filePerm(path))
}

func TestSetFileContentsPreservesUntouchedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# user header\n# workers comment\nmax_workers = 4 # keep inline comment\nstall_after = \"20m\" # keep this exact\n\n[identity]\nname = \"Guide\"\n"
	if err := os.WriteFile(path, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := writeSetting(path, "max_workers", "8", false); err != nil {
		t.Fatal(err)
	}
	want := "# user header\n# workers comment\nmax_workers = 8 # keep inline comment\nstall_after = \"20m\" # keep this exact\n\n[identity]\nname = \"Guide\"\n"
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

func TestSetDispatchPreservesMultilineStrings(t *testing.T) {
	const identity = "[[dispatch_rules]]\nKeep this sentence intact.\n[example]\n"
	table := func(header string) string {
		return `[profiles.fast]
harness = "pi"

` + header + `
type = "research"
use = "fast"

[identity]
name = """
` + identity + `"""
`
	}
	for _, tc := range []struct{ name, original, wantName string }{
		{"table header", table("[[dispatch_rules]]"), identity},
		{"quoted table header", table(`[["dispatch_rules"]]`), identity},
		{"root assignment", `dispatch_rules = [{type = "research", use = "old"}]
identity.name = """
` + identity + `"""
`, identity},
		{"insert before a table inside the string", `identity.name = """
[example]
Keep this sentence intact.
"""
`, "[example]\nKeep this sentence intact.\n"},
		{"string ending at EOF", `[[dispatch_rules]]
type = "research"
use = "old"

[identity]
name = """
[[dispatch_rules]]
Keep this sentence intact.
"""`, "[[dispatch_rules]]\nKeep this sentence intact.\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.original), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := writeSetting(path, "dispatch_rules", `[{type="change", use="fast"}]`, false); err != nil {
				t.Fatal(err)
			}
			values, _, err := ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			identity, ok := values["identity"].(map[string]any)
			if !ok || identity["name"] != tc.wantName {
				t.Fatalf("identity.name = %#v, want the original multiline string", identity["name"])
			}
			entries, ok := tableEntries(values["dispatch_rules"])
			if !ok || len(entries) != 1 || entries[0]["use"] != "fast" {
				t.Fatalf("dispatch_rules = %#v, want the replacement rule", values["dispatch_rules"])
			}
		})
	}
}

func TestSetFileRejectsTOMLTableInjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "max_workers = 4\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := "8\n[pool]\nsetup = \"enabled\""
	if _, _, err := SetFileContents(path, "max_workers", payload, false); err == nil {
		t.Fatal("SetFileContents accepted an extra TOML table in the value")
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != original {
		t.Fatalf("rejected value changed the config file:\n%s", got)
	}
}

func TestSetDispatchRejectsFieldsItCannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, literal := range []string{`[{when = {type = "change"}, use = "deep"}]`, `[{type = "change", use = "deep", model = "x"}]`} {
		if _, _, err := SetFileContents(path, "dispatch_rules", literal, false); err == nil {
			t.Errorf("SetFileContents accepted dispatch rule %s", literal)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected dispatch rules wrote the config file: %v", err)
	}
}
