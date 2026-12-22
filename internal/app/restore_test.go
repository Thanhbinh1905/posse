package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// restoreFixture registers Project shop with a recorded Lead pane and a
// recorded Herdr generation, under a config whose lead.kind is pi.
func restoreFixture(t *testing.T) (string, *store.DB, store.Project) {
	t.Helper()
	ctx := context.Background()
	repo, home := newTestRepo(t)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[lead]\nharness = \"pi\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db := openStore(t, home)
	t.Cleanup(func() { db.Close() })
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	project, err = db.ProjectByID(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	return home, db, project
}

func TestObserveLeadAgentClearsSessionOwnedByAnotherHarness(t *testing.T) {
	ctx := context.Background()
	_, db, project := restoreFixture(t)
	if err := db.SetProjectLeadAgent(ctx, project.ID, store.LeadAgent{Kind: "codex", Session: "codex-session"}); err != nil {
		t.Fatal(err)
	}
	snapshot := herdr.Snapshot{Panes: []herdr.Pane{{
		PaneID: project.LeadPaneID, WorkspaceID: project.HerdrWorkspaceID, Agent: "claude", AgentStatus: "working",
		AgentSession: []byte(`{"agent":"codex","kind":"id","source":"herdr:codex","value":"codex-session"}`),
	}}}
	if err := observeLeadAgent(ctx, db, project, snapshot); err != nil {
		t.Fatal(err)
	}
	recorded, err := db.ProjectLeadAgent(ctx, project.ID)
	if err != nil || recorded != (store.LeadAgent{Kind: "claude"}) {
		t.Fatalf("observed Lead = %+v, %v; want Claude with no session", recorded, err)
	}
}

func writeClaudeLeadTranscript(t *testing.T, session string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-project.with_symbol")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, session+".jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaudeLeadSessionLookup(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	writeClaudeLeadTranscript(t, "valid-session")
	for _, test := range []struct {
		session string
		want    bool
	}{{"valid-session", true}, {"missing-session", false}, {filepath.Join(os.Getenv("CLAUDE_CONFIG_DIR"), "projects", "-project.with_symbol", "valid-session.jsonl"), true}} {
		if got := claudeLeadSessionExists(test.session); got != test.want {
			t.Errorf("session %q exists = %t, want %t", test.session, got, test.want)
		}
	}
}
