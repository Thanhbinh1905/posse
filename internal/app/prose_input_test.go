package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestReadProseInputFromFileAndStdin(t *testing.T) {
	want := "Markdown `code` and $value\n"
	path := filepath.Join(t.TempDir(), "prose.md")
	if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readProseInput(path, bytes.NewBufferString("unused"))
	if err != nil || got != want {
		t.Fatalf("read file = %q, %v; want %q", got, err, want)
	}
	got, err = readProseInput("-", bytes.NewBufferString(want))
	if err != nil || got != want {
		t.Fatalf("read stdin = %q, %v; want %q", got, err, want)
	}
}

func TestLoadPublishProseFromFilesAndStdin(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{"summary": "Summary `$x`", "verify": "go test -> passed", "proof": "**Evidence**", "risk": "Rollback: revert"}
	paths := map[string]string{}
	for name, content := range files {
		paths[name] = filepath.Join(dir, name+".md")
		if err := os.WriteFile(paths[name], []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	parsed := parsedArgs{Flags: map[string]string{"summary-file": paths["summary"]}, Repeated: map[string][]string{"verify-file": {paths["verify"]}, "proof-file": {paths["proof"]}, "risk-file": {paths["risk"]}}}
	if err := loadPublishProse(&parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Positionals[0] != files["summary"] || parsed.Repeated["verify"][0] != files["verify"] || parsed.Repeated["proof"][0] != files["proof"] || parsed.Repeated["risk"][0] != files["risk"] {
		t.Fatalf("loaded prose = %#v", parsed)
	}
	stdin := parsedArgs{Flags: map[string]string{"summary-file": "-"}, Repeated: map[string][]string{}}
	old := os.Stdin
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdin = r
	defer func() { os.Stdin = old; r.Close(); w.Close() }()
	if _, err := w.WriteString(files["summary"]); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := loadPublishProse(&stdin); err != nil || stdin.Positionals[0] != files["summary"] {
		t.Fatalf("stdin = %#v, %v", stdin, err)
	}
}

func TestLoadPublishProsePreservesMixedInlineAndFileOrder(t *testing.T) {
	file := filepath.Join(t.TempDir(), "middle.md")
	if err := os.WriteFile(file, []byte("middle evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	parsed, err := parseArgs("publish", []string{"--verify", "first", "--verify-file", file, "--verify", "last"}, map[string]flagSpec{"verify": {repeatable: true}, "verify-file": {repeatable: true}})
	if err != nil {
		t.Fatal(err)
	}
	if err := loadPublishProse(&parsed); err != nil {
		t.Fatal(err)
	}
	want := []string{"first", "middle evidence", "last"}
	got := parsed.Repeated["verify"]
	if len(got) != len(want) {
		t.Fatalf("ordered verification = %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ordered verification = %#v, want %#v", got, want)
		}
	}
}

func TestLoadPublishProseKeepsPositionalFormAndRejectsMultipleStdinFields(t *testing.T) {
	parsed := parsedArgs{Positionals: []string{"existing summary"}, Flags: map[string]string{}, Repeated: map[string][]string{"verify": {"go test -> passed"}}}
	if err := loadPublishProse(&parsed); err != nil || parsed.Positionals[0] != "existing summary" || parsed.Repeated["verify"][0] != "go test -> passed" {
		t.Fatalf("positional input = %#v, %v", parsed, err)
	}
	bad := parsedArgs{Flags: map[string]string{"summary-file": "-"}, Repeated: map[string][]string{"proof-file": {"-"}}}
	if err := loadPublishProse(&bad); err == nil {
		t.Fatal("expected multiple stdin fields to fail")
	}
}
