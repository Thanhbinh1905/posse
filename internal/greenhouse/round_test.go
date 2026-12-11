package greenhouse

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSettledInspectionKeepsPendingRecord(t *testing.T) {
	worktree := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"config", "user.email", "test@example.com"}, {"config", "user.name", "Test"}} {
		command := exec.Command("git", args...)
		command.Dir = worktree
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	if err := os.WriteFile(filepath.Join(worktree, "file"), []byte("content"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "file"}, {"commit", "-q", "-m", "test"}} {
		command := exec.Command("git", args...)
		command.Dir = worktree
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	head, err := worktreeHead(context.Background(), worktree)
	if err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(t.TempDir(), "review.pending")
	if err := os.WriteFile(pending, []byte("pending"), 0o600); err != nil {
		t.Fatal(err)
	}
	result, ok, err := settledInspection(context.Background(), Round{Worktree: worktree}, "shop/t1/shop/r2", response{
		RunID: "run", HostResult: &HostResult{Grant: "shop/t1/shop/r2", Head: head, Current: true, Verdict: "findings"},
	})
	if err != nil || !ok || result.Outcome != Settled {
		t.Fatalf("settled inspection = %+v, %t, %v", result, ok, err)
	}
	if _, err := os.Stat(pending); err != nil {
		t.Fatalf("settled inspection removed pending request before the caller records its Verdict: %v", err)
	}
}

func TestSettledInspectionRejectsTerminalStatusEvenWithVerdict(t *testing.T) {
	for _, status := range []string{"cancelled", "failed", "inconclusive", "timeout", "timed-out", "unconfigured", "refused"} {
		t.Run(status, func(t *testing.T) {
			result, found, err := settledInspection(context.Background(), Round{}, "grant", response{
				HostResult: &HostResult{Grant: "grant", Status: status, Reason: "review did not complete", Verdict: "clean", Current: true},
			})
			var terminalErr *TerminalReviewError
			if found || !errors.As(err, &terminalErr) || terminalErr.Status != status || terminalErr.Reason != "review did not complete" {
				t.Fatalf("settledInspection = %+v, %t, %v; want terminal failure for %q", result, found, err, status)
			}
		})
	}
}

func TestTerminalReviewErrorRecognizesOnlyValidFailureResets(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure *HostFailure
		kind    string
	}{
		{name: "quota with reset", failure: &HostFailure{Kind: "quota_exhausted", ResetAt: "2030-01-02T03:04:05Z"}, kind: "quota_exhausted"},
		{name: "quota without reset", failure: &HostFailure{Kind: "quota_exhausted"}, kind: "quota_exhausted"},
		{name: "invalid reset", failure: &HostFailure{Kind: "quota_exhausted", ResetAt: "tomorrow"}},
		{name: "unknown kind", failure: &HostFailure{Kind: "unknown", ResetAt: "2030-01-02T03:04:05Z"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := terminalReviewError(&HostResult{Status: "inconclusive", Failure: tc.failure})
			var terminal *TerminalReviewError
			if !errors.As(err, &terminal) || terminal.Kind != tc.kind {
				t.Fatalf("terminal error = %#v; want kind %q", terminal, tc.kind)
			}
		})
	}
}

func TestReviewReturnsTerminalResultFromFailedAttachInspection(t *testing.T) {
	dir := t.TempDir()
	worktree := filepath.Join(dir, "worktree")
	for _, args := range [][]string{{"init", "-q", worktree}, {"-C", worktree, "config", "user.email", "test@example.com"}, {"-C", worktree, "config", "user.name", "Test"}, {"-C", worktree, "commit", "-q", "--allow-empty", "-m", "new head"}} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	binary := filepath.Join(dir, "greenhouse")
	script := `#!/bin/sh
request=$(cat)
case "$request" in
*'"op":"attach"'*) printf '%s\n' '{"version":2,"outcome":"refused","error":"attach failed"}' ;;
*'"op":"inspect"'*) printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","host_result":{"grant":"shop/t1/shop/r2","head":"old-head","status":"inconclusive","reason":"review timed out","verdict":"clean","current":true}}' ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	home := "h"
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command("sleep", "60")
	daemon.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	if err := os.WriteFile(filepath.Join(home, "pid"), []byte(strconv.Itoa(daemon.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(home, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	state, err := json.Marshal(DaemonState{PID: daemon.Process.Pid, Binary: binary, Range: Range{Min: 1, Max: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, stateFile), state, 0o600); err != nil {
		t.Fatal(err)
	}
	pending := "review.pending.json"
	if err := os.WriteFile(pending, []byte(`{"grant":"shop/t1/shop/r2","request":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TASK_ID", "")
	d := &Daemon{Binary: binary, Home: home, InTask: func(int) bool { return false }}
	result, err := d.Review(context.Background(), Round{
		Worktree: worktree, Host: Host{Name: "shop", ID: "shop/t1/shop"}, Pending: pending,
	})
	var terminalErr *TerminalReviewError
	if !errors.As(err, &terminalErr) || terminalErr.Status != "inconclusive" || terminalErr.Reason != "review timed out" {
		t.Fatalf("Review error = %v; want terminal status and reason", err)
	}
	if result.Grant != "shop/t1/shop/r2" {
		t.Fatalf("Review result grant = %q, want consumed grant shop/t1/shop/r2", result.Grant)
	}
	if _, err := os.Stat(pending); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pending review still exists: %v", err)
	}
}

func TestSpentGrantIsRecognizedWhenSettledResultWasNotIngested(t *testing.T) {
	inspected := response{
		Run:        &run{HostGrants: []string{"greenhouse/t143/greenhouse/r1", "greenhouse/t143/greenhouse/r2"}},
		HostResult: &HostResult{Grant: "greenhouse/t143/greenhouse/r2", Head: "old-head", Verdict: "findings", Status: "settled"},
	}
	if !grantWasUsed(nil, inspected, "greenhouse/t143/greenhouse/r2") {
		t.Fatal("spent r2 was not recognized from Greenhouse state")
	}
	if got := nextGrantNumberFromResponse(inspected); got != 3 {
		t.Fatalf("next grant number = %d, want r3 after unrecorded settled r2", got)
	}
	if got := nextGrantNumberFromResponse(response{HostResult: inspected.HostResult}); got != 3 {
		t.Fatalf("next grant number without run metadata = %d, want r3 from settled r2", got)
	}
}

func TestActiveGrantIsNotMistakenForSpent(t *testing.T) {
	inspected := response{
		Run:        &run{HostGrants: []string{"greenhouse/t143/greenhouse/r2"}, Status: "running"},
		HostResult: &HostResult{Grant: "greenhouse/t143/greenhouse/r2", Status: "running", Current: true},
	}
	if grantWasUsed(nil, inspected, "greenhouse/t143/greenhouse/r2") {
		t.Fatal("active grant was mistaken for a spent grant")
	}
	if !grantWasUsed(errors.New("grant already used"), response{}, "greenhouse/t143/greenhouse/r2") {
		t.Fatal("Greenhouse refusal did not identify the spent grant")
	}
}

func TestNextGrantNumberIncludesSettledReviewUsage(t *testing.T) {
	got := nextGrantNumber(&run{HostGrants: []string{"shop/t1/shop/r1"}, ReviewUsed: 2})
	if got != 3 {
		t.Fatalf("next grant number = %d, want 3 after two settled reviews", got)
	}
}

func TestTerminalReviewStatus(t *testing.T) {
	for _, status := range []string{"cancelled", "failed", "inconclusive", "unconfigured", "refused"} {
		if !terminalReviewStatus(status) {
			t.Errorf("terminalReviewStatus(%q) = false, want true", status)
		}
	}
	for _, status := range []string{"running", "cancelling", "paused"} {
		if terminalReviewStatus(status) {
			t.Errorf("terminalReviewStatus(%q) = true, want false", status)
		}
	}
}

func TestReadRetriesStorageCommitRefusal(t *testing.T) {
	home := t.TempDir()
	binary := filepath.Join(t.TempDir(), "greenhouse")
	script := `#!/bin/sh
op=$(grep -o '"op":"[^"]*"' | cut -d '"' -f4)
if [ "$op" = attach ] && [ ! -e "$GREENHOUSE_HOME/first-attach" ]; then
  : > "$GREENHOUSE_HOME/first-attach"
  printf '%s\n' '{"version":2,"outcome":"error","error":"storage commit in progress; retry the read request"}'
  exit 0
fi
if [ "$op" = attach ]; then
  printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","input_id":"input","gate_id":"gate","token":"token","rules_ready":true,"host_result":{"grant":"project/t1/member/r1","head":"head","status":"complete","verdict":"pass","current":true}}'
  exit 0
fi
printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","input_id":"input","gate_id":"gate","token":"token","rules_ready":true}'
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{Binary: binary, Home: home, Env: os.Environ()}
	response, err := d.attach(context.Background(), Round{Host: Host{Name: "member", ID: "host"}})
	if err != nil {
		t.Fatalf("attach failed after retryable refusal: %v", err)
	}
	if response.HostResult == nil || response.HostResult.Verdict != "pass" {
		t.Fatalf("attach response = %+v, want settled result after retry", response)
	}
}

func TestReadRefusalReturnsAfterRetryBound(t *testing.T) {
	home := t.TempDir()
	binary := filepath.Join(t.TempDir(), "greenhouse")
	script := `#!/bin/sh
n=0
[ -f "$GREENHOUSE_HOME/count" ] && n=$(cat "$GREENHOUSE_HOME/count")
n=$((n + 1))
printf '%s' "$n" > "$GREENHOUSE_HOME/count"
printf '%s\n' '{"version":2,"outcome":"error","error":"storage commit in progress; retry the read request"}'
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	d := &Daemon{Binary: binary, Home: home, Env: os.Environ()}
	_, err := d.axi(context.Background(), home, []byte(`{"version":2,"op":"attach"}`))
	if err == nil || !strings.Contains(err.Error(), readRefusal) {
		t.Fatalf("axi error = %v, want the daemon's refusal reason", err)
	}
	count, err := os.ReadFile(filepath.Join(home, "count"))
	if err != nil {
		t.Fatal(err)
	}
	if string(count) != "4" {
		t.Fatalf("daemon calls = %s, want 4 total attempts", count)
	}
}

func TestReviewPreservesPendingRequestAfterTransientRefusal(t *testing.T) {
	dir := t.TempDir()
	worktree := filepath.Join(dir, "worktree")
	for _, args := range [][]string{{"init", "-q", worktree}, {"-C", worktree, "config", "user.email", "test@example.com"}, {"-C", worktree, "config", "user.name", "Test"}, {"-C", worktree, "commit", "-q", "--allow-empty", "-m", "new head"}} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	head, err := worktreeHead(context.Background(), worktree)
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(dir, "greenhouse")
	script := `#!/bin/sh
request=$(cat)
case "$request" in
*'"op":"attach"'*) printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","input_id":"input","gate_id":"gate","token":"token","rules_ready":true,"run":{"candidate":"` + head + `"}}' ;;
*'"op":"review"'*) printf '%s\n' '{"version":2,"outcome":"refused","error":"reviewer quota exceeded"}' ;;
*'"op":"inspect"'*) printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","run":{"host_grants":[]}}' ;;
*) printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","input_id":"input","gate_id":"gate","token":"token","rules_ready":true}' ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	home, err := os.MkdirTemp("/tmp", "gh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	daemon := exec.Command("sleep", "60")
	daemon.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	if daemon.Process.Pid <= 1 {
		_ = daemon.Process.Kill()
		_ = daemon.Wait()
		t.Fatalf("daemon test process has invalid PID %d", daemon.Process.Pid)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	if err := os.WriteFile(filepath.Join(home, "pid"), []byte(strconv.Itoa(daemon.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(home, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	state, err := json.Marshal(DaemonState{PID: daemon.Process.Pid, Binary: binary, Range: Range{Min: 1, Max: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, stateFile), state, 0o600); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(dir, "review.pending.json")
	t.Setenv("POSSE_TASK_ID", "")
	d := &Daemon{Binary: binary, Home: home, Env: os.Environ(), InTask: func(int) bool { return false }}
	result, err := d.Review(context.Background(), Round{
		Worktree: worktree, Host: Host{Name: "posse", ID: "posse/t1/shop"},
		Pending: pending, Intent: "review the change", Target: head,
	})
	if err == nil || !strings.Contains(err.Error(), "reviewer quota exceeded") {
		t.Fatalf("Review error = %v; want the quota refusal", err)
	}
	if result.Grant != "posse/t1/shop/r1" {
		t.Fatalf("Review result grant = %q; want the refused grant", result.Grant)
	}
	stored, err := readPending(pending)
	if err != nil || stored == nil || stored.Grant != "posse/t1/shop/r1" {
		t.Fatalf("pending request = %+v, %v; want the refused grant preserved", stored, err)
	}
}

func TestReviewAdvancesPastSpentGrantWhenAttachFailsAndResultWasNotIngested(t *testing.T) {
	dir := t.TempDir()
	worktree := filepath.Join(dir, "worktree")
	for _, args := range [][]string{{"init", "-q", worktree}, {"-C", worktree, "config", "user.email", "test@example.com"}, {"-C", worktree, "config", "user.name", "Test"}, {"-C", worktree, "commit", "-q", "--allow-empty", "-m", "new head"}} {
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	log := filepath.Join(dir, "requests.log")
	binary := filepath.Join(dir, "greenhouse")
	script := `#!/bin/sh
request=$(cat)
printf '%s\n' "$request" >> ` + log + `
spent='{"grant":"posse/t143/greenhouse/r2","head":"old-head","status":"settled","verdict":"findings","current":false}'
case "$request" in
*'"op":"attach"'*)
  if grep -q '"op":"review"' ` + log + `; then
    printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","run":{"host_grants":["posse/t143/greenhouse/r3"]},"host_result":{"grant":"posse/t143/greenhouse/r3","head":"x","status":"settled","verdict":"clean","current":true}}'
  else
    printf '%s\n' '{"version":2,"outcome":"refused","error":"attach failed"}'
  fi ;;
*'"op":"inspect"'*)
  printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","run":{"host_grants":["posse/t143/greenhouse/r1","posse/t143/greenhouse/r2"]},"host_result":'"$spent"'}' ;;
*)
  printf '%s\n' '{"version":2,"outcome":"ok","run_id":"run","rules_ready":true,"run":{"host_grants":["posse/t143/greenhouse/r2"]}}' ;;
esac
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	home := "h"
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	daemon := exec.Command("sleep", "60")
	daemon.Env = []string{"PATH=" + os.Getenv("PATH")}
	if err := daemon.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = daemon.Process.Kill(); _ = daemon.Wait() })
	if err := os.WriteFile(filepath.Join(home, "pid"), []byte(strconv.Itoa(daemon.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(home, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	state, err := json.Marshal(DaemonState{PID: daemon.Process.Pid, Binary: binary, Range: Range{Min: 1, Max: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, stateFile), state, 0o600); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(dir, "review.pending.json")
	record, err := json.Marshal(pendingReview{Grant: "posse/t143/greenhouse/r2", Request: json.RawMessage(`{"version":2,"op":"review"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pending, record, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TASK_ID", "")
	d := &Daemon{Binary: binary, Home: home, InTask: func(int) bool { return false }}
	result, err := d.Review(context.Background(), Round{
		Worktree: worktree, Host: Host{Name: "posse", ID: "posse/t143/greenhouse"},
		Pending: pending, Wait: time.Second,
	})
	if err != nil {
		t.Fatalf("Review: %v", err)
	}
	if result.Grant != "posse/t143/greenhouse/r3" || result.Outcome != Settled {
		t.Fatalf("Review = %+v, want a settled r3 after spent r2", result)
	}
}
