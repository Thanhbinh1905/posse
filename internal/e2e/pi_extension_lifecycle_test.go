//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestPiStatusOnlyWatchDoesNotSendFollowUp(t *testing.T) {
	root := newFixtureRoot(t, fixturePrefix("pi-status-only-"))
	env := isolatedE2EEnv(t, root)
	binary := filepath.Join(root, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir, build.Env = moduleRoot(t), env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	env = setEnv(env, "POSSE_E2E_POSSE_BIN", binary)
	env = setEnv(env, "POSSE_E2E_PI_EXTENSION", filepath.Join(moduleRoot(t), "internal/app/lead_pi_extension.ts"))
	command := exec.Command("node", filepath.Join(moduleRoot(t), "internal/e2e/testdata/pi_notice_status_only.mjs"))
	command.Dir, command.Env = moduleRoot(t), env
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Pi status-only Watch: %v\n%s", err, output)
	}
}

func TestPiLeadRelaysAXIAndAckAcceptsHandoff(t *testing.T) {
	root := newFixtureRoot(t, fixturePrefix("pi-axi-relay-"))
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := isolatedE2EEnv(t, root)
	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	build.Env = env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	env = setEnv(env, "POSSE_TEST_ROOT", root)
	env = setEnv(env, "POSSE_E2E_POSSE_BIN", binary)
	env = setEnv(env, "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	initRepository(t, repo, filepath.Join(root, "origin.git"), env)
	client := herdr.NewWithEnv("herdr", env)
	startServer(t, client)
	workspace, err := createWorkspace(client, repo)
	if err != nil {
		t.Fatalf("create private Herdr workspace: %v", err)
	}

	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, workspace.Workspace.WorkspaceID, workspace.RootPane.PaneID, "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	noticeID, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: "Worker finished"})
	if err != nil {
		t.Fatal(err)
	}
	env = setEnv(env, "POSSE_E2E_PI_EXTENSION", filepath.Join(moduleRoot(t), "internal/app/lead_pi_extension.ts"))
	harnessEnv := setEnv(env, "HERDR_ENV", "1")
	harnessEnv = setEnv(harnessEnv, "HERDR_PANE_ID", workspace.RootPane.PaneID)
	harnessEnv = setEnv(harnessEnv, "HERDR_WORKSPACE_ID", workspace.Workspace.WorkspaceID)
	harnessEnv = setEnv(harnessEnv, "HERDR_TAB_ID", workspace.RootPane.TabID)
	command := exec.Command("node", filepath.Join(moduleRoot(t), "internal/e2e/testdata/pi_notice_lifecycle.mjs"))
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Dir = repo
	command.Env = harnessEnv
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Pi Lead relay: %v\n%s", err, output)
	}
	var result struct {
		Received string   `json:"received"`
		AckExit  int      `json:"ackExit"`
		Watch    []string `json:"watchArgs"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		t.Fatalf("decode Pi harness result %q: %v", output, err)
	}
	if result.AckExit != 0 || !strings.HasPrefix(result.Received, "project: shop\nnotices") {
		t.Fatalf("Pi did not receive AXI output and acknowledge it: %#v", result)
	}
	if len(result.Watch) == 0 || result.Watch[0] != "watch" || !hasArgPair(result.Watch, "--destination", "pi:pi-e2e-session") || strings.Contains(strings.Join(result.Watch, " "), "--json") {
		t.Fatalf("Pi Watch arguments = %v", result.Watch)
	}
	if json.Valid([]byte(result.Received)) {
		t.Fatalf("Pi received JSON instead of AXI output: %s", result.Received)
	}
	decoded, err := axi.DecodeCLIOutput(result.Received)
	if err != nil {
		t.Fatalf("decode relayed AXI output: %v\n%s", err, result.Received)
	}
	batch, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("decoded Watch batch has type %T", decoded)
	}
	delivery, ok := batch["delivery"].(map[string]any)
	if !ok {
		t.Fatalf("Watch output has no delivery record: %#v", batch)
	}
	deliveryID, _ := delivery["delivery_id"].(string)
	if deliveryID == "" {
		t.Fatalf("Watch output has no delivery id: %#v", delivery)
	}
	receipt, err := db.NoticeDelivery(ctx, deliveryID)
	if err != nil || receipt.State != "accepted" || len(receipt.NoticeIDs) != 1 || receipt.NoticeIDs[0] != noticeID {
		t.Fatalf("acknowledged handoff receipt = %#v, %v", receipt, err)
	}
	notices, err := db.NoticesByIDs(ctx, project.ID, []int64{noticeID})
	if err != nil || notices[0].AckedAt == 0 || notices[0].DeliveredAt == 0 {
		t.Fatalf("acknowledged Notice state = %#v, %v", notices, err)
	}

	watch := exec.Command(binary, "watch", "--quiet-routine", "--handoff", "--destination", "pi:pi-e2e-session", "--timeout", "100")
	watch.Dir, watch.Env = repo, harnessEnv
	replayOutput, err := watch.CombinedOutput()
	if err != nil {
		t.Fatalf("watch after acknowledgment: %v\n%s", err, replayOutput)
	}
	replay, err := axi.DecodeCLIOutput(string(replayOutput))
	if err != nil {
		t.Fatalf("decode post-ack Watch result: %v\n%s", err, replayOutput)
	}
	replayResult, ok := replay.(map[string]any)
	if !ok || replayResult["state"] != "timeout" || !strings.Contains(string(replayOutput), "state: timeout") {
		t.Fatalf("accepted batch replayed after posse ack: %s", replayOutput)
	}
}
