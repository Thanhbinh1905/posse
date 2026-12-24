//go:build e2e

package e2e

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartSkipsInaccessibleSubmoduleAndFailedStartCloses(t *testing.T) {
	f := newIntentCLIHarness(t).newProject(t, "submodules")
	for key, value := range map[string]string{"GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": "protocol.file.allow", "GIT_CONFIG_VALUE_0": "always"} {
		f.env = setEnv(f.env, key, value)
	}
	for _, name := range []string{"gone", "good"} {
		remote := filepath.Join(f.root, name+".git")
		initRepository(t, filepath.Join(f.root, name), remote, f.env)
		gitTest(t, f.env, f.repo, "submodule", "add", "-b", "main", remote, "vendor/"+name)
	}
	gitTest(t, f.env, f.repo, "commit", "-qm", "add submodules")
	if err := os.Rename(filepath.Join(f.root, "gone.git"), filepath.Join(f.root, "hidden.git")); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(f.root, "brief.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: Submodules\ndone_when: the Worker launches\n---\nWork.\n", 0o600)
	if code, out := f.run(t, "", "start", "--brief", brief); code != 0 || !strings.Contains(out, "submodule vendor/gone is not checked out") {
		t.Fatalf("start with an inaccessible submodule: %d %s", code, out)
	}
	if files, _ := filepath.Glob(filepath.Join(f.home, "tasks", "submodules", "t1", "submodules", "vendor", "good", "*")); len(files) == 0 {
		t.Fatal("the accessible submodule has no files")
	}
	gitTest(t, f.env, filepath.Join(f.repo, "vendor", "good"), "commit", "-q", "--allow-empty", "-m", "unpushed")
	gitTest(t, f.env, f.repo, "commit", "-qam", "record an unpushed submodule commit")
	if code, out := f.run(t, "", "start", "--brief", brief); code == 0 || !strings.Contains(out, "sandbox_setup_failed") || !strings.Contains(out, "vendor/good") {
		t.Fatalf("start with a missing submodule commit: %d %s", code, out)
	}
	if code, out := f.run(t, "", "close", "t2"); code != 0 {
		t.Fatalf("close a Task that never ran: %d %s", code, out)
	}
}
