//go:build e2e

package e2e

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPreBaselineDatabaseIsRefusedWithArchiveRollback(t *testing.T) {
	f := newPRLifecycleFixture(t)
	for _, statement := range []string{`DELETE FROM goose_db_version WHERE version_id > 0`, `INSERT INTO goose_db_version(version_id,is_applied) VALUES(54,1)`} {
		if _, err := f.db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}

	command := exec.Command(f.binary, "status", "--all")
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "schema version 54, from before the baseline") || !strings.Contains(string(output), "<home>/archive/posse-<timestamp>.db") || !strings.Contains(string(output), "posse.prev") {
		t.Fatalf("posse status --all on a pre-baseline home: err=%v output=%s", err, output)
	}
}
