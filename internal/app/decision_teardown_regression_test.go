package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResearchDoneSignalCopiesExplicitIgnoredAttachments(t *testing.T) {
	f := newPRMergeFixture(t, "local", stateWorking)
	defer f.db.Close()
	ctx := context.Background()
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET type='research' WHERE id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "report.md"), []byte("See ignored/probe.txt and ignored/log.txt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, ".gitignore"), []byte("ignored/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.worktree, "ignored")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"probe.txt", "log.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	scratch, err := ensureTaskScratch(f.home, f.project, f.task)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scratch, "scratch-evidence.txt"), []byte("from scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(scratch)
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	f.output.Reset()
	f.errOut.Reset()
	cli := f.service.CLI()
	cli.Out = &f.output
	cli.ErrOut = &f.errOut
	code := cli.Run([]string{"signal", "done", "Report ready", "--report", filepath.Join(f.worktree, "report.md"), "--attach", filepath.Join(f.worktree, "ignored", "probe.txt"), "--attach", filepath.Join(f.worktree, "ignored", "log.txt"), "--attach", "scratch-evidence.txt"})
	out, stderr := f.output.String(), f.errOut.String()
	if code != 0 {
		t.Fatalf("done --attach: %s %s", out, stderr)
	}
	for _, name := range []string{"probe.txt", "log.txt"} {
		saved, err := os.ReadFile(filepath.Join(f.home, "projects", "shop", "tasks", "t1", "ignored", name))
		if err != nil || string(saved) != name {
			t.Fatalf("%s missing: %q %v", name, saved, err)
		}
	}
	saved, err := os.ReadFile(filepath.Join(f.home, "projects", "shop", "tasks", "t1", "scratch", "scratch-evidence.txt"))
	if err != nil || string(saved) != "from scratch" {
		t.Fatalf("scratch attachment missing: %q %v", saved, err)
	}
}

func TestResearchDoneSignalDoesNotSavePartialAttachmentSet(t *testing.T) {
	f := newPRMergeFixture(t, "local", stateWorking)
	defer f.db.Close()
	if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET type='research' WHERE id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "report.md"), []byte("Research report\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(f.worktree, "valid.txt")
	if err := os.WriteFile(valid, []byte("evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, stderr := f.run("signal", "done", "Report ready", "--report", filepath.Join(f.worktree, "report.md"), "--attach", valid, "--attach", outside)
	if code == 0 || !strings.Contains(out, "signal_invalid") {
		t.Fatalf("done with invalid later attachment exit=%d output=%s error=%s", code, out, stderr)
	}
	saved := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "valid.txt")
	if _, err := os.Stat(saved); !os.IsNotExist(err) {
		t.Fatalf("earlier attachment remained after the Signal was refused: %v", err)
	}
}
