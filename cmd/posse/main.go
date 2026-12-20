package main

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime/debug"
	"time"

	"github.com/thanhbinh1905/posse/internal/app"
	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/herdr"
)

var version = "dev"

func displayVersion(version string) string {
	if version == "dev" {
		version += "+main"
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return version
	}
	settings := make(map[string]string, len(info.Settings))
	for _, setting := range info.Settings {
		settings[setting.Key] = setting.Value
	}
	revision := settings["vcs.revision"]
	if len(revision) > 8 {
		revision = revision[:8]
	}
	if revision == "" {
		return version
	}
	if settings["vcs.modified"] == "true" {
		revision += "-dirty"
	}
	buildTime := settings["vcs.time"]
	if parsed, err := time.Parse(time.RFC3339, buildTime); err == nil {
		buildTime = parsed.UTC().Format("2006-01-02 15:04 UTC")
	}
	return fmt.Sprintf("%s (%s, %s)", version, buildTime, revision)
}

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
	cli.Version = displayVersion(version)
	if code := cli.Run(args); code != 0 {
		os.Exit(code)
	}
	if err := service.ExecPendingLead(); err != nil {
		fmt.Fprintln(os.Stderr, "posse: could not start Lead in this pane:", err)
		os.Exit(1)
	}
}
