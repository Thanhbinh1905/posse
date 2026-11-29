package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestNoticeDeliveryUncertaintyWarningStaysBounded(t *testing.T) {
	ids := make([]int64, 5000)
	for i := range ids {
		ids[i] = int64(i + 1)
	}
	delivery := store.NoticeDelivery{
		DeliveryID:  "receipt-123",
		BatchID:     "batch-456",
		Destination: "pi:lead-session",
		NoticeIDs:   ids,
	}
	result := noticeDeliveryUncertaintyResult(delivery, "the session receipt could not be inspected")
	var warning string
	var structuredIDs []int64
	for _, field := range result {
		switch field.Key {
		case "warning":
			warning, _ = field.Value.(string)
		case "delivery":
			row, _ := field.Value.(axi.Object)
			for _, rowField := range row {
				if rowField.Key == "notice_ids" {
					structuredIDs, _ = rowField.Value.([]int64)
				}
			}
		}
	}
	if len(warning) == 0 || len(warning) > 300 || strings.Contains(warning, "Notice IDs") {
		t.Fatalf("uncertainty warning is not concise: length=%d warning=%q", len(warning), warning)
	}
	if !strings.Contains(warning, "Notice count: 5000") || len(structuredIDs) != len(ids) || structuredIDs[0] != ids[0] || structuredIDs[len(ids)-1] != ids[len(ids)-1] {
		t.Fatalf("warning or structured recovery data lost batch details: warning=%q IDs=%d", warning, len(structuredIDs))
	}
}

func TestAckClaimsNoticeBeforeDeliveryAndPreventsDelayedAlert(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	old := currentTime() - delayedNoticeAlertAfter.Milliseconds() - 1
	noticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "Lead already read this", CreatedAt: old})
	if err != nil {
		t.Fatal(err)
	}
	if claimed, err := db.ClaimNoticeBatch(ctx, project.ID, []int64{noticeID}, "delivery-in-flight", currentTime()); err != nil || !claimed {
		t.Fatalf("claim Notice through delivery path: claimed=%v err=%v", claimed, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Chdir(repo)
	service := testService(home, herdr.NewFake())
	code, output := runCLI(t, service, "ack", fmt.Sprint(noticeID))
	if code != 0 || !strings.Contains(output, "acknowledged: 1") {
		t.Fatalf("ack claimed Notice: code=%d output=%s", code, output)
	}

	observer, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	notices, err := observer.NoticesByIDs(ctx, project.ID, []int64{noticeID})
	if err != nil || notices[0].AckedAt == 0 {
		t.Fatalf("claimed Notice was not acknowledged: %#v err=%v", notices, err)
	}
	if err := raiseDelayedNoticeAlert(ctx, observer, project); err != nil {
		t.Fatal(err)
	}
	open, err := observer.Notices(ctx, project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range open {
		if notice.Kind == "notice_delivery_delayed" {
			t.Fatalf("acknowledged Notice raised a delayed alert: %+v", notice)
		}
	}
}

func TestWatchExposesAmbiguousNoticeDelivery(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	noticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "Worker finished"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Chdir(repo)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{ServerStartedAt: "server-generation-1", Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "pi", AgentStatus: "idle"}}}
	service := testService(home, fake)
	code, output := runCLI(t, service, "watch", "--quiet-routine", "--handoff", "--destination", "pi:session-1")
	if code != 0 {
		t.Fatalf("claim Notice handoff: %s", output)
	}
	var batch struct {
		Notices []struct {
			ID int64 `json:"id"`
		} `json:"notices"`
		Delivery struct {
			DeliveryID string  `json:"delivery_id"`
			BatchID    string  `json:"batch_id"`
			NoticeIDs  []int64 `json:"notice_ids"`
			OwnerToken string  `json:"owner_token"`
		} `json:"delivery"`
	}
	decoded, err := axi.DecodeCLIOutput(output)
	if err != nil {
		t.Fatalf("decode handoff: %s: %v", output, err)
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(encoded, &batch); err != nil {
		t.Fatalf("decode handoff fields: %s: %v", output, err)
	}
	if len(batch.Notices) != 1 || batch.Notices[0].ID != noticeID || batch.Delivery.DeliveryID == "" || batch.Delivery.OwnerToken == "" || len(batch.Delivery.NoticeIDs) != 1 || batch.Delivery.NoticeIDs[0] != noticeID {
		t.Fatalf("handoff result = %+v", batch)
	}
	if fake.CallCount("session.snapshot") != 1 || len(fake.Calls) != 1 || len(fake.Runs) != 0 {
		t.Fatalf("receiver performed Project or executor work: Herdr calls=%#v CLI runs=%#v", fake.Calls, fake.Runs)
	}

	code, output = runCLI(t, service, "watch", "--json", "--receipt", batch.Delivery.DeliveryID, "--receipt-outcome", "uncertain", "--receipt-token", batch.Delivery.OwnerToken)
	if code != 0 {
		t.Fatalf("record ambiguous receipt: %s", output)
	}
	for _, call := range fake.Calls {
		if call.Method != "session.snapshot" {
			t.Fatalf("receipt resolution performed Herdr work beyond read-only identity checks: %#v", fake.Calls)
		}
	}
	if len(fake.Runs) != 0 {
		t.Fatalf("receipt resolution invoked Herdr CLI commands: %#v", fake.Runs)
	}
	code, output = runCLI(t, service, "watch", "--json", "--quiet-routine", "--handoff", "--destination", "pi:session-1")
	if code != 0 || !strings.Contains(output, `"state":"uncertain"`) || !strings.Contains(output, batch.Delivery.BatchID) || !strings.Contains(output, "Inspect that Lead session before retrying") {
		t.Fatalf("ambiguous receipt was not exposed: code=%d output=%s", code, output)
	}
	observer, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	notices, err := observer.UndeliveredNotices(ctx, project.ID)
	if err != nil || len(notices) != 1 || notices[0].Kind != "notice_delivery_uncertain" {
		t.Fatalf("uncertainty Notice = %#v, %v", notices, err)
	}
	code, output = runCLI(t, service, "watch", "--json", "--receipt", batch.Delivery.DeliveryID, "--receipt-outcome", "rejected")
	if code != 0 {
		t.Fatalf("explicitly resolve uncertain receipt: %s", output)
	}
	code, output = runCLI(t, service, "watch", "--json", "--quiet-routine", "--handoff", "--destination", "pi:session-1")
	if code != 0 {
		t.Fatalf("retry manually rejected batch: %s", output)
	}
	var retried struct {
		Notices []struct {
			ID int64 `json:"id"`
		} `json:"notices"`
		Delivery struct {
			DeliveryID string `json:"delivery_id"`
			BatchID    string `json:"batch_id"`
		} `json:"delivery"`
	}
	if err := json.Unmarshal([]byte(output), &retried); err != nil {
		t.Fatalf("decode retried batch: %s: %v", output, err)
	}
	if len(retried.Notices) != 1 || retried.Notices[0].ID != noticeID || retried.Delivery.DeliveryID != batch.Delivery.DeliveryID || retried.Delivery.BatchID != batch.Delivery.BatchID {
		t.Fatalf("manual rejection did not retry the stable exact batch: %+v", retried)
	}
}

func TestWatchReplacementSessionSurfacesPrintedUncertainty(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	noticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "old session delivery"})
	if err != nil {
		t.Fatal(err)
	}
	delivery, claimed, err := db.ClaimNoticeDelivery(ctx, project.ID, []int64{noticeID}, "pi:old-session", "server-generation-1", "old-owner", 1000, 100)
	if err != nil || !claimed {
		t.Fatalf("old-session claim = %#v, %v, %v", delivery, claimed, err)
	}
	if err := db.MarkNoticeDeliveryPrinted(ctx, delivery.DeliveryID, "old-owner", 1010); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE notice_delivery_receipts SET lease_until=0 WHERE delivery_id=?`, delivery.DeliveryID); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Chdir(repo)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{ServerStartedAt: "server-generation-2", Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "pi", AgentStatus: "idle"}}}
	service := testService(home, fake)
	code, output := runCLI(t, service, "watch", "--json", "--quiet-routine", "--handoff", "--destination", "pi:new-session")
	if code != 0 || !strings.Contains(output, `"state":"uncertain"`) || !strings.Contains(output, delivery.BatchID) || !strings.Contains(output, "pi:old-session") || !strings.Contains(output, strings.Join(int64Strings([]int64{noticeID}), ",")) {
		t.Fatalf("replacement session did not expose old printed batch uncertainty: code=%d output=%s", code, output)
	}
	observer, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	current, err := observer.NoticeDelivery(ctx, delivery.DeliveryID)
	if err != nil || current.State != "uncertain" || current.BatchID != delivery.BatchID {
		t.Fatalf("old receipt after replacement = %#v, %v", current, err)
	}
	notices, err := observer.NoticesByIDs(ctx, project.ID, []int64{noticeID})
	if err != nil || notices[0].DeliveredAt != 0 {
		t.Fatalf("replacement marked unconfirmed Notice delivered: %#v, %v", notices, err)
	}
}

func TestWatchDifferentHarnessRequeuesPrintedUnacceptedBatch(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	noticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "report ready"})
	if err != nil {
		t.Fatal(err)
	}
	acceptedID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "already accepted"})
	if err != nil {
		t.Fatal(err)
	}
	accepted, claimed, err := db.ClaimNoticeDelivery(ctx, project.ID, []int64{acceptedID}, "claude:old-session", "server-generation-1", "accepted-owner", 1000, 100)
	if err != nil || !claimed {
		t.Fatalf("accepted receiver claim = %#v, %v, %v", accepted, claimed, err)
	}
	if err := db.MarkNoticeDeliveryPrinted(ctx, accepted.DeliveryID, "accepted-owner", 1001); err != nil {
		t.Fatal(err)
	}
	if err := db.ResolveNoticeDelivery(ctx, project.ID, accepted.DeliveryID, "accepted-owner", "accepted", 1002); err != nil {
		t.Fatal(err)
	}
	delivery, claimed, err := db.ClaimNoticeDelivery(ctx, project.ID, []int64{noticeID}, "claude:old-session", "server-generation-1", "old-owner", 1010, 100)
	if err != nil || !claimed {
		t.Fatalf("old receiver claim = %#v, %v, %v", delivery, claimed, err)
	}
	if err := db.MarkNoticeDeliveryPrinted(ctx, delivery.DeliveryID, "old-owner", 1010); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Chdir(repo)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{ServerStartedAt: "server-generation-1", Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "pi", AgentStatus: "idle"}}}
	service := testService(home, fake)
	code, output := runCLI(t, service, "watch", "--json", "--quiet-routine", "--handoff", "--destination", "pi:new-session", "--timeout", "1")
	if code != 0 || !strings.Contains(output, fmt.Sprintf(`"id":%d`, noticeID)) || strings.Contains(output, fmt.Sprintf(`"id":%d`, acceptedID)) {
		t.Fatalf("new harness did not receive the printed, unaccepted Notice: code=%d output=%s", code, output)
	}
	observer, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	acceptedReceipt, err := observer.NoticeDelivery(ctx, accepted.DeliveryID)
	if err != nil || acceptedReceipt.State != "accepted" {
		t.Fatalf("accepted old-harness receipt = %#v, %v", acceptedReceipt, err)
	}
	acceptedNotice, err := observer.NoticesByIDs(ctx, project.ID, []int64{acceptedID})
	if err != nil || len(acceptedNotice) != 1 || acceptedNotice[0].DeliveredAt == 0 {
		t.Fatalf("accepted Notice was redelivered: %#v, %v", acceptedNotice, err)
	}
}

func TestWatchReceiptResolutionCannotCrossProjects(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	shop, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, shop.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	foreignRoot := filepath.Join(root, "foreign")
	if err := os.Mkdir(foreignRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	foreign, err := db.CreateProject(ctx, "foreign", foreignRoot, "main")
	if err != nil {
		t.Fatal(err)
	}
	foreignNoticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: foreign.ID, Kind: "task_done", Summary: "foreign receipt"})
	if err != nil {
		t.Fatal(err)
	}
	delivery, claimed, err := db.ClaimNoticeDelivery(ctx, foreign.ID, []int64{foreignNoticeID}, "pi:foreign-session", "server-generation-1", "foreign-owner", 1000, 1000)
	if err != nil || !claimed {
		t.Fatalf("foreign receipt claim = %#v, %v, %v", delivery, claimed, err)
	}
	if err := db.MarkNoticeDeliveryPrinted(ctx, delivery.DeliveryID, "foreign-owner", 1010); err != nil {
		t.Fatal(err)
	}
	if err := db.ResolveNoticeDelivery(ctx, foreign.ID, delivery.DeliveryID, "foreign-owner", "uncertain", 1020); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	t.Chdir(repo)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_WORKSPACE_ID", "w1")
	fake := herdr.NewFake()
	fake.SnapshotValue = herdr.Snapshot{ServerStartedAt: "server-generation-1", Panes: []herdr.Pane{{PaneID: "w1:p1", WorkspaceID: "w1", Label: "posse:shop:lead", Agent: "pi", AgentStatus: "idle"}}}
	service := testService(home, fake)
	code, output := runCLI(t, service, "watch", "--json", "--receipt", delivery.DeliveryID, "--receipt-outcome", "accepted")
	if code == 0 {
		t.Fatalf("tokenless cross-Project resolution succeeded: %s", output)
	}
	code, output = runCLI(t, service, "watch", "--json", "--receipt", delivery.DeliveryID, "--receipt-outcome", "accepted", "--receipt-token", "foreign-owner")
	if code == 0 {
		t.Fatalf("token-backed cross-Project resolution succeeded: %s", output)
	}
	observer, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	current, err := observer.NoticeDelivery(ctx, delivery.DeliveryID)
	if err != nil || current.State != "uncertain" {
		t.Fatalf("foreign receipt after unauthorized attempts = %#v, %v", current, err)
	}
	notices, err := observer.NoticesByIDs(ctx, foreign.ID, []int64{foreignNoticeID})
	if err != nil || notices[0].DeliveredAt != 0 {
		t.Fatalf("foreign Notice changed after unauthorized attempts: %#v, %v", notices, err)
	}
}
