//go:build e2e

package e2e

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

type t205PRFixture struct {
	*prLifecycleFixture
	task      store.Task
	workerEnv []string
	forge     string
}

func TestPublishDirtyBranch(t *testing.T) {
	f := t205NewPRFixture(t, "github")
	if err := os.WriteFile(filepath.Join(f.task.WorktreePath, "draft"), []byte("unfinished"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err := f.publish(t, f.workerEnv, "committed change")
	t.Log(out)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(f.binary, "signal", "done", "committed change", "--pr", f.state(t)["url"])
	cmd.Dir, cmd.Env = f.task.WorktreePath, f.workerEnv
	facts, err := cmd.CombinedOutput()
	t.Log(string(facts))
	if err != nil || !strings.Contains(string(facts), "uncommitted_changes") {
		t.Fatalf("missing dirty fact: %v", err)
	}
}

func t205NewPRFixture(t *testing.T, forge string) *t205PRFixture {
	t.Helper()
	f := newPRLifecycleFixture(t)
	t.Cleanup(func() { _ = f.db.Close() })
	if forge == "gitlab" {
		origin := "https://git.example.com/group/sub/shop.git"
		gitTest(t, f.env, f.repo, "remote", "set-url", "origin", origin)
		gitTest(t, f.env, f.repo, "config", "url.file://"+f.remote+".insteadOf", origin)
		if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "config.toml"), []byte("[defaults]\nforge = \"gitlab\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not locate offline forge fixture")
	}
	script, err := os.ReadFile(filepath.Join(filepath.Dir(file), "testdata", "t205_fake_forge.py"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gh", "glab"} {
		if err := os.WriteFile(filepath.Join(f.root, "bin", name), script, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	brief := filepath.Join(f.root, "change.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: PR lifecycle change\ndone_when: committed change exists\n---\nReview fixture.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "pr-lifecycle-change")
	task := f.mustTask(t, "t1")
	readyPath := filepath.Join(f.root, "worker-ready-t1")
	if !waitForCondition(15*time.Second, func() bool {
		if strings.TrimSpace(gitTest(t, f.env, task.WorktreePath, "rev-list", "--count", task.BaseRef+".."+task.Branch)) != "1" {
			return false
		}
		_, err := os.Stat(readyPath)
		return err == nil
	}) {
		t.Fatal("Worker did not finish its initial commit")
	}
	env := setEnv(f.leadEnv, "HERDR_PANE_ID", task.PaneID)
	env = setEnv(env, "HERDR_WORKSPACE_ID", task.HerdrWorkspaceID)
	env = setEnv(env, "POSSE_WORKER_HOME", f.home)
	return &t205PRFixture{prLifecycleFixture: f, task: task, workerEnv: env, forge: forge}
}

func (f *t205PRFixture) publish(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	command := exec.Command(f.binary, append([]string{"publish"}, args...)...)
	command.Dir, command.Env = f.task.WorktreePath, env
	output, err := command.CombinedOutput()
	return string(output), err
}

func (f *t205PRFixture) publishOK(t *testing.T, args ...string) {
	t.Helper()
	if output, err := f.publish(t, f.workerEnv, args...); err != nil {
		t.Fatalf("publish %v: %v\n%s", args, err, output)
	}
}

func (f *t205PRFixture) statePath() string {
	return filepath.Join(f.root, "t199-forge.json")
}

func (f *t205PRFixture) state(t *testing.T) map[string]string {
	t.Helper()
	var state map[string]string
	if err := json.Unmarshal([]byte(readTestFile(t, f.statePath())), &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func (f *t205PRFixture) body(t *testing.T) string {
	t.Helper()
	state := f.state(t)
	key := "body"
	if f.forge == "gitlab" {
		key = "description"
	}
	return state[key]
}
