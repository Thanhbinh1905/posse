package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClientCallUsesNewlineJSONSocketProtocol(t *testing.T) {
	socket := filepath.Join(shortTestSocketDir(t), "herdr.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer connection.Close()
		var request APIRequest
		if err := json.NewDecoder(bufio.NewReader(connection)).Decode(&request); err != nil {
			done <- err
			return
		}
		response := map[string]any{"id": request.ID, "result": map[string]any{"type": "fake", "method": request.Method}}
		done <- json.NewEncoder(connection).Encode(response)
	}()
	env := []string{"HERDR_SOCKET_PATH=" + socket}
	client := NewWithEnv("herdr", env)
	result, err := client.Call(context.Background(), "session.snapshot", map[string]any{"sample": true})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(result, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["method"] != "session.snapshot" {
		t.Fatalf("response = %#v", decoded)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestClientMapsHerdrErrors(t *testing.T) {
	socket := filepath.Join(shortTestSocketDir(t), "herdr.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer connection.Close()
		var request APIRequest
		if err := json.NewDecoder(bufio.NewReader(connection)).Decode(&request); err != nil {
			done <- err
			return
		}
		done <- json.NewEncoder(connection).Encode(map[string]any{
			"id": request.ID, "error": map[string]any{"code": "pane_not_found", "message": "missing pane"},
		})
	}()
	client := NewWithEnv("herdr", []string{"HERDR_SOCKET_PATH=" + socket})
	_, err = client.Call(context.Background(), "pane.get", map[string]any{"pane_id": "w0:p0"})
	herdrError, ok := err.(*Error)
	if !ok || herdrError.Code != "pane_not_found" || herdrError.Message != "missing pane" {
		t.Fatalf("mapped error = %#v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestIsolatedSocketPathStaysShortForLongTaskScratchFixture(t *testing.T) {
	parent := os.TempDir()
	t.Setenv("TMPDIR", parent)
	root := filepath.Join(parent, TestRootName()+strings.Repeat("r", 80))
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	if _, err := WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	env := IsolatedTestEnvironment(root)
	socket := environmentMap(env)["POSSE_TEST_HERDR_SOCKET_PATH"]
	if defaultPath := filepath.Join(root, "xdg", "herdr", "herdr.sock"); len(defaultPath) < 108 {
		t.Fatalf("fixture did not reproduce the Unix socket path limit: %d bytes", len(defaultPath))
	}
	if len(socket) >= 108 || filepath.Dir(filepath.Dir(socket)) != parent {
		t.Fatalf("isolated socket path = %q (%d bytes), want a short directory beside %q", socket, len(socket), parent)
	}
	if _, err := ValidateIsolatedEnvironment(env); err != nil {
		t.Fatalf("validate isolated environment with a short socket path: %v", err)
	}
	client := NewWithEnv("herdr", env)
	if got := client.socketPath(); got != socket {
		t.Fatalf("client socket path = %q, want %q", got, socket)
	}
	commandEnv := environmentMap(client.commandEnvironment())
	if commandEnv["HERDR_SOCKET_PATH"] != socket {
		t.Fatalf("Herdr command socket path = %q, want %q", commandEnv["HERDR_SOCKET_PATH"], socket)
	}
}

func TestProtocolCompatibilityIsCheckedAgainstStatus(t *testing.T) {
	fake := NewFake()
	fake.Server = Status{Running: true, Protocol: MinimumProtocol - 1, Compatible: false}
	if err := fake.CheckProtocol(context.Background()); err == nil {
		t.Fatal("accepted an older Herdr protocol")
	}
	fake.Server = Status{Running: true, Protocol: MinimumProtocol, Compatible: true}
	if err := fake.CheckProtocol(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestIsolatedTestEnvironmentRedirectsAllWritableState(t *testing.T) {
	root, err := os.MkdirTemp(os.TempDir(), TestRootName())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	if _, err := WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_SOCKET_PATH", "/home/user/live.sock")
	t.Setenv("HERDR_PANE_ID", "w9:p9")
	t.Setenv("LANG", "C")
	t.Setenv("LC_ALL", "C")
	t.Setenv("TERM", "dumb")
	t.Setenv("SHELL", "/bin/sh")
	env := IsolatedTestEnvironment(root)
	for key, want := range map[string]string{"LANG": "C.UTF-8", "LC_ALL": "C.UTF-8", "TERM": "xterm-256color", "SHELL": "/bin/bash"} {
		if got := environmentMap(env)[key]; got != want {
			t.Errorf("isolated %s = %q, want %q", key, got, want)
		}
	}
	for _, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "HERDR_") {
			t.Fatalf("inherited Herdr setting survived: %s", key)
		}
	}
	validated, err := ValidateIsolatedEnvironment(env)
	if err != nil || validated != root {
		t.Fatalf("ValidateIsolatedEnvironment() = %q, %v", validated, err)
	}
	if !strings.Contains(strings.Join(env, "\n"), "HOME="+filepath.Join(root, "home")) || !strings.Contains(strings.Join(env, "\n"), "GIT_CONFIG_GLOBAL=/dev/null") || !strings.Contains(strings.Join(env, "\n"), "GIT_CONFIG_NOSYSTEM=1") {
		t.Fatal("test environment did not isolate HOME and Git config")
	}
	client := NewWithEnv("herdr", env)
	if socket := client.socketPath(); len(socket) >= 108 {
		t.Fatalf("test socket path too long (%d): %s", len(socket), socket)
	}
	unsafe := append(append([]string(nil), env...), "HERDR_SOCKET_PATH=/home/user/live.sock")
	if _, err := ValidateIsolatedEnvironment(unsafe); err == nil {
		t.Fatal("accepted inherited live socket override")
	}
	unsafe = append(append([]string(nil), env...), "POSSE_TEST_HERDR_SOCKET_PATH=/home/user/live.sock")
	if _, err := ValidateIsolatedEnvironment(unsafe); err == nil {
		t.Fatal("accepted an isolated socket override outside the fixture")
	}
}

func TestValidateIsolatedEnvironmentAcceptsAnotherProjectsTaskScratch(t *testing.T) {
	base, err := os.MkdirTemp(os.Getenv("TMPDIR"), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(base)
	scratchRoot := filepath.Join(base, ".posse", "scratch", "greenhouse", "t248")
	if !IsTaskScratchRootPath(scratchRoot) {
		t.Fatalf("IsTaskScratchRootPath(%q) = false, want true", scratchRoot)
	}
	root := filepath.Join(scratchRoot, TestRootName())
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_E2E_TMP_ROOT", scratchRoot)
	env := IsolatedTestEnvironment(root)
	if got, err := ValidateIsolatedEnvironment(env); err != nil || got != root {
		t.Fatalf("ValidateIsolatedEnvironment() = %q, %v; want %q", got, err, root)
	}
}

func TestValidateIsolatedEnvironmentRejectsArbitraryTMPDIR(t *testing.T) {
	tmpRoot, err := os.MkdirTemp(os.TempDir(), "arbitrary-herdr-tmp-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmpRoot)
	root, err := os.MkdirTemp(tmpRoot, TestRootName())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	if _, err := WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmpRoot)
	t.Setenv("POSSE_E2E_TMP_ROOT", "")
	env := IsolatedTestEnvironment(root)
	for i, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		if key == "POSSE_E2E_TMP_ROOT" {
			env = append(env[:i], env[i+1:]...)
			break
		}
	}
	if _, err := ValidateIsolatedEnvironment(env); err == nil {
		t.Fatal("accepted an isolated Herdr fixture without explicit task scratch authorization")
	} else if !strings.Contains(err.Error(), "verified isolated Task scratch root configured as POSSE_E2E_TMP_ROOT") {
		t.Fatalf("unsupported-root error = %q, want actionable Task scratch requirement", err)
	}
}

func TestIsolatedTestEnvironmentDisablesHerdrNetworkUpdates(t *testing.T) {
	root, err := os.MkdirTemp(os.TempDir(), TestRootName())
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(root)
	configPath, err := WriteIsolatedConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	env := IsolatedTestEnvironment(root)
	config, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, setting := range []string{"version_check", "manifest_check"} {
		updated := strings.Replace(string(config), setting+" = false", setting+" = true", 1)
		if updated == string(config) {
			t.Fatalf("isolated Herdr config omitted %s", setting)
		}
		if err := os.WriteFile(configPath, []byte(updated), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ValidateIsolatedEnvironment(env); err == nil {
			t.Errorf("accepted enabled Herdr %s network check", setting)
		}
		if err := os.WriteFile(configPath, config, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSnapshotJoinsPaneAndAgentStatus(t *testing.T) {
	fake := NewFake()
	fake.Results["session.snapshot"] = json.RawMessage(`{
"protocol_version":22,
"panes":[{"pane_id":"w1:p1","workspace_id":"w1","label":"posse:p:lead"}],
"agents":[{"pane_id":"w1:p1","agent":"claude","status":"idle","session_id":"s1"}]
}`)
	snapshot, err := fake.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Protocol != 22 || len(snapshot.Panes) != 1 || snapshot.Panes[0].AgentStatus != "idle" || snapshot.Panes[0].Agent != "claude" || len(snapshot.Panes[0].AgentSession) == 0 {
		t.Fatalf("snapshot pane/agent join = %#v", snapshot)
	}
}

func TestSnapshotDecodesHerdrSessionSnapshotEnvelope(t *testing.T) {
	fake := NewFake()
	fake.Results["session.snapshot"] = json.RawMessage(`{"type":"session_snapshot","snapshot":{"protocol":22,"focused_pane_id":"w1:p1","panes":[{"pane_id":"w1:p1","workspace_id":"w1","agent":"claude","agent_status":"idle"}]}}`)
	snapshot, err := fake.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Protocol != MinimumProtocol || snapshot.FocusedPaneID != "w1:p1" || len(snapshot.Panes) != 1 {
		t.Fatalf("decoded snapshot envelope = %#v", snapshot)
	}
}

// A Herdr server that is slow to answer under CI load must not turn a submitted
// prompt into an uncertain delivery.
func TestAgentPromptWaitsForSlowHerdrResponse(t *testing.T) {
	socket := filepath.Join(shortTestSocketDir(t), "herdr.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer connection.Close()
		var request APIRequest
		if err := json.NewDecoder(bufio.NewReader(connection)).Decode(&request); err != nil {
			return
		}
		time.Sleep(3500 * time.Millisecond)
		_ = json.NewEncoder(connection).Encode(map[string]any{"id": request.ID, "result": map[string]any{}})
	}()
	client := NewWithEnv("herdr", []string{"HERDR_SOCKET_PATH=" + socket})
	if _, err := client.Call(context.Background(), "agent.prompt", map[string]any{"target": "w1:p1", "text": "hi"}); err != nil {
		t.Fatalf("agent.prompt did not wait for a slow Herdr response: %v", err)
	}
}

func TestMethodTimeoutsRespectCallerDeadline(t *testing.T) {
	if got := methodTimeout("session.snapshot"); got != 3*time.Second {
		t.Fatalf("short Herdr method timeout = %s", got)
	}
	for _, method := range []string{"agent.start", "agent.prompt", "worktree.open", "workspace.create", "workspace.close"} {
		if got := methodTimeout(method); got <= 3*time.Second {
			t.Errorf("long Herdr method %s timeout = %s", method, got)
		}
	}
	defaultContext, cancel := requestContext(context.Background(), "agent.start")
	defer cancel()
	if deadline, ok := defaultContext.Deadline(); !ok || time.Until(deadline) < 40*time.Second {
		t.Fatalf("agent.start default deadline = %v, %v", deadline, ok)
	}
	callerDeadline := time.Now().Add(time.Second)
	callerContext, cancelCaller := context.WithDeadline(context.Background(), callerDeadline)
	defer cancelCaller()
	boundedContext, cancelBounded := requestContext(callerContext, "agent.start")
	defer cancelBounded()
	got, ok := boundedContext.Deadline()
	if !ok || !got.Equal(callerDeadline) {
		t.Fatalf("caller deadline = %v, got %v, %v", callerDeadline, got, ok)
	}
}

func TestProcStartTicksReadsFieldAfterCommandName(t *testing.T) {
	fields := []string{"S"}
	for len(fields) < 19 {
		fields = append(fields, "0")
	}
	fields = append(fields, "98765")
	got, err := procStartTicks("42 (herdr server (worker)) " + strings.Join(fields, " "))
	if err != nil || got != "98765" {
		t.Fatalf("proc start time = %q, %v", got, err)
	}
}

func TestFindPanePrefersLabelOverRecordedID(t *testing.T) {
	panes := []Pane{
		{PaneID: "w1:p2", Label: "posse:shop:t2"},
		{PaneID: "w1:p3", Label: "posse:shop:t1"},
		{PaneID: "w1:p4"},
	}
	// After a restart renumbers panes, t1's recorded id names t2's pane.
	if pane, found := FindPane(panes, "w1:p2", "posse:shop:t1"); !found || pane.PaneID != "w1:p3" {
		t.Fatalf("FindPane by label = %#v, %v", pane, found)
	}
	if pane, found := FindPane(panes, "w1:p2", "posse:shop:t9"); found {
		t.Fatalf("FindPane matched another labeled pane by id: %#v", pane)
	}
	if pane, found := FindPane(panes, "w1:p4", "posse:shop:t9"); !found || pane.PaneID != "w1:p4" {
		t.Fatalf("FindPane did not fall back to an unlabeled pane's id: %#v, %v", pane, found)
	}
}

func TestIsolatedTestEnvironmentDropsWorkerAndHarnessIdentity(t *testing.T) {
	root := t.TempDir()
	dropped := []string{"POSSE_WORKER_HOME", "POSSE_TASK_ID", "POSSE_TASK_TEMP", "CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_ENTRYPOINT", "CLAUDE_PID", "CLAUDE_EFFORT", "CLAUDECODE"}
	for _, key := range dropped {
		t.Setenv(key, "inherited")
	}
	for _, entry := range IsolatedTestEnvironment(root) {
		key, _, _ := strings.Cut(entry, "=")
		for _, name := range dropped {
			if key == name {
				t.Fatalf("isolated environment kept %s", entry)
			}
		}
	}
}
