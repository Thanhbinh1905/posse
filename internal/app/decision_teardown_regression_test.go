package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func TestAckReportedReviewPreservesSandboxAttachments(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateDone)
	defer f.db.Close()
	ctx := context.Background()
	attachPRFixtureSandbox(t, f)
	fake := f.service.Herdr.(*herdr.Fake)
	fake.SnapshotValue.Agents = []herdr.Agent{{Name: "posse-shop-t1-1", PaneID: "w2:p1"}}
	f.service.Herdr = &changingSnapshotAdapter{Fake: fake, snapshot: fake.SnapshotValue}
	removeFixtureTaskPane(f)
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET type='review' WHERE id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transition(ctx, f.task.ID, store.StateDone, store.StateReported, "cli", "report saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("[defaults]\nmerge_mode = \"local\"\nauto_teardown = \"finished\"\n[pool]\nclean = \"pristine\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(f.worktree, "reports", "t1-probes")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe.txt"), []byte("repro evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "change.txt"), []byte("uncommitted edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, ".gitignore"), []byte("ignored-evidence/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ignored := filepath.Join(f.worktree, "ignored-evidence")
	if err := os.MkdirAll(ignored, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ignored, "trace.txt"), []byte("ignored trace"), 0600); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, f.home, f.project, filepath.Join(f.worktree, "ignored-evidence")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "tasks", "t1", "report.md"), []byte("See reports/t1-probes/probe.txt"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := f.db.CreateNotice(ctx, store.Notice{ProjectID: f.project.ID, TaskID: f.task.ID, Kind: "task_done", Summary: "Review finished"})
	if err != nil {
		t.Fatal(err)
	}
	code, out, stderr := f.run("ack", fmt.Sprint(id))
	if code != 0 {
		if !strings.Contains(out, "herdr_conditional_close_unavailable") {
			t.Fatalf("ack failed for an unexpected reason: %s %s", out, stderr)
		}
		if content, err := os.ReadFile(filepath.Join(f.worktree, "change.txt")); err != nil || string(content) != "uncommitted edit" {
			t.Fatalf("failed teardown did not preserve Sandbox edit: %q %v", content, err)
		}
		return
	}
	path := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "reports", "t1-probes", "probe.txt")
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "repro evidence" {
		t.Fatalf("attachment lost: %q %v; ack=%s", content, err, out)
	}
	for _, check := range []struct{ path, want string }{{"change.txt", "uncommitted edit"}, {"ignored-evidence/trace.txt", "ignored trace"}} {
		got, err := os.ReadFile(filepath.Join(f.home, "projects", "shop", "tasks", "t1", check.path))
		if err != nil || string(got) != check.want {
			t.Fatalf("%s lost: %q %v", check.path, got, err)
		}
	}
	code, out, stderr = f.run("show", "t1")
	if code != 0 || !strings.Contains(out, "reports/t1-probes/probe.txt") || !strings.Contains(out, "ignored-evidence/trace.txt") {
		t.Fatalf("show omitted attachments: %d %s %s", code, out, stderr)
	}
}

func TestGreenhouseFullPipelineResearchDoneDoesNotRequireChangeHead(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateWorking)
	defer f.db.Close()
	ctx := context.Background()
	projectConfig := filepath.Join(f.home, "projects", f.project.Name, "config.toml")
	if err := os.WriteFile(projectConfig, []byte("review_provider = \"greenhouse\"\n[defaults]\nreview = \"full-pipeline\"\nmerge_mode = \"local\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	plan, err := taskplan.Resolve(taskplan.Request{
		Brief:     taskplan.Select("brief", "change.md", []byte("---\ntype: change\ntitle: Greenhouse Signal\ndone_when: report stored\n---\nComplete the requested work.\n")),
		Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "author", Profile: config.Profile{Kind: "claude"}},
		Delivery:  "local",
		Autonomy:  config.Autonomy{Review: "ask", Merge: "ask"},
		Paths:     taskplan.Paths{Scratch: filepath.Join(f.home, "scratch", "shop", "t1"), Output: filepath.Join(f.home, "projects", "shop", "tasks", "t1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	plan.Review, plan.ReviewProvider = "full-pipeline", store.GreenhouseReviewProvider
	encoded, err := plan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET plan_json=? WHERE id=?`, encoded, f.task.ID); err != nil {
		t.Fatal(err)
	}

	if code, output, _ := f.run("signal", "done", "Change complete"); code == 0 || !strings.Contains(output, "Greenhouse full-pipeline done Signals require --head") {
		t.Fatalf("Change done Signal without exact head was not refused: code=%d output=%s", code, output)
	}
	researchPlan, err := taskplan.Resolve(taskplan.Request{
		Brief:     taskplan.Select("brief", "research.md", []byte("---\ntype: research\ntitle: Greenhouse Research\ndone_when: report stored\n---\nResearch the requested topic.\n")),
		Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "author", Profile: config.Profile{Kind: "claude"}},
		Delivery:  "local",
		Autonomy:  config.Autonomy{Review: "ask", Merge: "ask"},
		Paths:     taskplan.Paths{Scratch: filepath.Join(f.home, "scratch", "shop", "t1"), Output: filepath.Join(f.home, "projects", "shop", "tasks", "t1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	researchPlan.Review, researchPlan.ReviewProvider = "full-pipeline", store.GreenhouseReviewProvider
	researchPlanJSON, err := researchPlan.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE tasks SET type='research',plan_json=? WHERE id=?`, researchPlanJSON, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.worktree, "report.md"), []byte("Research findings.\n"), 0600); err != nil {
		t.Fatal(err)
	}

	if code, output, stderr := f.run("signal", "done", "Research complete", "--report", "report.md"); code != 0 {
		t.Fatalf("Research done Signal failed in a Greenhouse full-pipeline Project: code=%d output=%s stderr=%s", code, output, stderr)
	}
	task, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil || task.State != store.StateReported {
		t.Fatalf("Research state = %s, err=%v; want reported", task.State, err)
	}
	report, err := os.ReadFile(filepath.Join(f.home, "projects", f.project.Name, "tasks", "t1", "report.md"))
	if err != nil || string(report) != "Research findings.\n" {
		t.Fatalf("stored Research Report = %q, err=%v", report, err)
	}
}

func TestResearchDoneSignalCopiesExplicitIgnoredAttachments(t *testing.T) {
	f := newPRMergeFixture(t, "local", store.StateWorking)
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
	f := newPRMergeFixture(t, "local", store.StateWorking)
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

func TestClosedPRInvalidObservationSupersedesClosedDecision(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateDone)
	defer f.db.Close()
	ctx := context.Background()
	if err := f.db.UpdateTaskMerge(ctx, f.task.ID, "https://github.com/acme/shop/pull/41", ""); err != nil {
		t.Fatal(err)
	}
	task, err := f.db.Task(ctx, f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.RecordPRObservation(ctx, store.PRObservation{ProjectID: f.project.ID, TaskID: task.ID, PRURL: task.PRURL, State: "CLOSED", HeadSHA: f.headSHA}, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
	if err := raiseClosedPRDecision(ctx, f.db, f.project, task, task.PRURL); err != nil {
		t.Fatal(err)
	}
	if err := raiseInvalidPRDecision(ctx, f.db, f.project, task); err != nil {
		t.Fatal(err)
	}
	if err := raiseClosedPRDecision(ctx, f.db, f.project, task, task.PRURL); err != nil {
		t.Fatal(err)
	}
	pending, err := f.db.Decisions(ctx, f.project.ID, true)
	if err != nil || len(pending) != 1 || !strings.Contains(pending[0].Origin, "invalid:") {
		t.Fatalf("conflicting PR Decisions: %#v %v", pending, err)
	}
}

func TestExistingMergeOnlyOrphanDecisionBecomesObsolete(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateDone)
	defer f.db.Close()
	ctx := context.Background()
	gitTest(t, f.repo, "branch", "posse/t1-orphan", "main")
	decision, err := f.db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: f.project.ID, TaskID: f.task.ID, Kind: "orphan", Origin: "orphan:posse/t1-orphan", Question: "Open a Task from this Orphan?", Options: []string{"open-task", "discard"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.obsoleteEmptyOrphans(ctx, f.db, f.project); err != nil {
		t.Fatal(err)
	}
	pending, err := f.db.Decisions(ctx, f.project.ID, true)
	if err != nil || len(pending) != 0 {
		t.Fatalf("merge-only Orphan still pending: %#v %v", pending, err)
	}
	saved, err := f.db.Decision(ctx, f.project.ID, decision.ID)
	if err != nil || saved.ObsoleteAt == 0 {
		t.Fatalf("Decision not marked obsolete: %#v %v", saved, err)
	}
}

func TestMergeOnlyOrphanDoesNotAskUser(t *testing.T) {
	f := newPRMergeFixture(t, "pr", store.StateDone)
	defer f.db.Close()
	ctx := context.Background()
	gitTest(t, f.repo, "merge", "--no-ff", "--no-edit", "posse/t1")
	if err := os.WriteFile(filepath.Join(f.repo, "upstream.txt"), []byte("upstream"), 0600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.repo, "add", "upstream.txt")
	gitTest(t, f.repo, "commit", "-m", "upstream")
	gitTest(t, f.worktree, "merge", "--no-edit", "main")
	if err := snapshotUnmergedMemberWork(ctx, f.db, f.project, f.task, ""); err != nil {
		t.Fatal(err)
	}
	decisions, err := f.db.Decisions(ctx, f.project.ID, true)
	if err != nil || len(decisions) != 0 {
		t.Fatalf("merge-only Orphan: %#v %v", decisions, err)
	}
}
