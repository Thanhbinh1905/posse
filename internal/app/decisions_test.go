package app

import (
	"bytes"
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

func TestWorkerExitedNoticePastCursorStillRaisesDecision(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	db, err := store.Open(filepath.Join(root, "home"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "completed Worker", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NextTaskLaunch(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}} {
		if err := db.Transition(ctx, taskID, transition.from, transition.to, transition.source, "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	noticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: taskID, Kind: "worker_exited", Summary: "Worker exited after reporting done"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AdvanceDecisionNoticeCursor(ctx, project.ID, noticeID); err != nil {
		t.Fatal(err)
	}
	service := testService(filepath.Join(root, "home"), herdr.NewFake())
	for range 2 {
		if err := service.raiseNoticeDecisions(ctx, db, project); err != nil {
			t.Fatal(err)
		}
	}
	decisions, err := db.Decisions(ctx, project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "worker_exited" || strings.Join(decisions[0].Options, ",") != "relaunch,discard" {
		t.Fatalf("backfilled worker_exited Decision = %#v, %v", decisions, err)
	}
}

func TestReviewCapReconcileReusesPendingDecisionAfterFinalFixGrant(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	ctx := context.Background()
	if err := createReviewCapNotice(ctx, fixture.db, fixture.project, fixture.task, reviewCapBinding{Head: fixture.headSHA}, 1, 1); err != nil {
		t.Fatal(err)
	}
	service := testService(fixture.home, herdr.NewFake())
	if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
		t.Fatal(err)
	}
	decisions, err := fixture.db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 {
		t.Fatalf("initial review_cap Decision = %#v, %v", decisions, err)
	}
	decisionID := decisions[0].ID
	grantDecision, err := fixture.db.RaiseDecision(ctx, store.DecisionRequest{ProjectID: fixture.project.ID, TaskID: fixture.task.ID, Origin: "review-cap:prior", Kind: "review_cap", Question: "Prior review cap?", Options: []string{"accept-head", "rethink", "discard"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.RecordReviewCapGrant(ctx, store.ReviewCapGrant{TaskID: fixture.task.ID, DecisionID: grantDecision.ID, Round: 2, ResultJSON: `{}`}); err != nil {
		t.Fatal(err)
	}
	if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
		t.Fatalf("reconcile after final-fix grant: %v", err)
	}
	decisions, err = fixture.db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].ID != decisionID || strings.Join(decisions[0].Options, ",") != "accept-head,rethink,discard" {
		t.Fatalf("pending review_cap Decision = %#v, %v", decisions, err)
	}
}

func TestTornDownReviewCapNoticesAreExcludedFromReconciliation(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	ctx := context.Background()
	if _, err := fixture.db.CreateNotice(ctx, store.Notice{ProjectID: fixture.project.ID, TaskID: fixture.task.ID, Kind: "review_cap_reached", Summary: "stale cap"}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state='torn-down' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	notices, err := fixture.db.ReviewCapNotices(ctx, fixture.project.ID)
	if err != nil || len(notices) != 0 {
		t.Fatalf("torn-down Review cap notices = %#v, %v; want none", notices, err)
	}
}

func TestReviewCapNoticeIsRecreatedWhenHeadReturns(t *testing.T) {
	fixture := newPRMergeFixture(t, "local", store.StateWorking)
	ctx := context.Background()
	service := testService(fixture.home, herdr.NewFake())
	for _, head := range []string{fixture.headSHA, strings.Repeat("a", 40), fixture.headSHA} {
		if err := createReviewCapNotice(ctx, fixture.db, fixture.project, fixture.task, reviewCapBinding{Head: head}, 1, 1); err != nil {
			t.Fatal(err)
		}
		if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
			t.Fatal(err)
		}
	}
	var noticeCount int
	if err := fixture.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notices WHERE task_id=? AND kind='review_cap_reached'`, fixture.task.ID).Scan(&noticeCount); err != nil {
		t.Fatal(err)
	}
	if noticeCount != 3 {
		t.Fatalf("returned cap head notices=%d, want 3", noticeCount)
	}
}

func TestMergeReadyNoticeRaisesDecisionWhileTaskIsDone(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	ctx := context.Background()
	fixture.task.PRURL = "https://github.com/acme/shop/pull/17"
	fixture.task.GatedSHA = fixture.headSHA
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET pr_url=?,gated_sha=? WHERE id=?`, fixture.task.PRURL, fixture.headSHA, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.RecordPRObservation(ctx, store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: fixture.task.ID, PRURL: fixture.task.PRURL,
		HeadSHA: fixture.headSHA, State: "OPEN", Checks: `{"state":"SUCCESS"}`,
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}, store.PRObservationEffect{}, fixture.task); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.CreateNotice(ctx, store.Notice{ProjectID: fixture.project.ID, TaskID: fixture.task.ID, Kind: "merge_ready", Summary: "PR checks are ready"}); err != nil {
		t.Fatal(err)
	}
	service := testService(fixture.home, herdr.NewFake())
	for range 2 {
		if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
			t.Fatal(err)
		}
	}
	decisions, err := fixture.db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "merge_ready" {
		t.Fatalf("merge_ready Decision = %#v, %v", decisions, err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "projects", "shop", "config.toml"), []byte("[autonomy]\nmerge = \"auto\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET autonomy_land='auto' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
		t.Fatal(err)
	}
	all, err := fixture.db.Decisions(ctx, fixture.project.ID, false)
	if err != nil || len(all) != 1 || all[0].ObsoleteAt == 0 || !strings.Contains(all[0].ObsoleteReason, "grant") {
		t.Fatalf("merge Decision after grant: %#v, %v", all, err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "projects", "shop", "config.toml"), []byte("[autonomy]\nmerge = \"ask\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET autonomy_land='ask' WHERE id=?`, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
		t.Fatal(err)
	}
	pending, err := fixture.db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(pending) != 1 || pending[0].ID != all[0].ID {
		t.Fatalf("merge Decision after grant revocation = %#v, %v; want the original pending Decision", pending, err)
	}
}

func TestMergeReadyNoticeRaisesDecisionForBriefCappedTask(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateDone)
	ctx := context.Background()
	fixture.task.PRURL = "https://github.com/acme/shop/pull/17"
	fixture.task.GatedSHA = fixture.headSHA
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	briefData := []byte("---\ntype: change\ntitle: E2E Brief title\ndone_when: commit exists\nautonomy: { merge: ask }\n---\nE2E intent\n")
	plan, err := taskplan.Resolve(taskplan.Request{
		Brief:     taskplan.Select("brief", briefPath, briefData),
		Execution: taskplan.Execution{Mode: "sandbox", Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "claude", Profile: config.Profile{Kind: "claude"}},
		Review:    "quick", ReviewProvider: "builtin", Delivery: "pr",
		Autonomy: config.Autonomy{Review: "ask", Merge: "auto"}, ConfigSources: []string{"test"},
		Paths:       taskplan.Paths{Scratch: filepath.Join(fixture.home, "scratch", "shop", "{task}"), Output: filepath.Join(fixture.home, "projects", "shop", "tasks", "{task}")},
		MergeMethod: "squash",
	})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := plan.Bind("t1").Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET pr_url=?,gated_sha=?,autonomy_land='auto',plan_json=?,plan_revision=1 WHERE id=?`, fixture.task.PRURL, fixture.headSHA, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `INSERT INTO task_plan_revisions(task_id,revision,plan_json) VALUES(?,1,?)`, fixture.task.ID, encoded); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.RecordPRObservation(ctx, store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: fixture.task.ID, PRURL: fixture.task.PRURL,
		HeadSHA: fixture.headSHA, State: "OPEN", Checks: `{"state":"SUCCESS"}`,
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}, store.PRObservationEffect{}, fixture.task); err != nil {
		t.Fatal(err)
	}
	noticeID, err := fixture.db.CreateNotice(ctx, store.Notice{ProjectID: fixture.project.ID, TaskID: fixture.task.ID, Kind: "merge_ready", Summary: "PR checks are ready"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.AdvanceDecisionNoticeCursor(ctx, fixture.project.ID, noticeID); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "projects", "shop", "config.toml"), []byte("[autonomy]\nmerge = \"auto\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(fixture.home, herdr.NewFake())
	if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
		t.Fatal(err)
	}
	decisions, err := fixture.db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "merge_ready" {
		t.Fatalf("brief-capped merge_ready Decision = %#v, %v", decisions, err)
	}
}

func TestLegacyWorkerExitedNoticeDoesNotAttachToLaterLaunch(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	db, err := store.Open(filepath.Join(root, "home"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "relaunched Worker", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.NextTaskLaunch(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	for _, transition := range []struct {
		from, to store.State
		source   string
	}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}} {
		if err := db.Transition(ctx, taskID, transition.from, transition.to, transition.source, "first launch"); err != nil {
			t.Fatal(err)
		}
	}
	noticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: taskID, Kind: "worker_exited", Summary: "legacy exit notice"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AdvanceDecisionNoticeCursor(ctx, project.ID, noticeID); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateDone, store.StateWorking, "lead", "Worker relaunched"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.NextTaskLaunch(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, taskID, store.StateWorking, store.StateDone, "worker", "second launch completed"); err != nil {
		t.Fatal(err)
	}
	service := testService(filepath.Join(root, "home"), herdr.NewFake())
	if err := service.raiseNoticeDecisions(ctx, db, project); err != nil {
		t.Fatal(err)
	}
	decisions, err := db.Decisions(ctx, project.ID, true)
	if err != nil || len(decisions) != 0 {
		t.Fatalf("legacy worker_exited Notice created a Decision for the wrong launch: %#v %v", decisions, err)
	}
}

func TestAskAndDecideThroughCLIWithUserOnlyBoundary(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "home")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "change", Title: "Fix things", MergeMode: "local", AutonomyMerge: "ask", PaneID: "w1:p2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), id, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	cli := service.CLI()
	out, errOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli.Out, cli.ErrOut = out, errOut
	t.Chdir(repo)
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	run := func(want int, args ...string) string {
		t.Helper()
		out.Reset()
		errOut.Reset()
		code := cli.Run(args)
		result := out.String() + errOut.String()
		if code != want {
			t.Fatalf("%v: code=%d want=%d output=%s", args, code, want, result)
		}
		return result
	}
	if got := run(0, "ask", "t1", "Should we retry?", "--option", "retry", "--option=wait"); !strings.Contains(got, "Should we retry?") {
		t.Fatal(got)
	}
	items, err := db.Decisions(context.Background(), project.ID, true)
	if err != nil || len(items) != 1 {
		t.Fatalf("Decisions: %#v %v", items, err)
	}
	decisionID := fmt.Sprint(items[0].ID)
	if got := run(1, "decide", decisionID, "retry"); !strings.Contains(got, "user_only") {
		t.Fatal(got)
	}
	if got := run(1, "decide", decisionID, "wrong", "--user-approved", "User says retry"); !strings.Contains(got, "decision_refused") {
		t.Fatal(got)
	}
	if got := run(1, "decide", decisionID, "retry", "--user-approved", "<User's words>"); !strings.Contains(got, "user_approval_placeholder") {
		t.Fatal(got)
	}
	if got := run(0, "decide", decisionID, "retry", "--user-approved", "User says retry"); !strings.Contains(got, "User says retry") {
		t.Fatal(got)
	}
	if got := run(1, "decide", decisionID, "wait", "--user-approved", "User changed mind"); !strings.Contains(got, "already answered") {
		t.Fatal(got)
	}
	if got := run(0, "decisions", "--all"); !strings.Contains(got, "User says retry") {
		t.Fatal(got)
	}
	if got := run(0, "decisions"); !strings.Contains(got, "decisions: []") {
		t.Fatal(got)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	if got := run(1, "decide", decisionID, "wait"); !strings.Contains(got, "worker_forbidden") {
		t.Fatal(got)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if got := run(0, "ask", "t1", "One more?", "--option", "yes", "--option", "no"); !strings.Contains(got, "One more?") {
		t.Fatal(got)
	}
	t.Setenv("HERDR_PANE_ID", "")
	items, err = db.Decisions(context.Background(), project.ID, true)
	if err != nil || len(items) != 1 {
		t.Fatalf("pending: %#v %v", items, err)
	}
	if got := run(0, "decide", fmt.Sprint(items[0].ID), "yes"); !strings.Contains(got, "yes") {
		t.Fatal(got)
	}
}

func TestNoticeSourcesRaiseDecisionsOnce(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "home")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	create := func(seq int, kind string, state store.State, reviewOf int64) store.Task {
		t.Helper()
		id, err := db.CreateTask(ctx, project.ID, store.Task{Seq: seq, Type: kind, ReviewsTaskID: reviewOf, Title: fmt.Sprintf("Task %d", seq), MergeMode: "local", AutonomyMerge: "ask", AutonomyReview: "ask"})
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Transition(ctx, id, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
			t.Fatal(err)
		}
		if state == store.StateLost {
			if err := db.Transition(ctx, id, store.StateWorking, state, "cli", "lost"); err != nil {
				t.Fatal(err)
			}
		} else if state == store.StateFailed {
			if err := db.Transition(ctx, id, store.StateWorking, state, "worker", "failed"); err != nil {
				t.Fatal(err)
			}
		} else if state == store.StateDone {
			if err := db.Transition(ctx, id, store.StateWorking, state, "worker", "done"); err != nil {
				t.Fatal(err)
			}
		} else if state == store.StateMerging {
			if err := db.Transition(ctx, id, store.StateWorking, store.StateDone, "worker", "done"); err != nil {
				t.Fatal(err)
			}
			if err := db.Transition(ctx, id, store.StateDone, state, "cli", "merging"); err != nil {
				t.Fatal(err)
			}
		} else if state == store.StateReported {
			if err := db.Transition(ctx, id, store.StateWorking, store.StateDone, "worker", "done"); err != nil {
				t.Fatal(err)
			}
			if err := db.Transition(ctx, id, store.StateDone, state, "cli", "reported"); err != nil {
				t.Fatal(err)
			}
		}
		task, err := db.TaskByID(ctx, project.ID, id)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	change := create(1, "change", store.StateMerging, 0)
	lost := create(2, "change", store.StateLost, 0)
	failed := create(3, "change", store.StateFailed, 0)
	review := create(4, "review", store.StateReported, change.ID)
	findings := create(5, "change", store.StateWorking, 0)
	workerExited := create(6, "change", store.StateDone, 0)
	if _, err := db.NextTaskLaunch(ctx, workerExited.ID); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, findings.ID, store.StateWorking, store.StateNeedsDecision, "worker", "Review findings"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "projects", project.Name, "tasks", "t5", "findings.toon")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("findings"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, item := range []struct {
		task store.Task
		kind string
	}{{change, "merge_ready"}, {lost, "task_lost"}, {failed, "task_failed"}, {review, "task_done"}, {findings, "needs_decision"}, {workerExited, "worker_exited"}} {
		if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: item.task.ID, Kind: item.kind, Summary: item.task.Title}); err != nil {
			t.Fatal(err)
		}
	}
	// This change task_done Notice produces no Decision, including after ack.
	ignoredID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: change.ID, Kind: "task_done", Summary: "Change Task done"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.AckNotices(ctx, project.ID, []string{fmt.Sprint(ignoredID)}); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	if err := service.raiseNoticeDecisions(ctx, db, project); err != nil {
		t.Fatal(err)
	}
	greenhouseNoticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: failed.ID, Kind: "needs_decision", Summary: "Greenhouse review failed at head-a", DataJSON: `{"repo":"shop","head":"head-a"}`})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AdvanceDecisionNoticeCursor(ctx, project.ID, greenhouseNoticeID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := service.raiseNoticeDecisions(ctx, db, project); err != nil {
			t.Fatal(err)
		}
	}
	items, err := db.Decisions(ctx, project.ID, true)
	// A Worker's needs_decision Notice with findings raises no Decision itself.
	if err != nil || len(items) != 6 {
		t.Fatalf("raised Decisions: %#v %v", items, err)
	}
	// Neither Task holds a Sandbox and both ran before, so relaunch is not offered.
	want := [][]string{{"merge", "wait", "discard"}, {"discard"}, {"discard"}, {"accept", "request-changes", "ignore"}, {"relaunch", "discard"}, {"retry", "stop"}}
	wantKinds := []string{"merge_ready", "recovery", "recovery", "review", "worker_exited", "worker_question"}
	for i, d := range items {
		if d.Kind != wantKinds[i] || !strings.HasPrefix(d.Origin, "notice:") {
			t.Fatalf("Decision origin or kind not recorded explicitly: %#v", d)
		}
		if strings.Join(d.Options, ",") != strings.Join(want[i], ",") {
			t.Fatalf("options for %s: %#v", d.Origin, d.Options)
		}
	}
	// All five Notices were evaluated, including the non-Decision kinds. A
	// second pass must not fetch historical Notices or load their Tasks.
	unseen, err := db.DecisionSourceNotices(ctx, project.ID)
	if err != nil || len(unseen) != 0 {
		t.Fatalf("rescanned evaluated Notices: %#v %v", unseen, err)
	}
	if err := db.Transition(ctx, change.ID, store.StateMerging, store.StateMerged, "cli", "merged"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, lost.ID, store.StateLost, store.StateWorking, "cli", "relaunched"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, failed.ID, store.StateFailed, store.StateTornDown, "user", "discarded"); err == nil {
		t.Fatal("discard without approval unexpectedly succeeded")
	}
	if err := db.Transition(ctx, workerExited.ID, store.StateDone, store.StateWorking, "lead", "Worker relaunched"); err != nil {
		t.Fatal(err)
	}
	if err := service.raiseNoticeDecisions(ctx, db, project); err != nil {
		t.Fatal(err)
	}
	pending, err := db.Decisions(ctx, project.ID, true)
	if err != nil || len(pending) != 3 {
		t.Fatalf("resolved Decisions stayed pending: %#v %v", pending, err)
	}
	all, err := db.Decisions(ctx, project.ID, false)
	if err != nil || all[0].ObsoleteReason != "Task left merge-ready state" || all[1].ObsoleteReason != "Task no longer failed or lost" || all[0].Answer != "" {
		t.Fatalf("resolved Decisions were not marked obsolete: %#v %v", all, err)
	}
	// Repeated failure Notices still produce at most one pending recovery
	// Decision for this Task.
	for i := 0; i < 2; i++ {
		if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: failed.ID, Kind: "task_failed", Summary: "Repeated failure"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := service.raiseNoticeDecisions(ctx, db, project); err != nil {
		t.Fatal(err)
	}
	pending, err = db.Decisions(ctx, project.ID, true)
	if err != nil || len(pending) != 3 {
		t.Fatalf("repeated failure duplicated pending recovery Decision: %#v %v", pending, err)
	}
	if err := db.TransitionWithApproval(ctx, failed.ID, store.StateFailed, store.StateTornDown, "user", "discarded", "discard", "User requested discard"); err != nil {
		t.Fatal(err)
	}
	if err := service.raiseNoticeDecisions(ctx, db, project); err != nil {
		t.Fatal(err)
	}
	pending, err = db.Decisions(ctx, project.ID, true)
	if err != nil || len(pending) != 1 || pending[0].Kind != "review" || pending[0].TaskID != review.ID {
		t.Fatalf("unexpected pending Decisions after teardown: %#v %v", pending, err)
	}
}
