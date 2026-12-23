//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	posseRuntime "github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

// quotaEvents is the usage_limit hook event each harness with one sends when
// its account can no longer serve requests: source, name and payload.
var quotaEvents = map[string][3]string{
	"claude":   {"claude", "StopFailure", `{"error":"rate_limit","last_assistant_message":"You've hit your session limit · resets 7pm"}`},
	"pi":       {"pi", "agent_end", `{"messages":[{"role":"assistant","stopReason":"error","errorMessage":"You have hit your ChatGPT usage limit (plus plan). Try again in ~158 min."}]}`},
	"opencode": {"opencode", "session.status", `{"properties":{"status":{"type":"retry","message":"You exceeded your current quota, please check your plan and billing details."}}}`},
}

func TestClaudeSessionLimitFallsBackToAnotherProfile(t *testing.T) {
	t.Parallel()
	runQuotaFallback(t, "claude", "quota-primary", "codex", "You've hit your session limit · resets 7pm", "7pm")
}

func TestClaudeAccountLimitKeepsTheWorker(t *testing.T) {
	t.Parallel()
	fixture := newQuotaFixture(t, [][2]string{{"profiles.primary.harness", "claude"}, {"profiles.primary.model", "quota-primary"}, {"profiles.backup.harness", "claude"}, {"profiles.primary.fallback", "backup"}, {"stall_after", "3s"}, {"idle_after", "3s"}})
	task := fixture.start(t)
	fixture.waitNotice(t, "task_quota")
	time.Sleep(4 * time.Second) // long enough for a stalled or idle Notice
	runWatchPass(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv)
	notices, kept := noticesForTask(t, fixture.base, task.ID), fixture.base.mustTask(t, "t1")
	if len(notices) != 1 || kept.Launches != 1 || kept.PaneID != task.PaneID || strings.Contains(notices[0].Summary, "trust") || !strings.Contains(notices[0].Summary, "resets 7pm") || !strings.Contains(notices[0].Summary, "`posse relaunch t1`") {
		t.Fatalf("account limit: launches=%d pane=%s, was %s, notices=%#v", kept.Launches, kept.PaneID, task.PaneID, notices)
	}
	t.Log(notices[0].Summary)
	runPosse(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv, "relaunch", "t1")
	if current := fixture.base.mustTask(t, "t1"); current.Launches != 2 || legacyState(current) != stateWorking {
		t.Fatalf("relaunch from the kept pane: launches=%d state=%s", current.Launches, current.State)
	}
}

func TestPiUsageLimitFallsBackToAnotherProfile(t *testing.T) {
	t.Parallel()
	runQuotaFallback(t, "pi", "quota-primary", "claude", "You have hit your ChatGPT usage limit (plus plan). Try again in ~158 min.", "~158 min")
}

func TestRealPiModelCooldownFallsBackThroughWatch(t *testing.T) {
	if _, err := exec.LookPath("pi"); err != nil {
		t.Skip("real Pi executable is not installed")
	}
	base := newPRLifecycleFixture(t)
	t.Cleanup(func() { _ = base.db.Close() })
	piHome := filepath.Join(base.root, "pi")
	if err := os.MkdirAll(filepath.Join(piHome, "extensions"), 0700); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"code":"model_cooldown","last_upstream_error":"usage_limit_reached: The usage limit has been reached","message":"All credentials for model gpt-6-luna are cooling down via provider codex (last error: usage_limit_reached: The usage limit has been reached)","model":"gpt-6-luna","provider":"codex","reset_seconds":6003,"reset_time":"1h40m3s"}`))
	}))
	t.Cleanup(api.Close)
	models := fmt.Sprintf(`{"providers":{"openai":{"baseUrl":%q,"api":"openai-responses","apiKey":"dummy-local-only","models":[{"id":"gpt-6-luna","contextWindow":200000,"maxTokens":1024}]}}}`, api.URL)
	if err := os.WriteFile(filepath.Join(piHome, "models.json"), []byte(models), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piHome, "settings.json"), []byte(`{"retry":{"enabled":true,"maxRetries":3},"showImages":false}`), 0600); err != nil {
		t.Fatal(err)
	}
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), base.env...)}
	if _, err := client.Run(context.Background(), "integration", "install", "pi"); err != nil {
		t.Fatal(err)
	}
	for _, setting := range [][2]string{
		{"stall_after", "1s"},
		{"profiles.primary.harness", "pi"},
		{"profiles.primary.model", "gpt-6-luna"},
		{"profiles.primary.args", `["--provider", "openai", "--no-skills", "--no-prompt-templates"]`},
		{"profiles.backup.harness", "claude"},
		{"profiles.backup.model", "quota-backup"},
		{"profiles.primary.fallback", "backup"},
	} {
		runPosse(t, base.binary, base.repo, base.env, "config", "set", setting[0], setting[1])
	}
	brief := filepath.Join(base.root, "real-pi-quota.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Real Pi quota\ndone_when: fallback launches\n---\nContinue the task.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, base.binary, base.repo, base.leadEnv, "start", "--brief", brief, "--name", "real-pi-quota", "--profile", "primary"); !strings.Contains(output, "t1") {
		t.Fatalf("start did not return t1: %s", output)
	}
	task := base.mustTask(t, "t1")
	ensureFixtureDaemon(t, base.binary, base.repo, base.leadEnv)
	if !waitForCondition(30*time.Second, func() bool { return requests.Load() >= 1 }) {
		t.Fatal("real Pi did not call the local 429 endpoint")
	}
	notice := waitForQuotaNotice(t, base, task, func(data map[string]any) bool { return data["fallback"] == "backup" })
	if !strings.Contains(notice.Summary, "relaunched with fallback Profile backup") {
		t.Fatalf("quota_fallback notice = %#v", notice)
	}
	current := base.mustTask(t, "t1")
	if current.Launches != 2 || current.Profile != "backup" || legacyState(current) != stateWorking {
		t.Fatalf("fallback relaunch: launches=%d profile=%q state=%q", current.Launches, current.Profile, current.State)
	}

	runPosse(t, base.binary, base.repo, base.env, "config", "unset", "profiles.primary.fallback")
	if output := runPosse(t, base.binary, base.repo, base.leadEnv, "start", "--brief", brief, "--name", "real-pi-no-fallback", "--profile", "primary"); !strings.Contains(output, "t2") {
		t.Fatalf("start without fallback did not return t2: %s", output)
	}
	withoutFallback := base.mustTask(t, "t2")
	if !waitForCondition(30*time.Second, func() bool { return requests.Load() >= 5 }) {
		t.Fatal("second real Pi did not call the local 429 endpoint")
	}
	noFallbackNotice := waitForQuotaNotice(t, base, withoutFallback, func(data map[string]any) bool { return data["fallback"] == "" })
	var data map[string]any
	if err := json.Unmarshal([]byte(noFallbackNotice.DataJSON), &data); err != nil {
		t.Fatal(err)
	}
	line, _ := data["line"].(string)
	if data["resets"] != "1h40m3s" || !strings.Contains(noFallbackNotice.Summary, "1h40m3s") || !strings.Contains(line, "usage_limit_reached") {
		t.Fatalf("task_quota notice = %#v data=%#v", noFallbackNotice, data)
	}
	for _, notice := range noticesForTask(t, base, withoutFallback.ID) {
		if notice.Kind == "task_stuck" {
			t.Fatalf("real Pi quota raised task_stuck besides task_quota: %#v", notice)
		}
	}
}

func noticesForTask(t *testing.T, base *prLifecycleFixture, taskID int64) []store.Notice {
	t.Helper()
	notices, err := base.db.Notices(context.Background(), base.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	var selected []store.Notice
	for _, notice := range notices {
		if notice.TaskID == taskID {
			selected = append(selected, notice)
		}
	}
	return selected
}

func waitForQuotaNotice(t *testing.T, base *prLifecycleFixture, task store.Task, match func(map[string]any) bool) store.Notice {
	t.Helper()
	var found store.Notice
	if waitForCondition(60*time.Second, func() bool {
		for _, notice := range noticesForTask(t, base, task.ID) {
			var data map[string]any
			if (notice.Kind == "task_quota" || notice.Kind == "quota_fallback") && json.Unmarshal([]byte(notice.DataJSON), &data) == nil && match(data) {
				found = notice
				return true
			}
		}
		return false
	}) {
		return found
	}
	t.Fatalf("no task_quota Notice for %s: %#v", task.Title, noticesForTask(t, base, task.ID))
	return store.Notice{}
}

func TestClaudeQuotaFallbackPreparesSandboxBeforeRelaunch(t *testing.T) {
	t.Parallel()
	fixture := newQuotaFixture(t, [][2]string{
		{"profiles.primary.harness", "claude"},
		{"profiles.primary.model", "quota-opus"},
		{"profiles.backup.harness", "claude"},
		{"profiles.backup.model", "quota-dialog"},
		{"profiles.primary.fallback", "backup"},
	})
	task := fixture.startWithoutEmittingQuota(t)
	if err := os.Remove(filepath.Join(fixture.base.root, "claude", ".claude.json")); err != nil {
		t.Fatal(err)
	}
	fixture.emitQuota(t, 1)
	fixture.waitNotice(t, "quota_fallback")
	fixture.waitLog(t, "backup claude "+filepath.Clean(task.WorktreePath)+" found work")
	current := fixture.base.mustTask(t, "t1")
	if current.Launches != 2 || current.Profile != "backup" || legacyState(current) != stateWorking {
		t.Fatalf("fallback did not prepare the Sandbox before launch: launches=%d profile=%q state=%q", current.Launches, current.Profile, current.State)
	}
}

func TestOpenCodeQuotaFallsBackToAnotherProfile(t *testing.T) {
	t.Parallel()
	runQuotaFallback(t, "opencode", "quota-primary", "claude", "You exceeded your current quota, please check your plan and billing details.", "")
}

func runQuotaFallback(t *testing.T, primaryKind, primaryModel, backupKind, line, resets string) {
	fixture := newQuotaFixture(t, [][2]string{
		{"profiles.primary.harness", primaryKind},
		{"profiles.primary.model", primaryModel},
		{"profiles.backup.harness", backupKind},
		{"profiles.backup.model", "quota-backup"},
		{"profiles.primary.fallback", "backup"},
	})
	task := fixture.start(t)
	notice := fixture.waitNotice(t, "quota_fallback")

	relaunched := fixture.base.mustTask(t, "t1")
	if relaunched.Launches != 2 || relaunched.Profile != "backup" || legacyState(relaunched) != stateWorking {
		t.Fatalf("fallback relaunch: launches=%d profile=%q state=%q, want 2 backup working: %s", relaunched.Launches, relaunched.Profile, relaunched.State, notice.Summary)
	}
	if relaunched.WorktreePath != task.WorktreePath || relaunched.Branch != task.Branch {
		t.Fatalf("fallback moved the Task: sandbox %q branch %q -> %q %q", task.WorktreePath, task.Branch, relaunched.WorktreePath, relaunched.Branch)
	}
	fixture.waitLog(t, "backup "+backupKind+" "+filepath.Clean(task.WorktreePath)+" found work")
	if work, err := os.ReadFile(filepath.Join(task.WorktreePath, "quota-work.txt")); err != nil || string(work) != "work before the quota ran out\n" {
		t.Fatalf("work before the quota is not in the Sandbox: %q %v", work, err)
	}

	var data map[string]any
	if err := json.Unmarshal([]byte(notice.DataJSON), &data); err != nil {
		t.Fatal(err)
	}
	wantLimit := "hard"
	if resets != "" {
		wantLimit = "resetting"
	}
	if data["line"] != line || data["resets"] != resets || data["limit"] != wantLimit || data["profile"] != "primary" || data["fallback"] != "backup" || data["agent"] != primaryKind {
		t.Fatalf("quota_fallback data = %#v, want line=%q resets=%q limit=%q", data, line, resets, wantLimit)
	}
	if !strings.Contains(notice.Summary, "relaunched with fallback Profile backup in the same Sandbox") {
		t.Fatalf("quota_fallback summary = %q", notice.Summary)
	}
	decisions, err := fixture.base.db.Decisions(context.Background(), fixture.base.project.ID, true)
	if err != nil || len(decisions) != 0 {
		t.Fatalf("a fallback must not ask the User: decisions=%#v err=%v", decisions, err)
	}
	// The relaunch starts a new launch; the first launch's usage_limit event
	// must not trigger a second fallback.
	runWatchPass(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv)
	runWatchPass(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv)
	t.Logf("t1 %s: %s", notice.Kind, notice.Summary)
	if n := fixture.noticeCount(t, "quota_fallback"); n != 1 {
		t.Fatalf("got %d quota_fallback Notices, want one", n)
	}
	if current := fixture.base.mustTask(t, "t1"); current.Launches != 2 {
		t.Fatalf("the old usage limit relaunched the fallback Worker again: launches=%d", current.Launches)
	}
}

func TestQuotaWithoutTurnEndFallsBack(t *testing.T) {
	t.Parallel()
	fixture := newQuotaFixture(t, [][2]string{
		{"profiles.primary.harness", "claude"},
		{"profiles.primary.model", "quota-silent"},
		{"profiles.backup.harness", "codex"},
		{"profiles.backup.model", "quota-backup"},
		{"profiles.primary.fallback", "backup"},
	})
	task := fixture.start(t)
	// No turn-end event arrives, and the Lead may share the exhausted account;
	// the daemon alone must act on the usage_limit event.
	ensureFixtureDaemon(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv)
	if !waitForCondition(60*time.Second, func() bool { return fixture.hasNotice(t, "quota_fallback") }) {
		current := fixture.base.mustTask(t, "t1")
		t.Fatalf("a Worker stuck at its quota message while reported working never fell back: state=%s launches=%d", current.State, current.Launches)
	}
	fixture.waitLog(t, "backup codex "+filepath.Clean(task.WorktreePath)+" found work")
	if current := fixture.base.mustTask(t, "t1"); current.Launches != 2 || current.Profile != "backup" || legacyState(current) != stateWorking {
		t.Fatalf("fallback relaunch: launches=%d profile=%q state=%q", current.Launches, current.Profile, current.State)
	}
}

func TestQuotaExhaustionWithoutFallbackRaisesNoticeOnly(t *testing.T) {
	t.Parallel()
	// The backup Profile also runs out, and it names no fallback.
	fixture := newQuotaFixture(t, [][2]string{
		{"profiles.primary.harness", "claude"},
		{"profiles.primary.model", "quota-opus"},
		{"profiles.backup.harness", "claude"},
		{"profiles.backup.model", "quota-opus"},
		{"profiles.primary.fallback", "backup"},
	})
	task := fixture.start(t)
	fixture.waitNotice(t, "quota_fallback")
	// The first launch's usage_limit event must not count against the
	// fallback launch.
	for range 3 {
		runWatchPass(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv)
	}
	if current := fixture.base.mustTask(t, "t1"); current.Launches != 2 || fixture.noticeCount(t, "quota_fallback") != 1 {
		t.Fatalf("the first launch's usage limit was attributed to the fallback launch: launches=%d", current.Launches)
	}
	fixture.emitQuota(t, 2)
	if !waitForCondition(60*time.Second, func() bool { return fixture.noticeCount(t, "task_quota") == 1 }) {
		t.Fatal("the fallback launch's usage limit raised no task_quota Notice")
	}
	notice := fixture.waitNotice(t, "task_quota")
	notices := noticesForTask(t, fixture.base, task.ID)
	notice = notices[len(notices)-1]
	if !strings.Contains(notice.Summary, "Profile backup hit a usage limit that resets 7pm") || !strings.Contains(notice.Summary, "it has no fallback Profile") {
		t.Fatalf("task_quota summary = %q", notice.Summary)
	}

	// Only the Notice reaches the Lead; nothing asks the User.
	runPosse(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv, "status")
	if decisions, err := fixture.base.db.Decisions(context.Background(), fixture.base.project.ID, true); err != nil || len(decisions) != 0 {
		t.Fatalf("quota exhaustion raised Decisions %#v %v", decisions, err)
	}
	if current := fixture.base.mustTask(t, "t1"); current.Launches != 2 || current.Profile != "backup" {
		t.Fatalf("Task changed without a Lead action: launches=%d profile=%q", current.Launches, current.Profile)
	}
	output := runPosse(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv, "relaunch", "t1")
	current := fixture.base.mustTask(t, "t1")
	if current.Launches != 3 || current.Profile != "backup" || current.WorktreePath != task.WorktreePath {
		t.Fatalf("relaunch after the quota Notice: launches=%d profile=%q sandbox=%q, want 3 backup %q: %s", current.Launches, current.Profile, current.WorktreePath, task.WorktreePath, output)
	}
}

type quotaFixture struct {
	base *prLifecycleFixture
	log  string
}

func newQuotaFixture(t *testing.T, settings [][2]string) *quotaFixture {
	t.Helper()
	base := newPRLifecycleFixture(t)
	t.Cleanup(func() { _ = base.db.Close() })
	if err := os.MkdirAll(filepath.Join(base.root, "pi", "extensions"), 0o700); err != nil {
		t.Fatal(err)
	}
	client := &herdr.Client{Binary: "herdr", Env: append([]string(nil), base.env...)}
	if _, err := client.Run(context.Background(), "integration", "install", "pi"); err != nil {
		t.Fatalf("install Pi integration in isolated Herdr: %v", err)
	}
	for _, setting := range append([][2]string{{"delivery", "local"}}, settings...) {
		runPosse(t, base.binary, base.repo, base.env, "config", "set", setting[0], setting[1])
	}
	for _, kind := range []string{"claude", "codex", "pi", "opencode"} {
		// Codex sends no usage_limit event, so it only runs as a backup.
		event, ok := quotaEvents[kind]
		if !ok {
			event = [3]string{"codex", "Stop", "{}"}
		}
		// A launch whose Profile model is quota-primary or quota-silent does
		// some work, then sends its harness's usage_limit event. Any other
		// launch records whether that work is still in its Sandbox.
		script := fmt.Sprintf(`#!/bin/sh
set -eu
if [ "${1:-}" = "--version" ]; then echo '%[1]s 1.0.0'; exit 0; fi
report() { herdr pane report-agent "$HERDR_PANE_ID" --source posse.fake --agent %[1]s --state "$1" >/dev/null 2>&1; }
case "$*" in
  *" quota-dialog "*)
    if ! grep -Fq "$PWD" "$POSSE_TEST_ROOT/claude/.claude.json" 2>/dev/null; then
      printf 'Trust this folder?\n'
      report blocked
      while IFS= read -r line; do :; done
      exit 0
    fi
    ;;
esac
report idle
# Codex and OpenCode take the launch prompt as an argument; others read it.
case "$*" in
  *" and follow it."*) ;;
  *) IFS= read -r prompt || exit 0 ;;
esac
report working
case " $* " in
  *" quota-primary "*|*" quota-silent "*|*" quota-opus "*)
    printf 'work before the quota ran out\n' > quota-work.txt
    printf 'primary %[1]s %%s\n' "$PWD" >> "$POSSE_TEST_ROOT/quota.log"
    attempt=$(grep -c '^primary ' "$POSSE_TEST_ROOT/quota.log")
    while [ ! -e "$POSSE_TEST_ROOT/emit-quota-$attempt" ]; do sleep 0.02; done
    # A quota-silent harness never reports the end of its turn.
    case " $* " in *" quota-silent "*) ;; *) report idle ;; esac
    payload=%[4]s
    case " $* " in *" quota-opus "*) payload=$(printf '%%s' "$payload" | sed 's/session limit/Opus limit/') ;; esac
    "$POSSE_E2E_POSSE_BIN" _event %[2]s %[3]s "$payload" >> "$POSSE_TEST_ROOT/ingest.log" 2>&1
    ;;
  *)
    if [ -f quota-work.txt ]; then found='found work'; else found='missing work'; fi
    printf 'backup %[1]s %%s %%s\n' "$PWD" "$found" >> "$POSSE_TEST_ROOT/quota.log"
    printf 'Continuing the Task.\n'
    ;;
esac
while IFS= read -r line; do :; done
`, kind, event[0], event[1], shellQuote(event[2]))
		if err := os.WriteFile(filepath.Join(base.root, "bin", kind), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &quotaFixture{base: base, log: filepath.Join(base.root, "quota.log")}
}

func (fixture *quotaFixture) start(t *testing.T) store.Task {
	t.Helper()
	task := fixture.startWithoutEmittingQuota(t)
	fixture.emitQuota(t, 1)
	return task
}

func (fixture *quotaFixture) startWithoutEmittingQuota(t *testing.T) store.Task {
	t.Helper()
	brief := filepath.Join(fixture.base.root, "quota.md")
	if err := os.WriteFile(brief, []byte("---\ntype: change\ntitle: Survive a quota\ndone_when: the work continues\n---\nContinue the task.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if output := runPosse(t, fixture.base.binary, fixture.base.repo, fixture.base.leadEnv, "start", "--brief", brief, "--name", "survive-quota", "--profile", "primary"); !strings.Contains(output, "t1") {
		t.Fatalf("start did not return t1: %s", output)
	}
	return fixture.base.mustTask(t, "t1")
}

// emitQuota lets the quota-primary launch numbered attempt send its
// usage_limit event once Posse records that launch as working, as a real
// harness would only exhaust its quota mid-turn.
func (fixture *quotaFixture) emitQuota(t *testing.T, attempt int) {
	t.Helper()
	if !waitForCondition(45*time.Second, func() bool {
		contents, _ := os.ReadFile(fixture.log)
		task, err := fixture.base.db.Task(context.Background(), fixture.base.project.ID, "t1")
		return err == nil && legacyState(task) == stateWorking && task.Launches == attempt && strings.Count(string(contents), "primary ") >= attempt
	}) {
		contents, _ := os.ReadFile(fixture.log)
		task, _ := fixture.base.db.Task(context.Background(), fixture.base.project.ID, "t1")
		screen, _ := (posseRuntime.SystemProgress{}).ReadPane(context.Background(), &herdr.Client{Binary: "herdr", Env: append([]string(nil), fixture.base.env...)}, task.PaneID, 60)
		t.Fatalf("quota-primary launch %d never started working: state=%s launches=%d log=%s screen=%q", attempt, task.State, task.Launches, contents, screen)
	}
	if err := os.WriteFile(filepath.Join(fixture.base.root, fmt.Sprintf("emit-quota-%d", attempt)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (fixture *quotaFixture) waitLog(t *testing.T, want string) {
	t.Helper()
	if !waitForCondition(45*time.Second, func() bool {
		contents, _ := os.ReadFile(fixture.log)
		return strings.Contains(string(contents), want)
	}) {
		contents, _ := os.ReadFile(fixture.log)
		t.Fatalf("fake harness log never contained %q: %s", want, contents)
	}
}

func (fixture *quotaFixture) hasNotice(t *testing.T, kind string) bool {
	t.Helper()
	notices, err := fixture.base.db.Notices(context.Background(), fixture.base.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, notice := range notices {
		if notice.Kind == kind {
			return true
		}
	}
	return false
}

func (fixture *quotaFixture) noticeCount(t *testing.T, kind string) int {
	t.Helper()
	count := 0
	for _, notice := range noticesForTask(t, fixture.base, fixture.base.mustTask(t, "t1").ID) {
		if notice.Kind == kind {
			count++
		}
	}
	return count
}

func (fixture *quotaFixture) waitNotice(t *testing.T, kind string) store.Notice {
	t.Helper()
	var found store.Notice
	if !waitForCondition(60*time.Second, func() bool {
		notices, err := fixture.base.db.Notices(context.Background(), fixture.base.project.ID, false)
		if err != nil {
			return false
		}
		for _, notice := range notices {
			if notice.Kind == kind {
				found = notice
				return true
			}
		}
		return false
	}) {
		task := fixture.base.mustTask(t, "t1")
		screen, _ := (posseRuntime.SystemProgress{}).ReadPane(context.Background(), &herdr.Client{Binary: "herdr", Env: append([]string(nil), fixture.base.env...)}, task.PaneID, 60)
		notices, _ := fixture.base.db.Notices(context.Background(), fixture.base.project.ID, false)
		ingest, _ := os.ReadFile(filepath.Join(fixture.base.root, "ingest.log"))
		intents, _ := fixture.base.db.Actions(context.Background(), fixture.base.project.ID)
		signals, _ := fixture.base.db.TaskSignals(context.Background(), task.ID, 30)
		t.Fatalf("no %s Notice: state=%s launches=%d intents=%#v signals=%#v notices=%#v screen=%q ingest=%s", kind, task.State, task.Launches, intents, signals, notices, screen, ingest)
	}
	return found
}
