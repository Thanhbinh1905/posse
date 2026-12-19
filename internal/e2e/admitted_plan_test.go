//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestRelaunchUsesCurrentModelOfAdmittedProfile(t *testing.T) {
	t.Parallel()
	f := reviewIdentityFixture(t)
	if code, output := startReviewIdentityTask(t, f, "Model change", "author", ""); code != 0 {
		t.Fatal(output)
	}
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "profiles.author.model", "edited-model")
	if code, output := runReviewIdentityCLI(t, f, "relaunch", "t1"); code != 0 {
		t.Fatal(output)
	}
	status := runPosse(t, f.binary, f.repo, f.leadEnv, "status", "t1", "--json")
	var fields map[string]any
	if err := json.Unmarshal([]byte(status), &fields); err != nil || fields["profile"] != "author" || fields["model"] != "edited-model" || fields["harness"] != "claude" || fields["usage"] != nil {
		t.Fatalf("status after relaunch: %s (%v)", status, err)
	}
}

func TestAdmittedPublishUsesSelectedBriefInsteadOfMutableCopy(t *testing.T) {
	t.Parallel()
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	briefPath := filepath.Join(fixture.root, "change.md")
	original := "---\ntype: change\ntitle: PR lifecycle change\ndone_when: committed change exists\nticket: 12\nrefs: [18]\n---\nCreate a committed change.\n"
	if err := os.WriteFile(briefPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.runStartWithStoreBusyRetry(t, briefPath, "pr-lifecycle-change")
	stored := filepath.Join(fixture.home, "projects", "shop", "tasks", "t1", "brief.md")
	edited := strings.ReplaceAll(strings.ReplaceAll(original, "ticket: 12", "ticket: 999"), "refs: [18]", "refs: [998]")
	if err := os.WriteFile(stored, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fixture.root, "signal-gates", "t1"), []byte("release\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.waitTaskState(t, "t1", stateDone)
	calls := readTestFile(t, fixture.ghLog)
	if !strings.Contains(calls, "Closes #12") || !strings.Contains(calls, "Refs #18") || strings.Contains(calls, "Closes #999") || strings.Contains(calls, "Refs #998") {
		t.Fatalf("publish followed mutable Brief instead of admitted inputs: %s", calls)
	}
}

func TestFrozenPre1332BriefRemainsReadableByCLI(t *testing.T) {
	t.Parallel()
	fixture := newPRLifecycleFixture(t)
	defer fixture.db.Close()
	briefPath := filepath.Join(fixture.root, "change.md")
	original := "---\ntype: change\ntitle: Historical issue reference\ndone_when: committed change exists\nticket: 12\n---\nCreate a committed change.\n"
	if err := os.WriteFile(briefPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture.runStartWithStoreBusyRetry(t, briefPath, "historical-brief")
	task := fixture.mustTask(t, "t1")
	plan, err := task.AdmittedPlan()
	if err != nil || plan == nil {
		t.Fatalf("load admitted plan: %v", err)
	}
	pre1332 := strings.Replace(original, "committed change exists", "Fix issue #1044", 1)
	plan.Inputs[0] = store.Select("brief", plan.Inputs[0].Source, []byte(pre1332))
	plan.AdmittedSHA256 = ""
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.db.ExecContext(context.Background(), `UPDATE tasks SET plan_json=? WHERE id=?`, string(encoded), task.ID); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{}, {"status"}, {"status", "t1"}} {
		command := exec.Command(fixture.binary, args...)
		command.Dir, command.Env = fixture.repo, fixture.leadEnv
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("posse %s failed: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
}

func TestWorkerAdmittedStatusDoesNotRecoverOrExposeSibling(t *testing.T) {
	t.Parallel()
	fixture := reviewIdentityFixture(t)
	if code, output := startReviewIdentityTask(t, fixture, "Own candidate", "author", ""); code != 0 {
		t.Fatalf("start: code=%d %s", code, output)
	}
	own := fixture.mustTask(t, "t1")
	ctx := context.Background()
	siblingID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 2, Type: "research", Title: "Private sibling", Profile: "sibling-profile"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.StartAction(ctx, fixture.project.ID, siblingID, "start", "done:task.create", "{}", 999999); err != nil {
		t.Fatal(err)
	}
	before, err := fixture.db.Actions(ctx, fixture.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	workerEnv := setEnv(fixture.env, "HERDR_PANE_ID", own.PaneID)
	workerEnv = setEnv(workerEnv, "POSSE_WORKER_HOME", fixture.home)
	// No server is reachable, and the current config is deliberately invalid.
	workerEnv = setEnv(workerEnv, "HERDR_SOCKET_PATH", filepath.Join(fixture.root, "not-running.sock"))
	if err := os.WriteFile(filepath.Join(fixture.home, "config.toml"), []byte("invalid TOML ["), 0o600); err != nil {
		t.Fatal(err)
	}
	output := runPosse(t, fixture.binary, own.WorktreePath, workerEnv, "status", "--json")
	var view struct {
		Task      string     `json:"task"`
		Admission string     `json:"admission"`
		Plan      store.Plan `json:"plan"`
	}
	if err := json.Unmarshal([]byte(output), &view); err != nil {
		t.Fatal(err)
	}
	if view.Task != "t1" || view.Admission != "admitted" || view.Plan.Version != store.Version || strings.Contains(output, "sibling-profile") {
		t.Fatalf("status exposed sibling or lost admission: %s", output)
	}
	command := exec.Command(fixture.binary, "status", "t2")
	command.Dir, command.Env = own.WorktreePath, workerEnv
	if output, err := command.CombinedOutput(); err == nil || !strings.Contains(string(output), "only its own status") {
		t.Fatalf("Worker selected sibling: %v %s", err, output)
	}
	after, err := fixture.db.Actions(ctx, fixture.project.ID)
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("status recovered or cleaned sibling: %#v %v", after, err)
	}
}
