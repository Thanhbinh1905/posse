package main

import (
	"encoding/json"
	"fmt"
	"os"

	"github.com/thanhbinh1905/posse/internal/app"
	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "_confine" {
		if len(os.Args) < 4 {
			fmt.Fprintln(os.Stderr, "posse confinement: usage: _confine <policy> <executable> [args...]")
			os.Exit(125)
		}
		var policy confine.Policy
		if err := json.Unmarshal([]byte(os.Args[2]), &policy); err != nil {
			fmt.Fprintln(os.Stderr, "posse confinement: invalid policy:", err)
			os.Exit(125)
		}
		if err := confine.Exec(policy, os.Args[3], os.Args[3:], os.Environ()); err != nil {
			fmt.Fprintln(os.Stderr, "posse confinement: could not exec confined Worker:", err)
			os.Exit(125)
		}
	}
	service := app.New("", herdr.New())
	store.MigrationGate = service.MigrationGate
	service.DetachQueuedLaunch = true
	service.ConfineWorkers = true
	if len(os.Args) > 1 && os.Args[1] == "_ingest" {
		os.Exit(service.RunIngest(os.Args[2:]))
	}
	// A hook left by a release before #1629 still runs `posse _guard`; an
	// unknown command exits 2, which a PreToolUse hook reads as a refusal.
	if len(os.Args) > 1 && os.Args[1] == "_guard" {
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "_research-hook" {
		os.Exit(service.RunResearchHook(os.Stdin, os.Stdout, os.Stderr, os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "_skill-hook" {
		os.Exit(service.RunSkillHook(os.Stdin, os.Stderr, os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "_skill-use" {
		os.Exit(service.RunSkillUse(os.Stderr, os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "_research-run" {
		os.Exit(service.RunResearchRunner(os.Args[2:], os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "_finalize-lead" {
		os.Exit(service.RunLeadFinalizer(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "_launch-queued" {
		service.DetachQueuedLaunch = false
		os.Exit(service.RunQueuedLaunch(os.Args[2:], os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "_claude-stop" {
		os.Exit(service.RunClaudeStop(os.Stdin, os.Stderr, os.Args[2:]))
	}
	service.Version = version
	cli := service.CLI()
	cli.Name = "posse"
	cli.Version = version
	if out, errOut, ok := app.HiddenWatchOutput(os.Args[1:]); ok {
		cli.Out, cli.ErrOut = out, errOut
	}
	code := cli.Run(os.Args[1:])
	if code == 0 {
		if err := service.ExecPendingLead(); err != nil {
			fmt.Fprintln(os.Stderr, "posse: could not start Lead in this pane:", err)
			os.Exit(1)
		}
	}
	os.Exit(code)
}
