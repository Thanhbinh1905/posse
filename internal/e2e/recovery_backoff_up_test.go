//go:build e2e

package e2e

import (
	"os"
	"strconv"
	"strings"
	"testing"
)

// A detached Lead startup finalizer can outlive this isolated fixture. Stop
// only finalizers whose environment points into the fixture root.
func stopIsolatedFinalizers(t *testing.T, root string) {
	t.Helper()
	details, err := fixtureProcessDetails(root)
	if err != nil {
		t.Errorf("inspect isolated processes: %v", err)
		return
	}
	for _, detail := range details {
		if !strings.Contains(detail, "_finalize-lead") {
			continue
		}
		pidText, _, _ := strings.Cut(detail, ":")
		pid, err := strconv.Atoi(pidText)
		if err != nil {
			t.Errorf("parse isolated Lead finalizer PID %q: %v", pidText, err)
			continue
		}
		process, err := os.FindProcess(pid)
		if err == nil {
			_ = process.Kill()
		}
	}
}
