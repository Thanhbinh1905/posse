package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

// Marks shared with install.sh, which indents these lines under its own steps.
const (
	humanDone    = "✓"
	humanPending = "+"
	humanKept    = "-"
	humanManual  = "!"
	humanFailed  = "✗"
)

// printHumanSetup writes the setup result as a short checklist for people,
// one line per area: "+" will be added, "✓" done, "-" already set, "!" needs
// the User, "✗" failed. Detail lines under an area are indented.
func printHumanSetup(out io.Writer, run setupRun, err error) {
	if err != nil {
		var structured *axi.Error
		if !errors.As(err, &structured) {
			structured = cli.Fail("internal_error", err.Error())
		}
		fmt.Fprintf(out, "%s  %s\n", humanFailed, structured.Message)
		for _, help := range structured.Help {
			fmt.Fprintf(out, "   %s\n", help)
		}
		return
	}
	for _, line := range humanSetupGroups(run.plan, run.applied) {
		fmt.Fprintln(out, line)
		if strings.HasPrefix(line, humanDone+"  Posse database") {
			printHumanCutover(out, run.cutover)
		}
	}

	if run.applied {
		return
	}
	for _, kind := range run.inspection.ReferencedKinds {
		tool := agentCLIName(kind)
		if setupPrerequisiteMissing(run.prerequisites, tool) {
			fmt.Fprintf(out, "%s  %s is in your config but not on PATH\n", humanManual, tool)
		}
	}
}

// Severity of a checklist area; the worst row decides the area's mark.
const (
	humanStateKept = iota
	humanStateChanged
	humanStateManual
	humanStateFailed
)

type humanGroup struct {
	label   string
	agents  []string
	state   int
	note    string
	details []string
	codex   bool
}

func humanSetupGroups(plan []map[string]any, applied bool) []string {
	order := []string{"database", "herdr", "sidebar", "session", "guard", "skills", "global"}
	labels := map[string]string{
		"database": "Posse database",
		"herdr":    "Herdr plugin and agent integrations",
		"sidebar":  "Agents sidebar in Herdr",
		"session":  "SessionStart hook",
		"guard":    "Worker guard hook",
		"skills":   "Recommended workflow skills",
		"global":   "Global copies of the posse skills",
	}
	groups := map[string]*humanGroup{}
	for _, row := range plan {
		key, state, note, include := humanRowState(row, applied)
		if !include {
			continue
		}
		group := groups[key]
		if group == nil {
			group = &humanGroup{label: labels[key]}
			groups[key] = group
		}
		if agent, _ := row["agent"].(string); agent != "" && !slices.Contains(group.agents, agent) {
			group.agents = append(group.agents, agent)
		}
		if row["step"] == "pi_guard" && !slices.Contains(group.agents, "pi") {
			group.agents = append(group.agents, "pi")
		}
		if agent, _ := row["agent"].(string); agent == "Codex" && state == humanStateChanged {
			group.codex = true
		}
		if state > group.state {
			group.state = state
		}
		if note != "" && group.note == "" {
			group.note = note
		}
		if state >= humanStateManual || row["action"] == "remove_preserving" {
			for index, line := range humanSetupRow(row, applied) {
				if index == 0 {
					line = "     " + line[strings.Index(line, "  ")+2:]
				}
				group.details = append(group.details, line)
			}
		}
	}
	codexNoted := false
	var lines []string
	for _, key := range order {
		group := groups[key]
		if group == nil {
			continue
		}
		label := group.label
		if len(group.agents) > 0 {
			label += " for " + strings.Join(group.agents, ", ")
		}
		switch group.state {
		case humanStateFailed:
			lines = append(lines, humanFailed+"  "+label+": failed")
		case humanStateManual:
			lines = append(lines, humanManual+"  "+label+": see below")
		case humanStateChanged:
			if applied {
				line := humanDone + "  " + label
				if group.note != "" {
					line += ": " + group.note
				}
				lines = append(lines, line)
			} else {
				pending := "will be added"
				if group.note != "" {
					pending = group.note
				}
				lines = append(lines, humanPending+"  "+label+": "+pending)
			}
		default:
			note := group.note
			if note == "" {
				note = "already set"
			}
			lines = append(lines, humanKept+"  "+label+": "+note)
		}
		lines = append(lines, group.details...)
		if group.codex && !codexNoted {
			lines = append(lines, "     Codex asks once to trust its new hook.")
			codexNoted = true
		}
	}
	return lines
}

// humanRowState places one plan row in its checklist area. Rows that only
// offer optional global skill copies are left out.
func humanRowState(row map[string]any, applied bool) (key string, state int, note string, include bool) {
	step, _ := row["step"].(string)
	action, _ := row["action"].(string)
	switch step {
	case "integration", "plugin", "pi_lead":
		key = "herdr"
	case "sidebar_cleanup":
		key = "sidebar"
		switch action {
		case "remove":
			return key, humanStateChanged, "will be removed", true
		case "removed":
			return key, humanStateChanged, "Posse layout removed", true
		case "custom":
			return key, humanStateKept, "custom Agents rows are now unused", true
		default:
			return "", 0, "", false
		}
	case "session_start_hook":
		key = "session"
	case "guard_hook", "pi_guard":
		if applied {
			return "guard", humanStateChanged, "removed", true
		}
		return "guard", humanStateChanged, "will be removed", true
	case "recommended_skills":
		key = "skills"
	case "recommended_skills_offer":
		key = "skills"
		switch action {
		case "keep":
			status, _ := row["status"].(string)
			return key, humanStateKept, status, true
		case "complete":
			return key, humanStateKept, "", true
		case "offer":
			return key, humanStateKept, "not in config; add them with `posse update --integrations --recommended-skills`", true
		case "fresh":
			return key, humanStateChanged, "", true
		}
	case "database":
		if applied {
			return "database", humanStateChanged, "converted to the baseline schema", true
		}
		return "database", humanStateChanged, fmt.Sprintf("will be converted from schema version %v", row["version"]), true
	case "default_config":
		return "", 0, "", false
	case "skill":
		key = "global"
		switch action {
		case "offer_global":
			return "", 0, "", false
		case "keep":
			if note, _ := row["note"].(string); strings.Contains(note, "no Posse-owned global files") {
				return "", 0, "", false
			}
		case "offer_removal":
			return key, humanStateKept, "found; remove unchanged copies with `posse update --integrations --remove-global-skills`", true
		case "preserve":
			return key, humanStateKept, "modified or foreign files are preserved", true
		case "remove_preserving":
			return key, humanStateChanged, "", true
		}
	}
	lines := humanSetupRow(row, applied)
	switch {
	case strings.HasPrefix(lines[0], humanFailed):
		state = humanStateFailed
	case strings.HasPrefix(lines[0], humanManual):
		state = humanStateManual
	case strings.HasPrefix(lines[0], humanKept):
		state = humanStateKept
	default:
		state = humanStateChanged
	}
	return key, state, "", true
}

func humanSetupRow(row map[string]any, applied bool) []string {
	step, _ := row["step"].(string)
	target, _ := row["target"].(string)
	action, _ := row["action"].(string)
	change := func(pending, done string) []string {
		if applied {
			return []string{humanDone + "  " + done}
		}
		return []string{humanPending + "  " + pending}
	}
	kept := func(text string) []string { return []string{humanKept + "  " + text} }
	switch step {
	case "sidebar_cleanup":
		switch action {
		case "removed":
			return []string{humanDone + "  Removed Posse Agents sidebar layout from " + displayPath(target)}
		case "custom":
			return kept("Custom Herdr Agents rows at " + displayPath(target) + " are now unused")
		}
	case "integration":
		switch action {
		case "keep":
			return kept("Herdr integration for " + target + " already installed")
		case "repair":
			return change("Repair the Herdr integration for "+target, "Repaired the Herdr integration for "+target)
		default:
			return change("Install the Herdr integration for "+target, "Installed the Herdr integration for "+target)
		}
	case "plugin":
		switch action {
		case "keep":
			return kept("posse plugin already linked into Herdr")
		case "update":
			return change("Update the posse plugin in Herdr", "Updated the posse plugin in Herdr")
		case "conflict":
			return []string{humanFailed + "  " + displayPath(target) + " was not written by posse"}
		default:
			return change("Link the posse plugin into Herdr", "Linked the posse plugin into Herdr")
		}
	case "pi_lead":
		switch action {
		case "keep":
			return kept("pi Lead extension already installed")
		case "update":
			return change("Update the pi Lead extension at "+displayPath(target), "Updated the pi Lead extension at "+displayPath(target))
		case "conflict":
			return []string{humanFailed + "  " + displayPath(target) + " was not written by posse"}
		default:
			return change("Install the pi Lead extension at "+displayPath(target), "Installed the pi Lead extension at "+displayPath(target))
		}
	case "default_config":
		if action == "keep" {
			return kept("Config already exists at " + displayPath(target))
		}
		return change("Create the default config at "+displayPath(target), "Created the default config at "+displayPath(target))
	case "recommended_skills":
		return change("Add the recommended workflow skills to "+displayPath(target)+" so this upgrade keeps loading them", "Added the recommended workflow skills to "+displayPath(target))
	case "recommended_skills_offer":
		switch action {
		case "installed":
			return []string{humanDone + "  Added the recommended workflow skills to " + displayPath(target)}
		case "keep":
			status, _ := row["status"].(string)
			return kept(status)
		default:
			return []string{humanManual + "  No workflow skills in " + displayPath(target) + "; run `posse update --integrations --recommended-skills` to add the recommended set"}
		}
	case "skill":
		name := filepath.Base(target)
		switch action {
		case "keep":
			if note, _ := row["note"].(string); strings.Contains(note, "no Posse-owned global files") {
				return kept("No Posse-owned global files for the " + name + " skill")
			}
			return kept("The global " + name + " skill is already installed")
		case "offer_global":
			return []string{humanManual + "  The " + name + " skill is available only to Posse-launched sessions; optionally install it globally with `posse update --integrations --global-skills`"}
		case "offer_removal":
			return []string{humanManual + "  Posse-owned global " + name + " skill detected; remove unchanged files with `posse update --integrations --remove-global-skills`"}
		case "preserve":
			return []string{humanManual + "  Modified or foreign files for the " + name + " skill are preserved"}
		case "remove":
			return change("Remove unchanged Posse-owned global files for the "+name+" skill", "Removed the Posse-owned global "+name+" skill")
		case "remove_preserving":
			if applied {
				return []string{humanDone + "  Removed unchanged Posse-owned files for the " + name + " skill; modified or foreign files were preserved"}
			}
			return []string{humanPending + "  Remove unchanged Posse-owned files for the " + name + " skill; modified or foreign files will be preserved"}
		case "conflict":
			return []string{humanFailed + "  " + displayPath(target) + " was not written by posse"}
		default:
			return change("Install the "+name+" skill globally", "Installed the "+name+" skill globally")
		}
	case "session_start_hook":
		agent, _ := row["agent"].(string)
		hook := "SessionStart hook"
		if resolved, ok := row["resolved_target"].(string); ok && resolved != "" {
			target = resolved
		}
		suffix := ""
		if agent == "Codex" {
			suffix = "; Codex asks once to trust it"
		}
		switch action {
		case "keep":
			return kept(agent + " " + hook + " already present")
		case "stamp_version":
			return change("Record the "+agent+" "+hook+" for this posse version", "Recorded the "+agent+" "+hook+" for this posse version")
		case "setup_hook_symlink":
			lines := []string{humanManual + "  " + displayPath(target) + " is read-only; add this " + agent + " " + hook + " through its config manager:"}
			snippet, _ := row["snippet"].(string)
			for _, line := range strings.Split(snippet, "\n") {
				lines = append(lines, "     "+line)
			}
			return lines
		case "invalid":
			message, _ := row["error"].(string)
			return []string{humanFailed + "  Cannot add the " + agent + " " + hook + " to " + displayPath(target) + ": " + message}
		default:
			return change("Add the "+agent+" "+hook+" to "+displayPath(target)+suffix, "Added the "+agent+" "+hook+" to "+displayPath(target)+suffix)
		}
	}
	return change(step+" "+displayPath(target), step+" "+displayPath(target))
}

func displayPath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" || home == string(filepath.Separator) {
		return path
	}
	if path == home {
		return "~"
	}
	if strings.HasPrefix(path, home+string(filepath.Separator)) {
		return "~" + path[len(home):]
	}
	return path
}

func printHumanCutover(out io.Writer, c *cutoverResult) {
	if c == nil {
		return
	}
	archived := int64(0)
	for _, count := range c.Archived {
		archived += count
	}
	imported := make([]string, 0, len(store.ImportedTables))
	for _, table := range store.ImportedTables {
		imported = append(imported, fmt.Sprintf("%s %d", table, c.Imported[table]))
	}
	fmt.Fprintf(out, "     archived %d rows in %d tables to %s\n", archived, len(c.Archived), displayPath(c.Archive))
	fmt.Fprintf(out, "     imported %s\n", strings.Join(imported, ", "))
}
