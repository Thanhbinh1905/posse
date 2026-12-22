package prepare

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestMain(m *testing.M) {
	_ = os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}

func TestClaudeTrustPreservesExistingValuesAndCarriesOnlyApprovedImports(t *testing.T) {
	project, worktree := gitProjectAndWorktree(t)
	projects, data := claudeTrustProjects(t, project, worktree, `{"other":{"keep":true},"projects":{"`+project+`":{"custom":"value","hasClaudeMdExternalIncludesApproved":true,"hasClaudeMdExternalIncludesWarningShown":false}}}`)
	primary, worker := projects[project], projects[worktree]
	if !strings.Contains(strings.Join(strings.Fields(string(data)), ""), `"other":{"keep":true}`) {
		t.Fatalf("unrelated Claude config changed: %s", data)
	}
	if string(primary["hasTrustDialogAccepted"]) != "true" || string(primary["custom"]) != `"value"` {
		t.Fatalf("primary trust config = %s", data)
	}
	if string(worker["hasTrustDialogAccepted"]) != "true" || string(worker["hasClaudeMdExternalIncludesApproved"]) != "true" {
		t.Fatalf("worktree trust config = %s", data)
	}
	if string(worker["hasClaudeMdExternalIncludesWarningShown"]) != "false" {
		t.Fatalf("import warning state was not carried exactly: %s", data)
	}
	if err := ClaudeTrust(worktree, project); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeTrustDoesNotCarryRecordedImportDecline(t *testing.T) {
	project, worktree := gitProjectAndWorktree(t)
	projects, data := claudeTrustProjects(t, project, worktree, `{"projects":{"`+project+`":{"hasClaudeMdExternalIncludesApproved":false,"hasClaudeMdExternalIncludesWarningShown":true}}}`)
	primary, worker := projects[project], projects[worktree]
	if string(primary["hasClaudeMdExternalIncludesApproved"]) != "false" || string(primary["hasTrustDialogAccepted"]) != "true" {
		t.Fatalf("primary user decision changed: %s", data)
	}
	if _, exists := worker["hasClaudeMdExternalIncludesApproved"]; exists {
		t.Fatalf("recorded No was copied or overwritten: %s", data)
	}
}

func TestClaudeTrustNeverOverwritesRecordedFalseOrSandboxImportAnswers(t *testing.T) {
	project, worktree := gitProjectAndWorktree(t)
	projects, data := claudeTrustProjects(t, project, worktree, `{"projects":{"`+project+`":{"hasTrustDialogAccepted":false,"hasClaudeMdExternalIncludesApproved":true,"hasClaudeMdExternalIncludesWarningShown":true},"`+worktree+`":{"hasTrustDialogAccepted":false,"hasClaudeMdExternalIncludesApproved":false,"hasClaudeMdExternalIncludesWarningShown":true}}}`)
	primary, sandbox := projects[project], projects[worktree]
	if string(primary["hasTrustDialogAccepted"]) != "false" || string(sandbox["hasTrustDialogAccepted"]) != "false" {
		t.Fatalf("recorded trust decisions were overwritten: %s", data)
	}
	if string(sandbox["hasClaudeMdExternalIncludesApproved"]) != "false" || string(sandbox["hasClaudeMdExternalIncludesWarningShown"]) != "true" {
		t.Fatalf("Sandbox import answers were overwritten: %s", data)
	}
}

func claudeTrustProjects(t *testing.T, project, worktree, contents string) (map[string]map[string]json.RawMessage, []byte) {
	t.Helper()
	storePath := filepath.Join(t.TempDir(), ".claude.json")
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(storePath))
	if err := os.WriteFile(storePath, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ClaudeTrust(worktree, project); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Projects map[string]map[string]json.RawMessage `json:"projects"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	return result.Projects, data
}

func TestClaudeTrustRejectsUnrelatedDirectoryAndSymlinkedStore(t *testing.T) {
	project, worktree := gitProjectAndWorktree(t)
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	plain := t.TempDir()
	if err := ClaudeTrust(plain, project); err == nil {
		t.Fatal("trusted a plain directory")
	}
	storePath := filepath.Join(configDir, ".claude.json")
	target := filepath.Join(configDir, "target.json")
	if err := os.WriteFile(target, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, storePath); err != nil {
		t.Fatal(err)
	}
	if err := ClaudeTrust(worktree, project); err == nil {
		t.Fatal("modified a symlinked Claude config store")
	}
	data, err := os.ReadFile(target)
	if err != nil || string(data) != `{}` {
		t.Fatalf("symlink target changed: %q %v", data, err)
	}
}

func TestCodexTrustAppendsWithoutReencodingCommentsOrKeyOrder(t *testing.T) {
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	path := filepath.Join(codexHome, "config.toml")
	original := "# preserve this comment\nmodel = 'gpt-5-codex'\n\n[profiles.fast]\nmodel = 'gpt-5-mini'\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	worktreeTarget := filepath.Join(t.TempDir(), "sandbox with \"quotes\"")
	if err := os.Mkdir(worktreeTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(t.TempDir(), "sandbox-link")
	if err := os.Symlink(worktreeTarget, worktree); err != nil {
		t.Fatal(err)
	}
	if err := CodexTrust(worktree); err != nil {
		t.Fatal(err)
	}
	quoted, err := json.Marshal(worktree)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		t.Fatal(err)
	}
	quotedResolved, err := json.Marshal(resolved)
	if err != nil {
		t.Fatal(err)
	}
	want := original + "\n[projects." + string(quoted) + "]\ntrust_level = \"trusted\"\n\n[projects." + string(quotedResolved) + "]\ntrust_level = \"trusted\"\n"
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("Codex config changed beyond the appended block:\nwant: %q\ngot:  %q\nerr: %v", want, got, err)
	}
	if err := CodexTrust(worktree); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("second Codex trust run changed bytes: %q %v", got, err)
	}

	codexHome = t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	worktree = filepath.Join(t.TempDir(), "regular-sandbox")
	if err := os.Mkdir(worktree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CodexTrust(worktree); err != nil {
		t.Fatal(err)
	}
	got, err = os.ReadFile(filepath.Join(codexHome, "config.toml"))
	if err != nil || strings.Count(string(got), "[projects.") != 1 {
		t.Fatalf("regular Sandbox trust entries = %q, %v; want one entry", got, err)
	}
}

func gitProjectAndWorktree(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	worktree := filepath.Join(root, "worktree")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	runGit(t, project, "init", "-b", "main")
	runGit(t, project, "config", "user.name", "Test User")
	runGit(t, project, "config", "user.email", "test@example.invalid")
	if err := os.WriteFile(filepath.Join(project, "README.md"), []byte("project\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, project, "add", "README.md")
	runGit(t, project, "commit", "-m", "initial")
	runGit(t, project, "worktree", "add", "-b", "posse/t1", worktree)
	return project, worktree
}

func runGit(t *testing.T, root string, args ...string) {
	t.Helper()
	commandArgs := append([]string{"-C", root}, args...)
	command := exec.Command("git", commandArgs...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed: %v: %s", args, err, output)
	}
}
