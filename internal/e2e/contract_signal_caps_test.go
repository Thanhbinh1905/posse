//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestContractSignalSummariesStayCappedAndSkillsGuidanceMatchesGate(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	f.ok(t, f.repo, f.env, "config", "set", "skills.change", `["posse-diagnose"]`)
	longNote := strings.Repeat("fail detail ", 1100)
	for _, tc := range []struct {
		id, verb string
	}{
		{"t1", "fail"}, {"t2", "ask"}, {"t3", "done"},
	} {
		task := f.start(t, tc.id, "change", "")
		launch := readTestFile(t, fmt.Sprintf("%s/projects/shop/tasks/%s/launch.md", f.home, tc.id))
		if !strings.Contains(launch, "read and invoke it even when diagnosis does not apply") || strings.Contains(launch, "skip diagnosis") {
			t.Fatalf("launch guidance conflicts with skills_unused gate: %s", launch)
		}
		env := f.workerEnv(t, task)
		if tc.id == "t1" {
			// A waiting instruction comes back even when a done check would refuse.
			busy := exec.Command("herdr", "pane", "report-agent", task.Pane, "--source", "posse.fake", "--agent", "claude", "--state", "working")
			busy.Env = f.env
			if out, err := busy.CombinedOutput(); err != nil {
				t.Fatalf("mark Worker busy: %v\n%s", err, out)
			}
			f.ok(t, f.repo, f.leadEnv, "send", "t1", "Skip the redesign", "--queue")
			if out, err := f.command(t, task.Worktree, env, "signal", "done", "Redesign complete"); err == nil || !strings.Contains(out, "Skip the redesign") {
				t.Fatalf("done did not return the waiting instruction before its checks: %v\n%s", err, out)
			}
			out, err := f.command(t, task.Worktree, env, "signal", "done", "Redesign complete")
			if err == nil || !strings.Contains(out, "skills_unused") || !strings.Contains(out, "state why you stopped") {
				t.Fatalf("skills_unused did not explain the required skill use and summary, err=%v output=%s", err, out)
			}
		}
		f.ok(t, task.Worktree, env, "_event", "pi", "tool_call", `{"toolName":"read","input":{"path":"/skills/posse-diagnose/SKILL.md"}}`)
		note := longNote
		if tc.verb == "done" {
			f.commit(t, task, "change.txt")
		}
		f.ok(t, task.Worktree, env, "signal", tc.verb, note)

		db, err := store.OpenReadOnly(f.home)
		if err != nil {
			t.Fatal(err)
		}
		project, err := db.ProjectByRoot(context.Background(), f.repo)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		taskRecord, err := db.Task(context.Background(), project.ID, tc.id)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		notices, err := db.Notices(context.Background(), project.ID, false)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		found := false
		for _, notice := range notices {
			if notice.TaskID != taskRecord.ID || notice.Kind != map[string]string{"done": "task_done", "ask": "task_question", "fail": "task_failed"}[tc.verb] {
				continue
			}
			found = true
			if len(notice.Summary) > 2048 || !strings.HasSuffix(notice.Summary, fmt.Sprintf("[truncated; full note: posse status %s]", tc.id)) {
				db.Close()
				t.Fatalf("%s Notice bytes=%d suffix=%q", tc.verb, len(notice.Summary), notice.Summary[max(0, len(notice.Summary)-100):])
			}
		}
		if !found {
			db.Close()
			t.Fatalf("%s Notice not found", tc.verb)
		}
		signals, err := db.TaskSignals(context.Background(), taskRecord.ID, 10)
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(signals) == 0 || signals[len(signals)-1].Note != note {
			t.Fatalf("full %s note was not retained", tc.verb)
		}
	}
}
