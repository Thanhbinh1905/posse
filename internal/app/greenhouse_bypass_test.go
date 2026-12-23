package app

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

func (f *prMergeFixture) setGreenhouse(t *testing.T, inspect string) {
	t.Helper()
	reply := filepath.Join(f.bin, "inspect.json")
	if err := os.WriteFile(reply, []byte(strings.ReplaceAll(inspect, "HEAD", f.headSHA)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.bin, "greenhouse"), []byte("#!/bin/sh\ncat '"+reply+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

func (f *prMergeFixture) observe(t *testing.T, checks checkSnapshot) {
	t.Helper()
	task, err := f.db.Task(context.Background(), f.project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.RecordPRObservation(context.Background(), store.PRObservation{ProjectID: f.project.ID, TaskID: task.ID, PRURL: task.PRURL, HeadSHA: f.headSHA, State: "OPEN", Checks: marshalJSON(checks), Review: "APPROVED", Mergeable: "MERGEABLE", MergedInto: "main", ObservedAt: time.Now().UnixMilli()}, store.PRObservationEffect{}, task); err != nil {
		t.Fatal(err)
	}
}

func (f *prMergeFixture) setMergeAutonomy(t *testing.T, value string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.home, "projects", "shop", "config.toml"), []byte("[autonomy]\nmerge = \""+value+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *prMergeFixture) posse(t *testing.T, wantCode int, args ...string) string {
	t.Helper()
	code, output, stderr := f.run(args...)
	t.Logf("$ posse %s\n%s", strings.Join(args, " "), output)
	if code != wantCode {
		t.Fatalf("posse %v exit=%d, want %d: %s %s", args, code, wantCode, output, stderr)
	}
	return output
}

func (f *prMergeFixture) forgeMerged() bool {
	log, _ := os.ReadFile(f.ghLog)
	return strings.Contains(string(log), "pr merge")
}

func namedDecision(t *testing.T, output string) string {
	t.Helper()
	match := regexp.MustCompile(`Decision (\d+) asks`).FindStringSubmatch(output)
	if match == nil {
		t.Fatalf("refusal names no Decision: %s", output)
	}
	return match[1]
}

const parkedGreenhouseRun = `{"actions":["inspect","decide"],"decision":{"options":["rethink","discard"]},"run":{"status":"needs-decision","stage":"review","candidate":"HEAD","findings":[{"id":"f1","priority":"P1","file":"a.go","start":3,"explanation":"drops the error"},{"id":"f2","priority":"P2","file":"b.go","start":4,"explanation":"minor"}],"pipeline":{"failed":"review","reason":"outstanding blocking findings: 1","stages":[{"name":"review","status":"needs-decision"}]}},"delivery":{"current":false}}`

func TestAutomaticResumeGraceKeepsLateResumeActive(t *testing.T) {
	for _, tc := range []struct {
		at   string
		want bool
	}{
		{time.Now().Add(time.Minute).Format(time.RFC3339), true},
		{time.Now().Add(-2 * time.Minute).Format(time.RFC3339), true},
		{time.Now().Add(-10 * time.Minute).Format(time.RFC3339), false},
		{"not-a-time", false},
		{"", false},
	} {
		if got := automaticResumePlanned(tc.at); got != tc.want {
			t.Errorf("automaticResumePlanned(%q) = %t; want %t", tc.at, got, tc.want)
		}
	}
}

func TestStuckGreenhouseRunMergesOnlyThroughItsDecision(t *testing.T) {
	for _, autonomy := range []string{"ask", "auto"} {
		t.Run(autonomy, func(t *testing.T) {
			f := newPRMergeFixture(t, "greenhouse", stateDone)
			f.setMergeAutonomy(t, autonomy)
			f.setGreenhouse(t, parkedGreenhouseRun)
			f.observe(t, checkSnapshot{State: "SUCCESS"})

			output := f.posse(t, 1, "merge", "t1", "--execute")
			first := namedDecision(t, output)
			if finish := strings.Index(output, "answer the parked Greenhouse gate (rethink)"); finish < 0 || finish > strings.Index(output, "Last resort: Decision") {
				t.Fatalf("refusal does not name the open gate before the bypass: %s", output)
			}
			if again := namedDecision(t, f.posse(t, 1, "merge", "t1", "--execute", "--user-approved", "merge it")); again != first {
				t.Fatalf("inline quote changed the Decision from %s to %s", first, again)
			}
			if output := f.posse(t, 0, "decide", first, "approve", "--quote", "merge without it"); !strings.Contains(output, "Open blocking findings (1): P1 a.go:3 drops the error") || strings.Contains(output, "b.go") {
				t.Fatalf("Decision does not list the blocking findings: %s", output)
			}

			f.setGreenhouse(t, strings.ReplaceAll(parkedGreenhouseRun, "drops the error", "leaks a token"))
			second := namedDecision(t, f.posse(t, 1, "merge", "t1", "--execute"))
			if second == first || f.forgeMerged() {
				t.Fatalf("approval of Decision %s covered other findings", first)
			}
			f.posse(t, 0, "decide", second, "approve", "--quote", "merge without it")

			f.observe(t, checkSnapshot{State: "FAILURE", Failures: []failedCheck{{Name: "unit"}}})
			requireFailureCode(t, true, f.posse(t, 1, "merge", "t1", "--execute"), "merge_checks_not_green")
			f.observe(t, checkSnapshot{State: "SUCCESS"})
			f.setGHHead(t, strings.Repeat("f", 40))
			requireFailureCode(t, true, f.posse(t, 1, "merge", "t1", "--execute"), "merge_head_mismatch")
			f.setGHHead(t, f.headSHA)

			f.posse(t, 0, "merge", "t1", "--execute")
			if !f.forgeMerged() {
				t.Fatal("approved bypass did not merge the PR")
			}
			f.setGraphQLState(t, "OPEN", "SUCCESS", "APPROVED", "MERGEABLE", "", f.headSHA)
			if status := f.posse(t, 0, "status", "t1"); !strings.Contains(status, "greenhouse_bypass") || !strings.Contains(status, "leaks a token") || strings.Contains(status, "drops the error") {
				t.Fatalf("status does not show the used bypass: %s", status)
			}
		})
	}
}

func TestGreenhouseBypassIsNotOfferedWhileNothingElseVouches(t *testing.T) {
	for name, tc := range map[string]struct {
		inspect string
		checks  checkSnapshot
	}{
		"running":    {strings.ReplaceAll(parkedGreenhouseRun, `"status":"needs-decision","stage"`, `"status":"running","stage"`), checkSnapshot{State: "SUCCESS"}},
		"unreadable": {`greenhouse daemon is down`, checkSnapshot{State: "SUCCESS"}},
		"refused":    {`{"outcome":"refused","error":"state store is locked"}`, checkSnapshot{State: "SUCCESS"}},
		"no CI":      {parkedGreenhouseRun, checkSnapshot{State: "SUCCESS", NoCI: true}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPRMergeFixture(t, "greenhouse", stateDone)
			f.setGreenhouse(t, tc.inspect)
			f.observe(t, tc.checks)
			if tc.checks.NoCI {
				f.posse(t, 0, "decide", namedDecision(t, f.posse(t, 1, "merge", "t1", "--execute")), "approve", "--quote", "merge it")
			}
			output := f.posse(t, 1, "merge", "t1", "--execute", "--user-approved", "merge it")
			if strings.Contains(output, "asks the User") || f.forgeMerged() {
				t.Fatalf("bypass was offered: %s", output)
			}
		})
	}
}

func TestGreenhouseBypassListsTheFindingsStillOpen(t *testing.T) {
	f := newPRMergeFixture(t, "greenhouse", stateDone)
	findings := []string{`{"id":"reopened","priority":"P1","file":"a.go","start":3,"explanation":"reopened."}`}
	resolutions := []string{`{"finding":"reopened"}`, `{"finding":"reopened","reopened":"review-2"}`}
	for _, kind := range []string{"rejected", "not-answered", "", "fixed", "dispute-upheld", "deferred", "clean-review", "dismissed"} {
		findings = append(findings, `{"id":"`+kind+`","priority":"P1","file":"a.go","start":3,"explanation":"`+kind+`."}`)
		resolutions = append(resolutions, `{"finding":"`+kind+`","kind":"`+kind+`"}`)
	}
	f.setGreenhouse(t, `{"run":{"status":"needs-decision","candidate":"HEAD","findings":[`+strings.Join(findings, ",")+`],"pipeline":{"resolutions":[`+strings.Join(resolutions, ",")+`]}}}`)
	f.observe(t, checkSnapshot{State: "SUCCESS"})
	decision := namedDecision(t, f.posse(t, 1, "merge", "t1", "--execute"))
	want := "Open blocking findings (3): P1 a.go:3 reopened. | P1 a.go:3 rejected. | P1 a.go:3 not-answered."
	if output := f.posse(t, 0, "decide", decision, "decline", "--quote", "fix it"); !strings.Contains(output, want) || strings.Contains(output, "fixed.") {
		t.Fatalf("Decision does not list the open findings: %s", output)
	}
}

func TestDiscardedGreenhouseRunNamesANewRunBeforeTheBypass(t *testing.T) {
	f := newPRMergeFixture(t, "greenhouse", stateDone)
	f.setGreenhouse(t, `{"actions":["attach","inspect","new"],"run":{"status":"discarded","stage":"review","candidate":"HEAD"},"delivery":{"current":false}}`)
	f.observe(t, checkSnapshot{State: "SUCCESS"})
	output := f.posse(t, 1, "merge", "t1", "--execute")
	if next := strings.Index(output, "start a new Greenhouse run"); next < 0 || next > strings.Index(output, "Last resort: Decision") {
		t.Fatalf("refusal does not name a new run before the bypass: %s", output)
	}
}

func TestGreenhouseBypassSaysWhenNoRunReviewedThePR(t *testing.T) {
	f := newPRMergeFixture(t, "greenhouse", stateDone)
	f.setGreenhouse(t, `{"actions":["attach","inspect"],"outcome":"ok"}`)
	f.observe(t, checkSnapshot{State: "SUCCESS"})
	decision := namedDecision(t, f.posse(t, 1, "merge", "t1", "--execute"))
	if output := f.posse(t, 0, "decide", decision, "approve", "--quote", "merge without it"); !strings.Contains(output, "Greenhouse did not review this PR.") {
		t.Fatalf("Decision hides the missing review: %s", output)
	}
	f.posse(t, 0, "merge", "t1", "--execute")
	if !f.forgeMerged() {
		t.Fatal("approved bypass did not merge the PR")
	}
}

func TestNoCIMergeAlwaysHasAnAnswerableDecision(t *testing.T) {
	for _, step := range []string{"declined", "declared done again"} {
		t.Run(step, func(t *testing.T) {
			f := newPRMergeFixture(t, "pr", stateDone)
			noCI := checkSnapshot{State: "SUCCESS", NoCI: true}
			f.observe(t, noCI)
			if err := f.service.raiseNoticeDecisions(context.Background(), f.db, f.project); err != nil {
				t.Fatal(err)
			}
			if step == "declined" {
				f.posse(t, 0, "decide", "1", "decline", "--quote", "not yet")
			} else {
				f.posse(t, 0, "signal", "ask", "one more thing?")
				if err := f.db.ObsoleteResolvedDecisions(context.Background(), f.project.ID); err != nil {
					t.Fatal(err)
				}
				f.posse(t, 0, "signal", "done", "same head", "--pr", "https://github.com/acme/shop/pull/17")
				f.observe(t, noCI)
			}
			f.posse(t, 0, "decide", namedDecision(t, f.posse(t, 1, "merge", "t1", "--execute", "--user-approved", "merge it")), "approve", "--quote", "merge it")
			f.posse(t, 0, "merge", "t1", "--execute")
			if !f.forgeMerged() {
				t.Fatal("approved no-CI PR did not merge")
			}
		})
	}
}

func TestGreenhouseDoneUsesOnlyTheCurrentDelivery(t *testing.T) {
	for name, tc := range map[string]struct {
		noPR                 bool
		pushedHead, pr, want string
	}{
		"missing PR":        {noPR: true, want: "Greenhouse reports no PR for a Change with commits"},
		"different PR":      {pr: "https://github.com/acme/shop/pull/18", want: "https://github.com/acme/shop/pull/17"},
		"wrong pushed head": {pushedHead: "other", want: "not declared head"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPRMergeFixture(t, "greenhouse", stateDone)
			inspect := `{"run":{"status":"ci-ready","candidate":"HEAD"},"delivery":{"current":true,"pr_url":"https://github.com/acme/shop/pull/17","pushed_head":"HEAD"}}`
			if tc.noPR {
				inspect = strings.Replace(inspect, `"pr_url":"https://github.com/acme/shop/pull/17",`, "", 1)
			}
			if tc.pushedHead != "" {
				inspect = strings.Replace(inspect, `"pushed_head":"HEAD"`, `"pushed_head":"`+tc.pushedHead+`"`, 1)
			}
			f.setGreenhouse(t, inspect)
			args := []string{"signal", "done", "finished"}
			if tc.pr != "" {
				args = append(args, "--pr", tc.pr)
			}
			_, output, _ := f.run(args...)
			if !strings.Contains(output, tc.want) {
				t.Fatalf("done did not report %q: %s", tc.want, output)
			}
		})
	}
}

func TestDoneAndNoticeNameWhyAGreenhouseRunCannotMerge(t *testing.T) {
	const movedRun = `{"actions":["attach","inspect","new"],"run_id":"r1","run":{"status":"ci-ready","candidate":"HEAD","submitted":{"head":"0ld"},"pipeline":{HANDBACK}},"delivery":{"current":CURRENT,"pr_url":"https://github.com/acme/shop/pull/17","pushed_head":"HEAD"}}`
	run := func(handback, current string) string {
		return strings.NewReplacer("HANDBACK", handback, "CURRENT", current).Replace(movedRun)
	}
	for name, tc := range map[string]struct {
		inspect, refusal, command string
		notices                   int
	}{
		"no handback":                     {run("", "false"), "moved to its candidate without handback", "--arg op handback", 1},
		"handback on an old Greenhouse":   {run(`"handback":"handed-back"`, "false"), "drops delivery.current after a handback", "go install", 1},
		"handback on a fixed Greenhouse":  {run(`"handback":"handed-back"`, "true"), "", "", 0},
		"a listed check without a result": {strings.Replace(run("", "true"), `"pushed_head"`, `"checks":[{"name":"unit","status":"unobserved","head":"HEAD"}],"pushed_head"`, 1), "reports unobserved", "--arg op", 1},
		"a running run needs no one else": {strings.ReplaceAll(run("", "false"), "ci-ready", "running"), "not \\\"ci-ready\\\"", "greenhouse axi watch", 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPRMergeFixture(t, "greenhouse", stateDone)
			f.setGreenhouse(t, tc.inspect)
			for range 2 {
				if err := f.service.raiseMergeReady(context.Background(), f.db, f.project); err != nil {
					t.Fatal(err)
				}
			}
			var notices int
			if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM inbox WHERE kind='task_stuck' AND instr(summary,?)>0`, tc.refusal).Scan(&notices); err != nil || notices != tc.notices {
				t.Fatalf("%d Notices name the reason, want %d: %v", notices, tc.notices, err)
			}
			code, output, _ := f.run("signal", "done", "finished", "--pr", "https://github.com/acme/shop/pull/17")
			if (code != 0) != (tc.refusal != "") || !strings.Contains(output, tc.refusal) || !strings.Contains(output, tc.command) {
				t.Fatalf("posse signal done exit=%d: %s", code, output)
			}
		})
	}
}
