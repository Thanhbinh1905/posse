//go:build linux

package confine

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

func Exec(policy Policy, executable string, args, env []string) error {
	env, err := privateRuntimeEnvironment(env, policy.RuntimeDir)
	if err != nil {
		return err
	}
	runtime.LockOSThread()
	if err := apply(policy); err != nil {
		runtime.UnlockOSThread()
		return err
	}
	return syscall.Exec(executable, args, markedEnvironment(env, policy.Home))
}

func markedEnvironment(env []string, home string) []string {
	marked := make([]string, 0, len(env)+1)
	for _, value := range env {
		if strings.HasPrefix(value, MarkerEnv+"=") {
			continue
		}
		marked = append(marked, value)
	}
	return append(marked, MarkerEnv+"="+home)
}

// privateRuntimeEnvironment hides the sockets that can end the User's session:
// `systemctl --user` finds its manager only through XDG_RUNTIME_DIR, and logind
// answers on the system bus. The session bus stays reachable because gh reads
// its token from the keyring there.
func privateRuntimeEnvironment(env []string, dir string) ([]string, error) {
	if dir == "" {
		return env, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create the private runtime directory: %w", err)
	}
	get := func(key string) string {
		for _, entry := range env {
			if value, found := strings.CutPrefix(entry, key+"="); found {
				return value
			}
		}
		return ""
	}
	private := slices.Clone(env)
	set := func(key, value string) {
		private = slices.DeleteFunc(private, func(entry string) bool { return strings.HasPrefix(entry, key+"=") })
		private = append(private, key+"="+value)
	}
	if user := get("XDG_RUNTIME_DIR"); user != "" {
		if display := get("WAYLAND_DISPLAY"); display != "" && !filepath.IsAbs(display) {
			set("WAYLAND_DISPLAY", filepath.Join(user, display))
		}
		bus := filepath.Join(user, "bus")
		if _, err := os.Stat(bus); err == nil && get("DBUS_SESSION_BUS_ADDRESS") == "" {
			set("DBUS_SESSION_BUS_ADDRESS", "unix:path="+bus)
		}
	}
	set("XDG_RUNTIME_DIR", dir)
	set("DBUS_SYSTEM_BUS_ADDRESS", "unix:path="+filepath.Join(dir, "no-system-bus"))
	return private, nil
}
