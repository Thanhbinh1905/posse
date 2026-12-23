//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
)

// TestRealPiWorkerKeepsItsConversation covers #1991: a confined Pi Worker of a
// User without auth.json starts, and every later launch continues its session.
func TestRealPiWorkerKeepsItsConversation(t *testing.T) {
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("real Pi executable is not installed")
	}
	if _, err := confine.ABI(); err != nil {
		t.Skipf("Landlock unavailable: %v", err)
	}
	t.Setenv("POSSE_TEST_CONFINE", "1")
	f := newWorkerTabsFixture(t)
	var request atomic.Value
	request.Store("")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		request.Store(string(body))
		time.Sleep(1500 * time.Millisecond) // Herdr must see the turn to confirm a prompt.
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"id":"x","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"Finished."},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(api.Close)
	piHome := filepath.Join(f.root, "pi")
	if err := os.MkdirAll(filepath.Join(piHome, "extensions"), 0o700); err != nil {
		t.Fatal(err)
	}
	models := fmt.Sprintf(`{"providers":{"fake":{"baseUrl":"%s/v1","api":"openai-completions","apiKey":"x","models":[{"id":"m","contextWindow":200000,"maxTokens":1024}]}}}`, api.URL)
	if err := os.WriteFile(filepath.Join(piHome, "models.json"), []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.client.Run(context.Background(), "integration", "install", "pi"); err != nil {
		t.Fatal(err)
	}
	for _, setting := range [][2]string{{"profiles.deep.harness", "pi"}, {"profiles.deep.model", "m"}, {"profiles.deep.args", `["--provider","fake"]`}} {
		runPosse(t, f.binary, f.repo, f.env, "config", "set", setting[0], setting[1])
	}
	ensureFixtureDaemon(t, f.binary, f.repo, f.leadEnv)

	var earlier []string
	message := func(step, text string) {
		t.Helper()
		runPosse(t, f.binary, f.repo, f.leadEnv, "send", "t1", text, "--queue")
		if !waitForCondition(60*time.Second, func() bool {
			runWatchPass(t, f.binary, f.repo, f.leadEnv)
			return strings.Contains(request.Load().(string), text)
		}) {
			output, _ := f.client.Run(context.Background(), "pane", "read", f.task(t, "t1").PaneID)
			t.Fatalf("%s: message %q did not reach the model:\n%s", step, text, output)
		}
		body := request.Load().(string)
		t.Logf("%s: launch %d, the model request holds %d messages", step, f.task(t, "t1").Launches, strings.Count(body, `"role":`))
		for _, turn := range earlier {
			if !strings.Contains(body, turn) {
				t.Errorf("%s: the model request lost the earlier turn %q", step, turn)
			}
		}
		earlier = append(earlier, text)
		if !waitForCondition(20*time.Second, func() bool {
			pane, found := findPane(f.snapshot(t), f.task(t, "t1").PaneID, "")
			return found && (pane.AgentStatus == "idle" || pane.AgentStatus == "done")
		}) {
			t.Fatalf("%s: Pi did not end its turn", step)
		}
	}

	f.start(t, "t1", "Remember", "remember")
	message("first launch", "MARK-ONE")
	runPosse(t, f.binary, f.repo, f.leadEnv, "relaunch", "t1")
	message("after posse relaunch", "MARK-TWO")

	stopServer(t, f.client, f.server)
	f.server = startServer(t, f.client)
	f.leadEnv = f.userPaneEnv(f.upInNewWorkspace(t))
	ensureFixtureDaemon(t, f.binary, f.repo, f.leadEnv)
	// posse up can fail to restore the Worker (#1985), so the User relaunches it.
	if !waitForCondition(60*time.Second, func() bool {
		_, err := runPosseAllowFailure(f, f.repo, f.leadEnv, "relaunch", "t1")
		return err == nil
	}) {
		t.Fatal("the Worker did not come back after the Herdr restart")
	}
	message("after a Herdr restart", "MARK-THREE")

	task := f.task(t, "t1")
	runPosse(t, f.binary, task.WorktreePath, workerSignalEnv(f, task), "signal", "done", "--no-change", "Nothing to change")
	if _, err := f.client.Call(context.Background(), "pane.close", map[string]any{"pane_id": task.PaneID}); err != nil {
		t.Fatal(err)
	}
	message("after a reopen for a message following done", "MARK-FOUR")
	if reopened := f.task(t, "t1"); reopened.Launches <= task.Launches {
		t.Fatalf("the message did not reopen the Worker: launch %d", reopened.Launches)
	}
}
