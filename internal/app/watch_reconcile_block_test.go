package app

import (
	"bytes"
	"context"

	"fmt"
	"os"
	"path/filepath"

	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestQueuedTaskWaitReasonNamesTheRealBlocker(t *testing.T) {
	fixture := newStartFixture(t)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	cfg, err := config.Load(fixture.home, fixture.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Defaults.MaxWorkers = 2
	queuedID, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "Queued", ShortName: "queued", State: store.StateQueued})
	if err != nil {
		t.Fatal(err)
	}
	queued, err := db.TaskByID(ctx, fixture.project.ID, queuedID)
	if err != nil {
		t.Fatal(err)
	}
	reason := func() string {
		t.Helper()
		reason, err := queuedTaskWaitReason(ctx, db, fixture.project, queued, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return reason
	}

	if got := reason(); got != "waiting for admission: 2 of 2 Worker slots are free" {
		t.Fatalf("unblocked free-slot wait_reason = %q", got)
	}
	for seq := 3; seq <= 4; seq++ {
		if _, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: seq, Type: "change", Title: "Busy", ShortName: "busy", State: store.StateActive}); err != nil {
			t.Fatal(err)
		}
	}
	if got := reason(); got != "waiting for a Worker slot: 2 in use (max_workers=2)" {
		t.Fatalf("full wait_reason = %q", got)
	}
}

// A refill that admits one queued Task and then fails to start the next did
// let the queue move, so the watch must not report admission as blocked.
func TestWatchRefillFailingAfterFirstAdmissionRecordsNoReconcileBlock(t *testing.T) {
	fixture := newStartFixture(t)
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("max_workers = 2\ndelivery = \"local\"\n\n[profiles.claude]\nharness = \"claude\"\n\n[dispatch]\ndefault = \"claude\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	var active []int64
	for seq := 1; seq <= 2; seq++ {
		id, err := db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: seq, Type: "change", Title: "Busy", ShortName: "busy", State: store.StateActive})
		if err != nil {
			t.Fatal(err)
		}
		active = append(active, id)
	}
	for _, name := range []string{"first-queued", "second-queued"} {
		output := &bytes.Buffer{}
		cli := fixture.service.CLI()
		cli.Out, cli.ErrOut = output, output
		if code := cli.Run([]string{"start", "--brief", fixture.brief, "--name", name, "--queue"}); code != 0 {
			t.Fatalf("queue %s exit=%d output=%s", name, code, output.String())
		}
	}
	for _, id := range active {
		if err := declareForTest(ctx, db, id, "failed"); err != nil {
			t.Fatal(err)
		}
	}
	fixture.fake.ErrorQueue["workspace.create"] = []error{nil, &herdr.Error{Code: "internal_error", Message: "workspace rejected"}}

	project, err := db.ProjectByID(ctx, fixture.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, blocked, err := fixture.service.prepareProjectWatchObservation(ctx, db, project)
	if err == nil {
		t.Fatal("the failed second start was not reported")
	}
	if first, taskErr := db.Task(ctx, fixture.project.ID, "t3"); taskErr != nil || first.State == store.StateQueued {
		t.Fatalf("first queued Task was not admitted: task=%+v err=%v", first, taskErr)
	}
	if blocked != nil {
		t.Fatalf("a refill that admitted t3 reported a reconcile block: %v", blocked)
	}
}

func (fixture *prMergeFixture) watchPass() (int, string, string) {
	fixture.output.Reset()
	fixture.errOut.Reset()
	ctx := &axi.Context{Context: context.Background(), Out: &fixture.output, ErrOut: &fixture.errOut}
	if _, err := fixture.service.watchProjectPass(ctx, fixture.db, fixture.project, &watchPassState{}); err != nil {
		fmt.Fprintln(&fixture.errOut, err)
		return 1, fixture.output.String(), fixture.errOut.String()
	}
	return 0, fixture.output.String(), fixture.errOut.String()
}
