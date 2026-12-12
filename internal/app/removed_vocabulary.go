package app

import (
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
)

func addRemovedVocabularyCommands(root *axi.Command, legacyPoller func(*axi.Context, []string) (bool, error), guardedAdapter func(*axi.Context, []string) error) {
	for _, entry := range [][2]string{
		{"ride", "start"}, {"holler", "signal"}, {"unsaddle", "teardown"},
		{"lookout", "watch"}, {"remuda", "pool"}, {"roster", "list"},
		{"land", "merge"}, {"sweep", "pool prune"}, {"playbook", "preferences"},
	} {
		old, replacement := entry[0], entry[1]
		command := &axi.Command{Name: old, Hidden: true, ReplacedBy: replacement}
		if old == "lookout" {
			command.MachineJSONCompatibility = true
			if guardedAdapter != nil {
				command.Handler = legacyAdapterWatch(guardedAdapter, legacyPoller)
			}
		}
		root.Subcommands = append(root.Subcommands, command)
	}
}

func legacyAdapterWatch(guardedAdapter func(*axi.Context, []string) error, legacyPoller func(*axi.Context, []string) (bool, error)) func(*axi.Context, []string) error {
	return func(ctx *axi.Context, args []string) error {
		parsed, err := parseArgs("watch", args, map[string]flagSpec{
			"quiet-routine": {boolean: true}, "poll-only": {boolean: true}, "handoff": {boolean: true}, "destination": {},
			"receipt": {}, "receipt-outcome": {}, "receipt-token": {},
		})
		if err == nil && len(args) == 1 && args[0] == "--poll-only" && legacyPoller != nil {
			if handled, watchErr := legacyPoller(ctx, args); handled {
				return watchErr
			}
		}
		if err == nil && ctx.JSON && len(parsed.Positionals) == 0 {
			destination := parsed.Flags["destination"]
			adapter, session, _ := strings.Cut(destination, ":")
			handoff := parsed.Bool("handoff") && session != "" && (adapter == "pi" || adapter == "opencode") && parsed.Flags["receipt"] == "" && parsed.Flags["receipt-outcome"] == "" && parsed.Flags["receipt-token"] == ""
			receipt := parsed.Flags["receipt"] != "" && oneOfString(parsed.Flags["receipt-outcome"], "accepted", "rejected", "uncertain") && !parsed.Bool("handoff") && destination == "" && !parsed.Bool("quiet-routine")
			if handoff || receipt {
				if guardedAdapter == nil {
					return legacyAdapterForbidden()
				}
				return guardedAdapter(ctx, args)
			}
		}
		return axi.Usage("posse lookout was removed; use posse watch")
	}
}

// removedCommand fails a removed command with a note on what replaces it.
func removedCommand(path, reason, help string) *axi.Command {
	name := path[strings.LastIndex(path, " ")+1:]
	note := "posse " + path + " was removed: " + reason
	return &axi.Command{Name: name, Hidden: true, Summary: note + ". " + help + ".", Handler: func(*axi.Context, []string) error {
		return axi.Failure("command_removed", note, false, help)
	}}
}

func removedFlag(command, name string) string {
	switch {
	case command == "merge" && name == "merge":
		return "execute"
	case name == "from-leftover":
		return "from-orphan"
	case name == "stop-lookouts":
		return "stop-watches"
	}
	return ""
}
