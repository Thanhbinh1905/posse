//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func Test014MalformedConfigRetainsFilenameAndErrorCode(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stopBackgroundWatch(t, f)
	path := filepath.Join(f.home, "projects", f.project.Name, "config.toml")
	if err := os.WriteFile(path, []byte("[defaults\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".vocabulary"); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "config", "show", "--project", f.project.Name)
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	var failure struct {
		Code    string   `json:"code"`
		Message string   `json:"message"`
		Help    []string `json:"help"`
	}
	decodeErr := json.Unmarshal(decodeE2ECLIOutput(t, output), &failure)
	if err == nil || decodeErr != nil || failure.Code != "config_invalid" || !strings.Contains(failure.Message, path) || !strings.Contains(strings.Join(failure.Help, " "), "Edit the named config file") {
		t.Fatalf("malformed upgrade config lost diagnostics: %v %s", err, output)
	}
}
