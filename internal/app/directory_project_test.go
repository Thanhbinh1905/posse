package app

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func plainFolder(t *testing.T, parent string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(parent, "notes")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, contents := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func assertNoGit(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(dir, ".git")); !os.IsNotExist(err) {
		t.Fatalf("%s gained Git metadata: %v", dir, err)
	}
}

func TestUpStartsDirectoryLeadInEmptyFolderWithoutGit(t *testing.T) {
	parent := t.TempDir()
	dir := plainFolder(t, parent, nil)
	harness := newUpHarness(t, parent, dir)
	var questions []string
	harness.service.confirm = func(_ io.Writer, question string) (bool, bool, error) {
		questions = append(questions, question)
		return true, true, nil
	}
	if code := harness.run("up", "--claude"); code != 0 {
		t.Fatalf("up: %d\n%s", code, harness.out.String())
	}
	if len(questions) != 1 || strings.Contains(questions[0], "Initialize") || !strings.Contains(questions[0], "directory") {
		t.Fatalf("questions = %q", questions)
	}
	for _, want := range []string{"kind: directory", "execution: none", "lead: starting"} {
		if !strings.Contains(harness.out.String(), want) {
			t.Fatalf("up output lacks %q:\n%s", want, harness.out.String())
		}
	}
	assertNoGit(t, dir)
	project, err := harness.db(t).ProjectByRoot(context.Background(), dir)
	if err != nil || !project.IsDirectory() {
		t.Fatalf("project = %#v, %v", project, err)
	}
	if harness.service.pendingLead == nil || harness.service.pendingLead.ProjectID != project.ID {
		t.Fatalf("Lead was not scheduled: %#v", harness.service.pendingLead)
	}
}

func startDirectoryLead(t *testing.T, files map[string]string) (*upHarness, string) {
	t.Helper()
	parent := t.TempDir()
	dir := plainFolder(t, parent, files)
	harness := newUpHarness(t, parent, dir)
	if code := harness.run("up", "--claude", "--yes"); code != 0 {
		t.Fatalf("up: %d\n%s", code, harness.out.String())
	}
	return harness, dir
}

func TestDirectoryProjectRefusesExecutionWithoutCreatingTasks(t *testing.T) {
	harness, dir := startDirectoryLead(t, map[string]string{"ideas.md": "plan\n"})
	brief := filepath.Join(t.TempDir(), "change.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Edit ideas\ndone_when: ideas.md is edited\n---\nEdit it.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inPlace := filepath.Join(t.TempDir(), "in-place.md")
	if err := os.WriteFile(inPlace, []byte("---\ntype: change\ntitle: Edit ideas\ndone_when: ideas.md is edited\nexecution: in-place\npaths: [ideas.md]\n---\nEdit it.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"start", "--brief", brief, "--name", "edit-ideas"},
		{"start", "--brief", brief, "--name", "edit-ideas", "--queue"},
	} {
		if code := harness.run(args...); code == 0 || !strings.Contains(harness.out.String(), "execution_unavailable") {
			t.Fatalf("%v was not refused as execution_unavailable: %d\n%s", args, code, harness.out.String())
		}
	}
	if code := harness.run("start", "--brief", inPlace, "--name", "edit-ideas", "--user-approved", "edit it in place"); code == 0 || !strings.Contains(harness.out.String(), "in-place execution was removed") {
		t.Fatalf("in-place start was not refused: %d\n%s", code, harness.out.String())
	}

	results := make(chan string, 4)
	for range 4 {
		go func() {
			service := testService(harness.home, harness.fake)
			var out strings.Builder
			cli := service.CLI()
			cli.Out, cli.ErrOut = &out, &out
			cli.Run([]string{"start", "--brief", brief, "--name", "edit-ideas"})
			results <- out.String()
		}()
	}
	for range 4 {
		if output := <-results; !strings.Contains(output, "execution_unavailable") {
			t.Fatalf("a concurrent start was not refused: %s", output)
		}
	}

	db := harness.db(t)
	project, err := db.ProjectByRoot(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if tasks, err := db.Tasks(context.Background(), project.ID, true); err != nil || len(tasks) != 0 {
		t.Fatalf("refused execution left Tasks %#v, %v", tasks, err)
	}
	if sandboxes, err := db.Sandboxes(context.Background(), project.ID); err != nil || len(sandboxes) != 0 {
		t.Fatalf("refused execution left Sandboxes %#v, %v", sandboxes, err)
	}
	if leases, err := db.ResourceLeases(context.Background(), project.ID); err != nil || len(leases) != 0 {
		t.Fatalf("refused execution left resource leases %#v, %v", leases, err)
	}
	assertNoGit(t, dir)
}

func TestDirectoryProjectRefusesLegacyWorkerPublication(t *testing.T) {
	fixture := newWorkerFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `UPDATE projects SET kind='directory' WHERE id=?`, fixture.project.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.sandbox)
	service := testService(fixture.home, nil)
	if code, output := runCLI(t, service, "publish", "Legacy publication"); code == 0 || !strings.Contains(output, "execution_unavailable") {
		t.Fatalf("Directory Worker publication: code=%d output=%s", code, output)
	}
}

func TestDirectoryLeadRestartKeepsIdentityAndStatesCapabilities(t *testing.T) {
	harness, dir := startDirectoryLead(t, map[string]string{"ideas.md": "plan\n"})
	db := harness.db(t)
	first, err := db.ProjectByRoot(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	harness.service.confirm = func(io.Writer, string) (bool, bool, error) {
		t.Fatal("a registered Directory Project asked to register again")
		return false, false, nil
	}
	if code := harness.run("up", "--claude"); code != 0 || !strings.Contains(harness.out.String(), "execution: none") {
		t.Fatalf("restart up: %d\n%s", code, harness.out.String())
	}
	t.Chdir(filepath.Join(dir))
	if code := harness.run("up", "--instructions"); code != 0 {
		t.Fatalf("lead: %d\n%s", code, harness.out.String())
	}
	for _, want := range []string{"execution: none", "Directory guidance", "admit no Tasks", "never print secret files", "Posse does not enforce on the Lead shell", "exploration and planning only"} {
		if !strings.Contains(harness.out.String(), want) {
			t.Fatalf("lead output lacks %q:\n%s", want, harness.out.String())
		}
	}
	if strings.Contains(harness.out.String(), "use `posse start`") {
		t.Fatalf("Directory Lead help points at posse start:\n%s", harness.out.String())
	}
	projects, err := db.Projects(context.Background())
	if err != nil || len(projects) != 1 || projects[0].ID != first.ID || projects[0].UUID != first.UUID || !projects[0].IsDirectory() {
		t.Fatalf("projects after restart = %#v, %v", projects, err)
	}
	assertNoGit(t, dir)
}

func TestMixedFolderStartsOneWorkspaceLeadWithNestedContext(t *testing.T) {
	parent := t.TempDir()
	dir := plainFolder(t, parent, map[string]string{"notes/plan.md": "plan\n"})
	initRepo(t, filepath.Join(dir, "api"))
	initRepo(t, filepath.Join(dir, "web"))
	initRepo(t, filepath.Join(dir, "tools", "lint"))
	harness := newUpHarness(t, parent, dir)
	if code := harness.run("up", "--claude", "--yes"); code != 0 || !strings.Contains(harness.out.String(), "kind: workspace") || !strings.Contains(harness.out.String(), "execution: git-sandbox") {
		t.Fatalf("up in a mixed folder: %d\n%s", code, harness.out.String())
	}
	db := harness.db(t)
	project, err := db.ProjectByRoot(context.Background(), dir)
	if err != nil || !project.IsWorkspace() {
		t.Fatalf("project = %#v, %v", project, err)
	}
	repos, err := db.ProjectRepos(context.Background(), project.ID)
	if err != nil || len(repos) != 2 || repos[0].Name != "api" || repos[1].Name != "web" {
		t.Fatalf("members = %#v, %v", repos, err)
	}
	t.Chdir(filepath.Join(dir, "tools", "lint"))
	if code := harness.run("up", "--claude"); code != 0 {
		t.Fatalf("up inside a nested repository: %d\n%s", code, harness.out.String())
	}
	if projects, err := db.Projects(context.Background()); err != nil || len(projects) != 1 {
		t.Fatalf("up inside a nested repository registered another Project: %#v, %v", projects, err)
	}
}
