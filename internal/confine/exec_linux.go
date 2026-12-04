//go:build linux

package confine

import (
	"runtime"
	"strings"
	"syscall"
)

func Exec(policy Policy, executable string, args, env []string) error {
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
