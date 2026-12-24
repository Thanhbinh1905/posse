//go:build e2e

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestSignalFilesAcceptWorktreeReportWithSymlinkedHome(t *testing.T) {
	t.Parallel()
	fixture := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{symlinkHome: true})
	brief := filepath.Join(fixture.root, "research.md")
	if err := os.WriteFile(brief, []byte("---\ntype: research\ntitle: Research Signals\ndone_when: the report is recorded\n---\nInspect the Project.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", brief, "--name", "research-symlink-home")
	fixture.waitState(t, "t1", stateWorking)
	research := fixture.task(t, "t1")
	if err := os.WriteFile(filepath.Join(research.WorktreePath, "report.md"), []byte("Task report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(research.WorktreePath)
	if err != nil {
		t.Fatal(err)
	}
	link := research.WorktreePath
	if real == link {
		t.Fatalf("worktree %q is not reached through a symlink", real)
	}
	for _, name := range []string{"by-link.md", "by-real.md", "relative.md"} {
		if err := os.WriteFile(filepath.Join(real, name), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(brief, filepath.Join(real, "escape.md")); err != nil {
		t.Fatal(err)
	}
	signal := func(args ...string) (string, error) {
		command := exec.Command(fixture.binary, append([]string{"signal", "done", "Research complete", "--report", "report.md"}, args...)...)
		command.Dir, command.Env = research.WorktreePath, workerSignalEnv(fixture, research)
		output, err := command.CombinedOutput()
		return string(output), err
	}
	for _, path := range []string{filepath.Join(link, "escape.md"), filepath.Join(real, "escape.md"), brief} {
		if output, err := signal("--file", path); err == nil || !strings.Contains(output, "must stay inside") {
			t.Fatalf("outside attachment %q was not refused: %v: %s", path, err, output)
		}
	}
	if output, err := signal("--file", filepath.Join(link, "by-link.md"), "--file", filepath.Join(real, "by-real.md"), "--file", "relative.md"); err != nil {
		t.Fatalf("worktree files were rejected with symlinked POSSE_HOME: %v: %s", err, output)
	}
	fixture.waitState(t, "t1", stateReported)
}

func TestSignalFilesAcceptOwnTaskScratchAndRejectOtherRoots(t *testing.T) {
	t.Parallel()
	fixture := newWorkerTabsFixture(t)
	change := fixture.start(t, "t1", "Signal Findings", "signal-findings")
	changeScratch := filepath.Join(fixture.home, "scratch", "shop", "t1")
	otherChange := fixture.start(t, "t2", "Signal Findings Security", "signal-findings-security")
	otherChangeScratch := filepath.Join(fixture.home, "scratch", "shop", "t2")
	if err := os.MkdirAll(otherChangeScratch, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(fixture.root, "outside.md")
	if err := os.WriteFile(outside, []byte("outside evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(changeScratch, "foreign-findings.md"), []byte("foreign findings\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(otherChangeScratch, "findings-symlink.md")); err != nil {
		t.Fatal(err)
	}

	workerEnv := func(task store.Task) []string {
		env := setEnv(fixture.env, "HERDR_ENV", "1")
		env = setEnv(env, "HERDR_PANE_ID", task.PaneID)
		return setEnv(env, "HERDR_WORKSPACE_ID", task.HerdrWorkspaceID)
	}
	runSignalAt := func(task store.Task, dir string, args ...string) (int, string) {
		t.Helper()
		command := exec.Command(fixture.binary, args...)
		command.Dir, command.Env = dir, workerEnv(task)
		output, err := command.CombinedOutput()
		if err == nil {
			return 0, string(output)
		}
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode(), string(output)
		}
		t.Fatalf("run Worker Signal: %v", err)
		return 1, string(output)
	}
	runSignal := func(task store.Task, args ...string) (int, string) {
		return runSignalAt(task, task.WorktreePath, args...)
	}
	assertRejected := func(task store.Task, flag, path string) {
		t.Helper()
		code, output := runSignal(task, "signal", "needs-decision", "Need review", flag, path)
		taskScratch := filepath.Join(fixture.home, "scratch", "shop", "t"+strconv.Itoa(task.Seq))
		if code == 0 || !strings.Contains(output, "usage") || !strings.Contains(output, "Signal files must be inside") || !strings.Contains(output, task.WorktreePath) || !strings.Contains(output, taskScratch) {
			t.Fatalf("foreign %s path was not refused with both allowed locations: code=%d output=%s", flag, code, output)
		}
	}

	if err := os.WriteFile(filepath.Join(changeScratch, "findings.md"), []byte("task findings\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := runSignal(change, "signal", "needs-decision", "Need review", "--findings", filepath.Join(changeScratch, "findings.md")); code != 0 {
		t.Fatalf("own Task scratch --findings failed: code=%d output=%s", code, output)
	}
	if !waitForCondition(10*time.Second, func() bool {
		contents, err := os.ReadFile(filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "findings.toon"))
		return err == nil && string(contents) == "task findings\n"
	}) {
		t.Fatal("accepted findings file was not copied into the Task record")
	}
	assertRejected(otherChange, "--findings", filepath.Join(changeScratch, "foreign-findings.md"))
	assertRejected(otherChange, "--findings", filepath.Join(otherChangeScratch, "findings-symlink.md"))
	assertRejected(otherChange, "--findings", outside)

	researchBrief := filepath.Join(fixture.root, "research.md")
	brief := "---\ntype: research\ntitle: Research Signals\ndone_when: the report is recorded\n---\nInspect the Project.\n"
	if err := os.WriteFile(researchBrief, []byte(brief), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", researchBrief, "--name", "research-signals"); !strings.Contains(output, "t3") {
		t.Fatalf("Research start did not return t3: %s", output)
	}
	fixture.waitState(t, "t3", stateWorking)
	research := fixture.task(t, "t3")
	researchScratch := filepath.Join(fixture.home, "scratch", "shop", "t3")
	if err := os.WriteFile(filepath.Join(changeScratch, "foreign-report.md"), []byte("foreign report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(researchScratch, "report-symlink.md")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(changeScratch, "foreign-report.md"), filepath.Join(researchScratch, "report-symlink.md"), outside} {
		code, output := runSignal(research, "signal", "done", "Research complete", "--report", path)
		if code == 0 || !strings.Contains(output, "usage") || !strings.Contains(output, research.WorktreePath) || !strings.Contains(output, researchScratch) {
			t.Fatalf("foreign --report path was not refused with both allowed locations: code=%d output=%s", code, output)
		}
	}
	if err := os.Mkdir(filepath.Join(research.WorktreePath, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(research.WorktreePath, "report.md"), []byte("Task report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	launch, err := os.ReadFile(filepath.Join(fixture.home, "projects", "shop", "tasks", "t3", "launch.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{filepath.Join(fixture.home, "scratch", "shop", "t3"), "--findings", "--report"} {
		if !strings.Contains(string(launch), want) {
			t.Errorf("Worker protocol omitted %q:\n%s", want, launch)
		}
	}
	if code, output := runSignalAt(research, filepath.Join(research.WorktreePath, "nested"), "signal", "done", "Research complete", "--report", "report.md"); code == 0 {
		t.Fatalf("--report relative to the worktree root was accepted from a subdirectory: output=%s", output)
	}
	if code, output := runSignalAt(research, filepath.Join(research.WorktreePath, "nested"), "signal", "done", "Research complete", "--report", "../report.md"); code != 0 {
		t.Fatalf("cwd-relative --report from a Worker subdirectory failed: code=%d output=%s", code, output)
	}
	if !waitForCondition(10*time.Second, func() bool {
		contents, err := os.ReadFile(filepath.Join(fixture.home, "projects", "shop", "tasks", "t3", "report.md"))
		return err == nil && string(contents) == "Task report\n"
	}) {
		t.Fatal("accepted report file was not copied into the Task record")
	}
	fixture.waitState(t, "t3", stateReported)

	// Keep the own-scratch done Report coverage as well as the subdirectory
	// cwd-relative Report case above. Reports belong to Research/Review.
	runPosse(t, fixture.binary, fixture.repo, fixture.leadEnv, "start", "--brief", researchBrief, "--name", "research-scratch-report")
	fixture.waitState(t, "t4", stateWorking)
	scratchResearch := fixture.task(t, "t4")
	report := filepath.Join(fixture.home, "scratch", "shop", "t4", "report.md")
	if err := os.WriteFile(report, []byte("Scratch report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := runSignal(scratchResearch, "signal", "done", "Research complete", "--report", report); code != 0 {
		t.Fatalf("own Task scratch done --report failed: code=%d output=%s", code, output)
	}
	fixture.waitState(t, "t4", stateReported)
	if contents, err := os.ReadFile(filepath.Join(fixture.home, "projects", "shop", "tasks", "t4", "report.md")); err != nil || string(contents) != "Scratch report\n" {
		t.Fatalf("own Task scratch done Report was not copied: %q %v", contents, err)
	}
}
