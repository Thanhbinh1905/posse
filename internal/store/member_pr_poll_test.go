package store

import (
	"context"
	"strings"
	"testing"
)

func TestPRPollFailureNoticeUpdatesAndRecoversOnce(t *testing.T) {
	ctx := context.Background()
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", t.TempDir(), "main")
	if err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := db.RecordPRPoll(ctx, project.ID, int64(attempt), "forge timed out"); err != nil {
			t.Fatal(err)
		}
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil || countKind(notices, "pr_watch_failing") != 1 {
		t.Fatalf("persistent project poll failure did not create one Notice: %#v, %v", notices, err)
	}
	failureID := notices[0].ID
	if _, err := db.ExecContext(ctx, `UPDATE notices SET acked_at=? WHERE id=?`, 4, failureID); err != nil {
		t.Fatal(err)
	}
	for attempt := 4; attempt <= 6; attempt++ {
		if _, err := db.RecordPRPoll(ctx, project.ID, int64(attempt), "connection reset"); err != nil {
			t.Fatal(err)
		}
	}
	notices, err = db.Notices(ctx, project.ID, false)
	if err != nil || countKind(notices, "pr_watch_failing") != 1 || notices[0].ID != failureID || !strings.Contains(notices[0].DataJSON, "connection reset") {
		t.Fatalf("persistent project failure did not update its Notice in place: %#v, %v", notices, err)
	}
	if _, err := db.RecordPRPoll(ctx, project.ID, 8, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := db.RecordPRPoll(ctx, project.ID, 9, ""); err != nil {
		t.Fatal(err)
	}
	notices, err = db.Notices(ctx, project.ID, false)
	if err != nil || countKind(notices, "pr_watch_recovered") != 1 || countKind(notices, "pr_watch_failing") != 1 {
		t.Fatalf("successful poll did not create exactly one recovery Notice: %#v, %v", notices, err)
	}
	for _, notice := range notices {
		if notice.ID == failureID && notice.AckedAt == 0 {
			t.Fatalf("recovered project failure Notice is still active: %#v", notice)
		}
	}
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := db.RecordPRPoll(ctx, project.ID, int64(attempt+9), "new outage"); err != nil {
			t.Fatal(err)
		}
	}
	notices, err = db.Notices(ctx, project.ID, false)
	if err != nil || countKind(notices, "pr_watch_failing") != 2 || countKind(notices, "pr_watch_recovered") != 1 {
		t.Fatalf("new project outage did not start a distinct episode: %#v, %v", notices, err)
	}
}
