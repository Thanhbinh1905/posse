package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSetFilePreservesUntouchedBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "# user header\n[defaults]\n# workers comment\nmax_workers = 4 # keep inline comment\nstall_after = \"20m\" # keep this exact\n\n[identity.lead]\nname = \"Guide\"\n"
	if err := os.WriteFile(path, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := SetFile(path, "max_workers", "8", false); err != nil {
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

func TestSetFileRejectsTOMLTableInjection(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := "[defaults]\nmax_workers = 4\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := "8\n[pool]\nsetup = \"enabled\""
	if _, err := SetFile(path, "max_workers", payload, false); err == nil {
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

func TestSetDispatchRejectsFieldsItCannotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, literal := range []string{`[{when = {type = "change"}, use = "deep"}]`, `[{type = "change", use = "deep", model = "x"}]`} {
		if _, err := SetFile(path, "dispatch_rules", literal, false); err == nil {
			t.Errorf("SetFile accepted dispatch rule %s", literal)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected dispatch rules wrote the config file: %v", err)
	}
}
