package app

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/confine"
)

// Whether systemctl falls back from the manager's private socket to the
// session bus depends on the systemd version, so the stand-ins cover both.
func TestConfinedWorkerCannotReachUserSession(t *testing.T) {
	for _, command := range []string{"systemctl", "systemd-run", "loginctl"} {
		if _, err := exec.LookPath(command); err != nil {
			t.Skip(err)
		}
	}
	f := newConfinementFixture(t)
	policy, err := json.Marshal(shimPolicy(t, f.environment(t, "codex"), "codex"))
	if err != nil {
		t.Fatal(err)
	}
	runtimeDir, err := os.MkdirTemp("", "bus")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtimeDir) })
	if err := os.Mkdir(filepath.Join(runtimeDir, "systemd"), 0o700); err != nil {
		t.Fatal(err)
	}
	reached := make(chan string, 100)
	for _, name := range []string{"systemd/private", "bus", "system"} {
		listener, err := net.Listen("unix", filepath.Join(runtimeDir, name))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		go func() {
			for {
				connection, err := listener.Accept()
				if err != nil {
					return
				}
				reached <- name
				_ = connection.Close()
			}
		}()
	}
	for _, command := range []string{"systemctl --user stop posse-stand-in.service", "systemd-run --user true", "loginctl list-sessions"} {
		child := exec.Command(os.Args[0], "-test.run=^TestConfinedSessionChild$")
		child.Env = append(os.Environ(), "POSSE_TEST_SESSION_POLICY="+string(policy), "POSSE_TEST_SESSION_COMMAND="+command, "XDG_RUNTIME_DIR="+runtimeDir,
			"DBUS_SESSION_BUS_ADDRESS=unix:path="+filepath.Join(runtimeDir, "bus"), "DBUS_SYSTEM_BUS_ADDRESS=unix:path="+filepath.Join(runtimeDir, "system"))
		output, err := child.CombinedOutput()
		if err == nil {
			t.Errorf("%s succeeded in a confined Worker: %s", command, output)
		}
		select {
		case name := <-reached:
			t.Errorf("%s reached the User's %s socket: %s", command, name, output)
		default:
		}
	}
}

func TestConfinedSessionChild(t *testing.T) {
	encoded := os.Getenv("POSSE_TEST_SESSION_POLICY")
	if encoded == "" {
		t.Skip("run by TestConfinedWorkerCannotReachUserSession")
	}
	var policy confine.Policy
	if err := json.Unmarshal([]byte(encoded), &policy); err != nil {
		t.Fatal(err)
	}
	t.Fatal(confine.Exec(policy, "/bin/sh", []string{"sh", "-c", os.Getenv("POSSE_TEST_SESSION_COMMAND")}, os.Environ()))
}
