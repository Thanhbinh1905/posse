//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"testing"
)

func installGreenhouseAvailabilityStub(t *testing.T, binDir string) {
	t.Helper()
	path := filepath.Join(binDir, "greenhouse")
	if _, err := os.Stat(path); err == nil {
		return
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 127\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func setFixtureDelivery(t *testing.T, binary, cwd string, env []string, delivery, project string) {
	t.Helper()
	args := []string{"config", "set", "defaults.delivery", delivery}
	if project != "" {
		args = append(args, "--project", project)
	}
	runPosse(t, binary, cwd, env, args...)
}
