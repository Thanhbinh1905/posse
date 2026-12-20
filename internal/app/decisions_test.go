package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestMergeReadyNoticeRaisesDecisionWhileTaskIsDone(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", stateDone)
	ctx := context.Background()
	fixture.task.PRURL = "https://github.com/acme/shop/pull/17"
	fixture.task.GatedSHA = fixture.headSHA
	if err := fixture.db.UpdateTaskMerge(ctx, fixture.task.ID, fixture.task.PRURL, ""); err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.SetTaskGatedSHA(ctx, fixture.task.ID, fixture.headSHA); err != nil {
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
