package app

import (
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
)

func addRemovedVocabularyCommands(root *axi.Command) {
	for _, entry := range [][2]string{
		{"ride", "start"}, {"holler", "signal"}, {"unsaddle", "teardown"},
		{"lookout", "inbox --wait"}, {"remuda", "pool"}, {"roster", "list"},
		{"land", "merge"}, {"sweep", "pool prune"}, {"playbook", "preferences"},
	} {
		old, replacement := entry[0], entry[1]
		command := &axi.Command{Name: old, Hidden: true, ReplacedBy: replacement}
		root.Subcommands = append(root.Subcommands, command)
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
	}
	return ""
}
