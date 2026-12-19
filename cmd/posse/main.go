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
	args := os.Args[1:]
	if len(args) > 0 {
		switch cmd := args[0]; {
		case cmd == "_event":
			os.Exit(service.RunEvent(os.Stdin, args[1:]))
		case cmd == "_finalize-lead":
			os.Exit(service.RunLeadFinalizer(args[1:]))
		case cmd == "_launch-queued":
			service.DetachQueuedLaunch = false
			os.Exit(service.RunQueuedLaunch(args[1:], os.Stderr))
		// Remove in C1. Claude treats an unknown PreToolUse command as a refusal.
		case cmd == "_guard", cmd == "_ingest", cmd == "_research-hook", cmd == "_skill-hook",
			cmd == "watch" && len(args) >= 5 && args[1] == "--quiet-routine" && args[2] == "--handoff" && args[3] == "--destination",
			cmd == "research" && len(args) >= 4 && (args[1] == "start" || args[1] == "cancel") && args[2] == "--harness" && args[3] == "pi":
			return
		case cmd == "lowkey" && len(args) == 2 && (args[1] == "status" || args[1] == "on" || args[1] == "off"):
			fmt.Println("lowkey: off") // The v0.34.0 Pi extension rejects an empty response.
			return
		case cmd == "setup" && len(args) == 3 && args[1] == "--binary":
			if self, err := os.Executable(); err == nil && args[2] == self {
				args = append([]string{"update", "--integrations"}, args[1:]...)
			}
		}
	}
	service.Version = version
	cli := service.CLI()
	cli.Version = version
	if code := cli.Run(args); code != 0 {
		os.Exit(code)
	}
	if err := service.ExecPendingLead(); err != nil {
		fmt.Fprintln(os.Stderr, "posse: could not start Lead in this pane:", err)
		os.Exit(1)
	}
}
