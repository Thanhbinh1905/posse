package app

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func handoffClaimFixture(t *testing.T) (string, string, store.Project, *store.DB) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	return home, repo, project, db
}

func runHandoffWatch(t *testing.T, home, repo, destination, timeout string) (int, string) {
	t.Helper()
	t.Chdir(repo)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{ServerStartedAt: "server-generation-1", Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "claude", AgentStatus: "idle"}}}
	return runCLI(t, testService(home, fake), "watch", "--json", "--quiet-routine", "--handoff", "--destination", destination, "--timeout", timeout)
}

func TestHandoffWatchSkipsRejectedBatchAcknowledgedLater(t *testing.T) {
	ctx := context.Background()
	home, repo, project, db := handoffClaimFixture(t)
	const destination = "claude:lead-session"
	staleID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "needs_decision", Summary: "rejected then acknowledged"})
	if err != nil {
		t.Fatal(err)
	}
	delivery, claimed, err := db.ClaimNoticeDelivery(ctx, project.ID, []int64{staleID}, destination, "server-generation-1", "old-owner", currentTime(), 60000)
	if err != nil || !claimed {
		t.Fatalf("claim = %#v, %v, %v", delivery, claimed, err)
	}
	if err := db.ResolveNoticeDelivery(ctx, project.ID, delivery.DeliveryID, "old-owner", "rejected", currentTime()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AckNotices(ctx, project.ID, []string{fmt.Sprint(staleID)}); err != nil {
		t.Fatal(err)
	}
	freshID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "fresh batch"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	code, output := runHandoffWatch(t, home, repo, destination, "10000")
	if code != 0 || !strings.Contains(output, fmt.Sprintf(`"id":%d`, freshID)) || strings.Contains(output, fmt.Sprintf(`"id":%d`, staleID)) {
		t.Fatalf("handoff Watch did not deliver the fresh batch: code=%d output=%s", code, output)
	}
}

func TestHandoffWatchRetriesRepeatedClaimContention(t *testing.T) {
	ctx := context.Background()
	home, repo, project, db := handoffClaimFixture(t)
	const races = 4
	var contended []int64
	for i := 0; i < races; i++ {
		id, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: fmt.Sprintf("acknowledged concurrently %d", i)})
		if err != nil {
			t.Fatal(err)
		}
		contended = append(contended, id)
	}
	realID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "real batch"})
	if err != nil {
		t.Fatal(err)
	}
	attempts := 0
	watchBeforeHandoffClaim = func(ids []int64) {
		attempts++
		if attempts > races {
			return
		}
		if _, err := db.AckNotices(ctx, project.ID, []string{fmt.Sprint(ids[0])}); err != nil {
			t.Errorf("concurrent ack: %v", err)
		}
	}
	t.Cleanup(func() {
		watchBeforeHandoffClaim = nil
		_ = db.Close()
	})

	code, output := runHandoffWatch(t, home, repo, "claude:lead-session", "10000")
	if code != 0 || !strings.Contains(output, fmt.Sprintf(`"id":%d`, realID)) || strings.Contains(output, "watch_state_changed") {
		t.Fatalf("handoff Watch exited under claim contention: code=%d output=%s", code, output)
	}
	for _, id := range contended {
		if strings.Contains(output, fmt.Sprintf(`"id":%d`, id)) {
			t.Fatalf("batch included concurrently acknowledged Notice %d: %s", id, output)
		}
	}
	if attempts != races+1 {
		t.Fatalf("claim attempts = %d, want %d", attempts, races+1)
	}
}

func TestHandoffWatchTimesOutUnderPersistentClaimContention(t *testing.T) {
	ctx := context.Background()
	home, repo, project, db := handoffClaimFixture(t)
	if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "first"}); err != nil {
		t.Fatal(err)
	}
	attempts := 0
	watchBeforeHandoffClaim = func(ids []int64) {
		attempts++
		if attempts > 10 {
			return
		}
		if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: fmt.Sprintf("next %d", attempts)}); err != nil {
			t.Errorf("create Notice: %v", err)
		}
		if _, err := db.AckNotices(ctx, project.ID, []string{fmt.Sprint(ids[0])}); err != nil {
			t.Errorf("concurrent ack: %v", err)
		}
	}
	t.Cleanup(func() {
		watchBeforeHandoffClaim = nil
		_ = db.Close()
	})

	started := time.Now()
	code, output := runHandoffWatch(t, home, repo, "claude:lead-session", "300")
	if elapsed := time.Since(started); code != 0 || !strings.Contains(output, `"state":"timeout"`) || elapsed > 3*time.Second {
		t.Fatalf("handoff Watch ignored --timeout under claim contention: code=%d elapsed=%s output=%s", code, elapsed, output)
	}
}
