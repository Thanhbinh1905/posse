//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// modelLog records every request body a fake model server receives.
type modelLog struct {
	mu     sync.Mutex
	bodies []string
}

func (l *modelLog) add(body string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.bodies = append(l.bodies, body)
}

// copies is how many times marker reached the Lead: the most copies one
// model request carries, since each request repeats the whole conversation.
func (l *modelLog) copies(marker string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	most := 0
	for _, body := range l.bodies {
		most = max(most, strings.Count(body, marker))
	}
	return most
}

func responsesModel(t *testing.T, log *modelLog) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		log.add(string(body))
		w.Header().Set("Content-Type", "text/event-stream")
		emit := func(typ string, value map[string]any) {
			value["type"] = typ
			encoded, _ := json.Marshal(value)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ, encoded)
		}
		emit("response.created", map[string]any{"response": map[string]any{"id": "response"}})
		emit("response.output_item.done", map[string]any{"output_index": 0, "item": map[string]any{"type": "message", "id": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Noted."}}}})
		emit("response.completed", map[string]any{"response": map[string]any{"id": "response", "status": "completed", "output": []any{}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}}})
	}))
	t.Cleanup(server.Close)
	return server
}

type inboxLeadHarness struct {
	kind string
	// prepare writes the harness's isolated configuration, starts its fake
	// model and returns the environment and Lead profile lines.
	prepare func(t *testing.T, root string, env []string, log *modelLog) ([]string, string)
}

var inboxLeadHarnesses = []inboxLeadHarness{
	{kind: "pi", prepare: func(t *testing.T, root string, env []string, log *modelLog) ([]string, string) {
		piHome := filepath.Join(root, "pi")
		if err := os.MkdirAll(piHome, 0o700); err != nil {
			t.Fatal(err)
		}
		model := responsesModel(t, log)
		models := fmt.Sprintf(`{"providers":{"local":{"baseUrl":%q,"api":"openai-responses","apiKey":"local-test-only","models":[{"id":"test","contextWindow":200000,"maxTokens":1024}]}}}`, model.URL)
		trust, _ := json.Marshal(map[string]bool{root: true})
		for name, data := range map[string]string{"models.json": models, "settings.json": `{"retry":{"enabled":false},"showImages":false}`, "trust.json": string(trust)} {
			if err := os.WriteFile(filepath.Join(piHome, name), []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return env, "model = \"test\"\nargs = [\"--provider\", \"local\"]\n"
	}},
}

func TestLeadInboxDeliversEachNoticeOnce(t *testing.T) {
	for _, harness := range inboxLeadHarnesses {
		t.Run(harness.kind, func(t *testing.T) {
			t.Parallel()
			testLeadInbox(t, harness)
		})
	}
}

func testLeadInbox(t *testing.T, harness inboxLeadHarness) {
	if _, err := exec.LookPath(harness.kind); err != nil {
		t.Skipf("real %s executable is not installed", harness.kind)
	}
	root := newFixtureRoot(t, fixturePrefix("inbox-"+harness.kind+"-"))
	binDir := filepath.Join(root, "bin")
	home := filepath.Join(root, "posse")
	for _, directory := range []string{binDir, home, filepath.Join(root, "home"), filepath.Join(root, "claude"), filepath.Join(root, "codex")} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	env := isolatedE2EEnv(t, root)
	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir, build.Env = moduleRoot(t), env
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	env = setEnv(env, "POSSE_TEST_ROOT", root)
	env = setEnv(env, "PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	log := &modelLog{}
	env, profile := harness.prepare(t, root, env, log)
	config := fmt.Sprintf("[lead]\nkind = %q\n\n[lead.profiles]\n%s = \"lead\"\n\n[profiles.lead]\nkind = %q\n%s\n[defaults]\ndelivery = \"local\"\n", harness.kind, harness.kind, harness.kind, profile)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	initRepository(t, repo, filepath.Join(root, "origin.git"), env)
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	client := herdr.NewWithEnv("herdr", env)
	startServer(t, client)
	runPosse(t, binary, root, env, "setup", "--binary", binary)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	var project store.Project
	turnEnds := func() int {
		var count int
		_ = db.QueryRow(`SELECT count(*) FROM events WHERE project_id=? AND task_id IS NULL AND kind='turn_end'`, project.ID).Scan(&count)
		return count
	}
	startLead := func() {
		t.Helper()
		workspace, err := createWorkspace(client, repo)
		if err != nil {
			t.Fatal(err)
		}
		previous := project.LeadPaneID
		// `posse up` execs the Lead in the pane that runs it, as for the User.
		if _, err := client.Run(context.Background(), "pane", "run", workspace.RootPane.PaneID, "posse up --name shop --yes"); err != nil {
			t.Fatal(err)
		}
		if !waitForCondition(90*time.Second, func() bool {
			if project, err = db.ProjectByName(context.Background(), "shop"); err != nil || project.LeadPaneID == "" || project.LeadPaneID == previous {
				return false
			}
			var events int
			_ = db.QueryRow(`SELECT count(*) FROM events WHERE pane_id=? AND kind='turn_end'`, project.LeadPaneID).Scan(&events)
			return events > 0
		}) {
			screen, _ := client.Run(context.Background(), "pane", "read", workspace.RootPane.PaneID)
			t.Fatalf("posse up did not start an idle %s Lead:\n%s", harness.kind, screen)
		}
	}
	deliver := func(marker string) {
		t.Helper()
		if !waitForCondition(90*time.Second, func() bool {
			notices, err := db.Notices(context.Background(), project.ID, true)
			return err == nil && len(notices) == 0 && log.copies(marker) > 0
		}) {
			screen, _ := client.Run(context.Background(), "pane", "read", project.LeadPaneID)
			notices, _ := db.Notices(context.Background(), project.ID, false)
			t.Fatalf("the %s Lead did not receive and finish %s: copies=%d notices=%+v\n%s", harness.kind, marker, log.copies(marker), notices, screen)
		}
		ends := turnEnds()
		time.Sleep(6 * time.Second)
		if copies := log.copies(marker); copies != 1 {
			t.Fatalf("the %s Lead received %s %d times, want once", harness.kind, marker, copies)
		}
		t.Logf("%s: received once, then %d more Lead turns in 6s", marker, turnEnds()-ends)
	}
	raise := func(marker string) {
		t.Helper()
		if _, err := db.CreateNotice(context.Background(), store.Notice{ProjectID: project.ID, Kind: "task_done", Summary: marker}); err != nil {
			t.Fatal(err)
		}
	}

	startLead()
	raise("idle-marker")
	deliver("idle-marker")

	pid := daemon.Running(home)
	if pid == 0 {
		t.Fatal("posse up did not start the daemon")
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if !waitForCondition(10*time.Second, func() bool { return daemon.Running(home) == 0 }) {
		t.Fatal("the daemon did not stop")
	}
	raise("daemon-restart-marker")
	time.Sleep(3 * time.Second)
	env = setEnv(env, "POSSE_HOME", home)
	startFixtureDaemon(t, binary, repo, env)
	deliver("daemon-restart-marker")

	if _, err := client.Run(context.Background(), "pane", "close", project.LeadPaneID); err != nil {
		t.Fatal(err)
	}
	raise("lead-restart-marker")
	startLead()
	deliver("lead-restart-marker")
	if copies := log.copies("idle-marker") + log.copies("daemon-restart-marker"); copies != 2 {
		t.Fatalf("Notices seen before the Lead restart reached the Lead %d times in total, want 2", copies)
	}
}
