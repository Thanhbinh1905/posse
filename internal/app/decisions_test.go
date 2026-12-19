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
)

func TestMergeReadyNoticeRaisesDecisionWhileTaskIsDone(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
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
	service := testService(fixture.home, herdr.NewFake())
	for range 2 {
		if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
			t.Fatal(err)
		}
	}
	decisions, err := fixture.db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "merge" {
		t.Fatalf("merge Decision = %#v, %v", decisions, err)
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
	fixture := newPRMergeFixture(t, "pr", stateDone)
	ctx := context.Background()
	fixture.task.PRURL = "https://github.com/acme/shop/pull/17"
	fixture.task.GatedSHA = fixture.headSHA
	briefPath := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	briefData := []byte("---\ntype: change\ntitle: E2E Brief title\ndone_when: commit exists\nautonomy: { merge: ask }\n---\nE2E intent\n")
	plan, err := store.Resolve(store.Request{
		Brief:     store.Select("brief", briefPath, briefData),
		Execution: store.Execution{Mode: "sandbox", Scope: "repo", Base: "main", Target: "main"},
		Launch:    store.Launch{ProfileName: "claude", Profile: config.Profile{Kind: "claude"}},
		Delivery:  "pr",
		Autonomy:  config.Autonomy{Review: "ask", Merge: "auto"}, ConfigSources: []string{"test"},
		Paths:       store.Paths{Scratch: filepath.Join(fixture.home, "scratch", "shop", "{task}"), Output: filepath.Join(fixture.home, "projects", "shop", "tasks", "{task}")},
		MergeMethod: "squash",
	})
	if err != nil {
		t.Fatal(err)
	}
	plan.Review = "quick"
	encoded, err := plan.Bind("t1").Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET pr_url=?,gated_sha=?,autonomy_land='auto',plan_json=?,plan_revision=1 WHERE id=?`, fixture.task.PRURL, fixture.headSHA, encoded, fixture.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.RecordPRObservation(ctx, store.PRObservation{
		ProjectID: fixture.project.ID, TaskID: fixture.task.ID, PRURL: fixture.task.PRURL,
		HeadSHA: fixture.headSHA, State: "OPEN", Checks: `{"state":"SUCCESS"}`,
		Review: "APPROVED", Mergeable: "MERGEABLE",
	}, store.PRObservationEffect{}, fixture.task); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.home, "projects", "shop", "config.toml"), []byte("[autonomy]\nmerge = \"auto\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(fixture.home, herdr.NewFake())
	if err := service.raiseMergeReady(ctx, fixture.db, fixture.project); err != nil {
		t.Fatal(err)
	}
	notices, err := fixture.db.Notices(ctx, fixture.project.ID, false)
	if err != nil || countNoticeKind(notices, "merge_ready") != 1 {
		t.Fatalf("merge_ready Notices = %#v, %v", notices, err)
	}
	if err := service.raiseNoticeDecisions(ctx, fixture.db, fixture.project); err != nil {
		t.Fatal(err)
	}
	decisions, err := fixture.db.Decisions(ctx, fixture.project.ID, true)
	if err != nil || len(decisions) != 1 || decisions[0].Kind != "merge" {
		t.Fatalf("brief-capped merge Decision = %#v, %v", decisions, err)
	}
}

func TestDecideThroughCLIWithUserOnlyBoundary(t *testing.T) {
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
	if err := declareForTest(context.Background(), db, id, "working"); err != nil {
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
	raise := func(origin string) string {
		t.Helper()
		decision, err := db.RaiseDecision(context.Background(), store.DecisionRequest{ProjectID: project.ID, TaskID: id, Origin: origin, Kind: "discard", Question: "Discard t1?", Options: []string{"approve", "keep"}})
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(decision.ID)
	}
	decisionID := raise("discard:1")
	if got := run(1, "decide", decisionID, "keep"); !strings.Contains(got, "user_only") {
		t.Fatal(got)
	}
	if got := run(1, "decide", decisionID, "wrong", "--user-approved", "User says keep"); !strings.Contains(got, "usage") {
		t.Fatal(got)
	}
	if got := run(1, "decide", decisionID, "keep", "--user-approved", "<User's words>"); !strings.Contains(got, "user_only") {
		t.Fatal(got)
	}
	if got := run(0, "decide", decisionID, "keep", "--user-approved", "User says keep"); !strings.Contains(got, "User says keep") {
		t.Fatal(got)
	}
	if got := run(1, "decide", decisionID, "approve", "--user-approved", "User changed mind"); !strings.Contains(got, "already answered") {
		t.Fatal(got)
	}
	if got := run(0, "status"); !strings.Contains(got, "decisions: []") {
		t.Fatal(got)
	}
	shellID := raise("discard:2")
	t.Setenv("HERDR_PANE_ID", "")
	if got := run(0, "decide", shellID, "keep"); !strings.Contains(got, "user_quote: keep") {
		t.Fatal(got)
	}
}
