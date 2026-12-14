//go:build e2e && perf

package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"sort"
	"syscall"
	"testing"
	"time"
)

func TestCommandPerformanceBudgets(t *testing.T) {
	harness := newIntentCLIHarness(t)
	fixture := harness.newProject(t, "command-performance")
	if _, err := harness.client.Run(context.Background(), "pane", "report-agent", fixture.project.LeadPaneID, "--source", "posse.fake", "--agent", "claude", "--state", "working"); err != nil {
		t.Fatal(err)
	}

	contextEnv := setEnv(fixture.env, "HERDR_PANE_ID", fixture.project.LeadPaneID)
	contextSamples := measureCommand(t, harness.binary, fixture.repo, contextEnv, []string{"_context"}, 20)
	contextCPU, contextWall := summarizeCommand(contextSamples)

	ownedEvent := fmt.Sprintf(`{"event":"pane.agent_status_changed","data":{"pane_id":%q,"agent_status":"working"}}`, fixture.project.LeadPaneID)
	unownedEvent := `{"event":"pane.closed","data":{"pane_id":"w9:p99"}}`
	ownedEnv := setEnv(fixture.env, "HERDR_PLUGIN_EVENT_JSON", ownedEvent)
	unownedEnv := setEnv(fixture.env, "HERDR_PLUGIN_EVENT_JSON", unownedEvent)
	ownedSamples := measureCommand(t, harness.binary, fixture.repo, ownedEnv, []string{"_event", "herdr", "pane.closed"}, 20)
	unownedSamples := measureCommand(t, harness.binary, fixture.repo, unownedEnv, []string{"_event", "herdr", "pane.closed"}, 20)
	ownedCPU, ownedWall := summarizeCommand(ownedSamples)
	unownedCPU, unownedWall := summarizeCommand(unownedSamples)

	t.Logf("command CPU median/p95: _context=%s/%s owned _event=%s/%s unowned _event=%s/%s; wall median/p95: _context=%s/%s owned _event=%s/%s unowned _event=%s/%s",
		contextCPU.median, contextCPU.p95, ownedCPU.median, ownedCPU.p95, unownedCPU.median, unownedCPU.p95,
		contextWall.median, contextWall.p95, ownedWall.median, ownedWall.p95, unownedWall.median, unownedWall.p95)
	if contextCPU.p95 >= 100*time.Millisecond {
		t.Fatalf("_context CPU p95 exceeded 100 ms: %s", contextCPU.p95)
	}
	if unownedCPU.p95 >= 50*time.Millisecond {
		t.Fatalf("unowned _event CPU p95 exceeded 50 ms: %s", unownedCPU.p95)
	}
	if ownedCPU.p95 >= 300*time.Millisecond {
		t.Fatalf("owned _event CPU p95 exceeded 300 ms: %s", ownedCPU.p95)
	}
	if contextWall.p95 >= 2*time.Second || ownedWall.p95 >= 2*time.Second || unownedWall.p95 >= 2*time.Second {
		t.Fatalf("command wall p95 exceeded the 2 s ceiling: _context=%s owned _event=%s unowned _event=%s", contextWall.p95, ownedWall.p95, unownedWall.p95)
	}
}

type commandSample struct {
	cpu  time.Duration
	wall time.Duration
}

type commandSummary struct {
	median time.Duration
	p95    time.Duration
}

func measureCommand(t *testing.T, binary, cwd string, env, args []string, count int) []commandSample {
	t.Helper()
	samples := make([]commandSample, 0, count)
	for range count {
		command := exec.Command(binary, args...)
		command.Dir = cwd
		command.Env = env
		started := time.Now()
		output, err := command.CombinedOutput()
		wall := time.Since(started)
		if err != nil {
			t.Fatalf("posse %v: %v\n%s", args, err, output)
		}
		usage, ok := command.ProcessState.SysUsage().(*syscall.Rusage)
		if !ok || usage == nil {
			t.Fatalf("posse %v child did not report syscall.Rusage CPU usage: %T", args, command.ProcessState.SysUsage())
		}
		samples = append(samples, commandSample{
			cpu:  time.Duration(usage.Utime.Nano() + usage.Stime.Nano()),
			wall: wall,
		})
	}
	return samples
}

func summarizeCommand(samples []commandSample) (commandSummary, commandSummary) {
	cpuValues := make([]time.Duration, len(samples))
	wallValues := make([]time.Duration, len(samples))
	for index, sample := range samples {
		cpuValues[index] = sample.cpu
		wallValues[index] = sample.wall
	}
	summarize := func(values []time.Duration) commandSummary {
		sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
		return commandSummary{median: values[len(values)/2], p95: values[(len(values)*95+99)/100-1]}
	}
	return summarize(cpuValues), summarize(wallValues)
}
