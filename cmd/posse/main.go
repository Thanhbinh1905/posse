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

func buildInfoValue(key string) string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == key {
			return setting.Value
		}
	}
	return ""
}

func buildCommit() string {
	revision := buildInfoValue("vcs.revision")
	if len(revision) > 8 {
		revision = revision[:8]
	}
	if revision != "" && buildInfoValue("vcs.modified") == "true" {
		revision += "-dirty"
	}
	return revision
}

func displayVersion(version string) string {
	commit, buildTime := buildCommit(), buildInfoValue("vcs.time")
	if commit == "" {
		return version
	}
	if version == "dev" {
		version += "+main"
	}
	parsed, _ := time.Parse(time.RFC3339, buildTime)
	return fmt.Sprintf("%s (%s, %s)", version, parsed.UTC().Format("2006-01-02 15:04 UTC"), commit)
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
		case "_launch-queued":
			service.DetachQueuedLaunch = false
			os.Exit(service.RunQueuedLaunch(args[1:], os.Stderr))
		}
	}
	service.Version = version
	service.BuildRevision = buildInfoValue("vcs.revision")
	service.BuildCommit = buildCommit()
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
