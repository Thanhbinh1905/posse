//go:build e2e

package e2e

import (
	"os/exec"
	"strings"
	"testing"
)

func requireFailureCode(t *testing.T, failed bool, output, want string) {
	t.Helper()
	if !failed || !strings.Contains(output, want) {
		t.Fatalf("want failure containing %q, got failed=%t output=%s", want, failed, output)
	}
}

func runPosseExpectingFailure(t *testing.T, f *workerTabsFixture, dir string, env []string, want string, args ...string) {
	t.Helper()
	command := exec.Command(f.binary, args...)
	command.Dir, command.Env = dir, env
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), want) {
		t.Fatalf("posse %v: want failure containing %q, got err=%v output=%s", args, want, err, output)
	}
}
