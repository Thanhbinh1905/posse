package app

import (
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestRelaunchBodyNamesCurrentSandboxAndMarksEarlierPathStale(t *testing.T) {
	currentSandbox := "/home/u/.posse/pool/shop/sandbox-2"
	body := string(relaunchBody(store.Task{WorktreePath: currentSandbox}, "", nil))
	if !strings.Contains(body, currentSandbox) || !strings.Contains(body, "Any earlier Sandbox path in this session is stale") {
		t.Fatalf("relaunch instructions do not identify the current Sandbox and invalidate earlier paths: %s", body)
	}
}
