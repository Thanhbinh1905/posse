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
		switch args[0] {
		case "_event":
			os.Exit(service.RunEvent(os.Stdin, args[1:]))
		case "_finalize-lead":
			os.Exit(service.RunLeadFinalizer(args[1:]))
		case "_launch-queued":
			service.DetachQueuedLaunch = false
			os.Exit(service.RunQueuedLaunch(args[1:], os.Stderr))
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
