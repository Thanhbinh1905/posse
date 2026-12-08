//go:build linux

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestStableProcessIDsDropsProcessesThatDoNotSurviveRescan(t *testing.T) {
	for _, test := range []struct {
		first []int
		next  []int
		want  []int
	}{
		{first: []int{10, 20}, next: []int{20, 30}, want: []int{20}},
		{first: []int{10}, next: nil, want: nil},
	} {
		got := stableProcessIDs(test.first, test.next)
		if len(got) != len(test.want) {
			t.Fatalf("stableProcessIDs(%v, %v) = %v, want %v", test.first, test.next, got, test.want)
		}
		for i := range got {
			if got[i] != test.want[i] {
				t.Fatalf("stableProcessIDs(%v, %v) = %v, want %v", test.first, test.next, got, test.want)
			}
		}
	}
}

func TestStableTaskProcessesDropsProcessesThatDoNotSurviveRescan(t *testing.T) {
	first := []taskProcessDetail{{PID: 10}, {PID: 20}, {PID: 30}}
	got := stableTaskProcesses(first, func() []taskProcessDetail { return []taskProcessDetail{{PID: 10}, {PID: 30}, {PID: 40}} })
	if len(got) != 2 || got[0].PID != 10 || got[1].PID != 30 {
		t.Fatalf("stable processes = %#v, want PIDs 10 and 30", got)
	}
	if got := stableTaskProcesses(nil, func() []taskProcessDetail { t.Fatal("rescanned an empty set"); return nil }); got != nil {
		t.Fatalf("empty set = %#v", got)
	}
}

func TestSandboxProcessStartedBefore(t *testing.T) {
	pid := os.Getpid()
	if !sandboxProcessStartedBefore(pid, time.Now().Add(time.Hour)) {
		t.Fatal("running test process should predate a future instant")
	}
	if sandboxProcessStartedBefore(pid, time.Now().Add(-24*time.Hour)) {
		t.Fatal("running test process should not predate yesterday")
	}
	if sandboxProcessStartedBefore(1<<30, time.Now()) {
		t.Fatal("missing process must be treated as new")
	}
}

func TestTeardownBlockedNoticeIgnoresProcessesInAReleasedSandbox(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", filepath.Join(root, "repo"), "main")
	if err != nil {
		t.Fatal(err)
	}
	released := t.TempDir()
	held := t.TempDir()
	// The pane shell of another Task now working in the Sandbox this Task released.
	startSleepIn(t, released)
	addTask := func(seq int, path, mountState string) store.Task {
		t.Helper()
		taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: seq, Type: "change", Title: "Work", State: store.StateSpawning, MergeMode: "pr", WorktreePath: path})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, store.StateMerged, taskID); err != nil {
			t.Fatal(err)
		}
		var owner any
		if mountState == "held" {
			owner = taskID
		}
		result, err := db.ExecContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id,acquired_at,released_at) VALUES(?,?,?,?,?,0,0)`, project.ID, seq, path, mountState, owner)
		if err != nil {
			t.Fatal(err)
		}
		if mountState == "held" {
			sandboxID, err := result.LastInsertId()
			if err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateTaskSandboxPath(ctx, taskID, sandboxID, path); err != nil {
				t.Fatal(err)
			}
		}
		task, err := db.TaskByID(ctx, project.ID, taskID)
		if err != nil {
			t.Fatal(err)
		}
		return task
	}
	finished := addTask(1, released, "idle")
	holder := addTask(2, held, "held")
	service := testService(home, nil)
	cause := errors.New("branch removal failed")
	if err := service.recordTeardownBlocked(ctx, db, project, finished, cause); err != nil {
		t.Fatal(err)
	}
	blocker := exec.Command("sleep", "60")
	blocker.Dir = held
	if err := blocker.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = blocker.Process.Kill()
		_, _ = blocker.Process.Wait()
	}()
	pid := blocker.Process.Pid
	matchingCause := axi.Failure("sandbox_process_not_owned", fmt.Sprintf("Task pane w1D8:p2 shell PID %d no longer matches its recorded shell image: identity changed", pid), false)
	incompleteData, err := json.Marshal(map[string]any{"cause": matchingCause.Error(), "blocker_pids": []int{pid}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: holder.ID, Kind: "teardown_incomplete", Summary: "Work teardown incomplete", DataJSON: string(incompleteData)}); err != nil {
		t.Fatal(err)
	}
	open, err := db.Notices(ctx, project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range open {
		if notice.TaskID == holder.ID && notice.Kind == "teardown_incomplete" {
			if _, err := db.AckNotices(ctx, project.ID, []string{fmt.Sprint(notice.ID)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := service.recordTeardownBlocked(ctx, db, project, holder, matchingCause); err != nil {
		t.Fatal(err)
	}
	open, err = db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Kind != "teardown_incomplete" || open[0].AckedAt == 0 {
		t.Fatalf("blocked report duplicated an acknowledged incomplete Notice: %#v", open)
	}
	holder.Title = "Renamed work"
	if err := service.recordTeardownIncomplete(ctx, db, project, holder, matchingCause); err != nil {
		t.Fatal(err)
	}
	if err := service.recordTeardownBlocked(ctx, db, project, holder, errors.New("pane close failed")); err != nil {
		t.Fatal(err)
	}
	open, err = db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || open[0].Kind != "teardown_incomplete" || open[0].AckedAt == 0 {
		t.Fatalf("same unresolved blocker produced another Notice after acknowledgement: %#v", open)
	}
	if err := service.recordTeardownIncomplete(ctx, db, project, holder, errors.New("unrelated cleanup step failed")); err != nil {
		t.Fatal(err)
	}
	open, err = db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	unrelatedShown := false
	for _, notice := range open {
		if notice.TaskID == holder.ID && notice.Kind == "teardown_incomplete" && strings.Contains(notice.Summary, "unrelated cleanup step failed") {
			unrelatedShown = true
		}
	}
	if !unrelatedShown {
		t.Fatalf("an unrelated incomplete failure was hidden by the process blocker: %#v", open)
	}
	blockedFirstPath := t.TempDir()
	blockedFirst := addTask(3, blockedFirstPath, "held")
	blockedFirstProcess := exec.Command("sleep", "60")
	blockedFirstProcess.Dir = blockedFirstPath
	if err := blockedFirstProcess.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = blockedFirstProcess.Process.Kill()
		_, _ = blockedFirstProcess.Process.Wait()
	}()
	blockedFirstCause := axi.Failure("sandbox_process_not_owned", fmt.Sprintf("Task pane w1D8:p3 shell PID %d no longer matches its recorded shell image", blockedFirstProcess.Process.Pid), false)
	if err := service.recordTeardownBlocked(ctx, db, project, blockedFirst, blockedFirstCause); err != nil {
		t.Fatal(err)
	}
	if err := service.recordTeardownIncomplete(ctx, db, project, blockedFirst, blockedFirstCause); err != nil {
		t.Fatal(err)
	}
	blockedFirstNotices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, notice := range blockedFirstNotices {
		if notice.TaskID == blockedFirst.ID && (notice.Kind == "teardown_blocked" || notice.Kind == "teardown_incomplete") {
			count++
			if notice.Kind != "teardown_blocked" {
				t.Fatalf("incomplete retry changed the existing blocked Notice: %#v", notice)
			}
		}
	}
	if count != 1 {
		t.Fatalf("blocked-first retry produced %d Notices, want one: %#v", count, blockedFirstNotices)
	}
	for _, notice := range open {
		if notice.TaskID == holder.ID && notice.Kind == "teardown_incomplete" && strings.Contains(notice.Summary, "unrelated cleanup step failed") {
			if _, err := db.AckNotices(ctx, project.ID, []string{fmt.Sprint(notice.ID)}); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := service.recordTeardownBlocked(ctx, db, project, holder, errors.New("pane close failed")); err != nil {
		t.Fatal(err)
	}
	open, err = db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range open {
		if notice.TaskID == holder.ID && (notice.Kind == "teardown_blocked" || notice.Kind == "teardown_incomplete") && notice.AckedAt == 0 {
			t.Fatalf("alternating report created another actionable Notice: %#v", notice)
		}
	}
	changed := exec.Command("sleep", "60")
	changed.Dir = held
	if err := changed.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = changed.Process.Kill()
		_, _ = changed.Process.Wait()
	}()
	if err := service.recordTeardownBlocked(ctx, db, project, holder, cause); err != nil {
		t.Fatal(err)
	}
	open, err = db.Notices(ctx, project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	changedNotice := false
	for _, notice := range open {
		if notice.TaskID == holder.ID && notice.Kind == "teardown_blocked" && strings.Contains(notice.Summary, fmt.Sprintf("PID %d", changed.Process.Pid)) {
			changedNotice = true
		}
	}
	if !changedNotice {
		t.Fatalf("changed blocker did not raise a new Notice: %#v", open)
	}
	if err := changed.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := changed.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	blocked := map[int64]string{}
	for _, notice := range notices {
		if notice.Kind == "teardown_blocked" {
			blocked[notice.TaskID] = notice.Summary
		}
	}
	if summary, found := blocked[finished.ID]; found {
		t.Fatalf("a process in the released Sandbox was attributed to t1: %s", summary)
	}
	if !strings.Contains(blocked[holder.ID], fmt.Sprintf("PID %d", pid)) {
		t.Fatalf("a process in the Sandbox t2 holds (PID %d) was not reported: %#v", pid, blocked)
	}
	if err := blocker.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, err := blocker.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := service.recordTeardownBlocked(ctx, db, project, holder, cause); err != nil {
		t.Fatal(err)
	}
	open, err = db.Notices(ctx, project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := db.UndeliveredNotices(ctx, project.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range append(open, pending...) {
		if notice.TaskID == holder.ID && notice.Kind == "teardown_blocked" {
			t.Fatalf("cleared teardown blocker remained open or undelivered: %#v", notice)
		}
	}
	replacement := exec.Command("sleep", "60")
	replacement.Dir = held
	if err := replacement.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = replacement.Process.Kill()
		_, _ = replacement.Process.Wait()
	}()
	if err := service.recordTeardownBlocked(ctx, db, project, holder, cause); err != nil {
		t.Fatal(err)
	}
	open, err = db.Notices(ctx, project.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	foundReplacement := false
	for _, notice := range open {
		if notice.TaskID == holder.ID && notice.Kind == "teardown_blocked" && strings.Contains(notice.Summary, fmt.Sprintf("PID %d", replacement.Process.Pid)) {
			foundReplacement = true
		}
	}
	if !foundReplacement {
		t.Fatalf("new blocker did not raise an open teardown Notice: %#v", open)
	}
}
