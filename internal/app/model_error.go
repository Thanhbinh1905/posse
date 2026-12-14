package app

import (
	"regexp"
	"strings"
)

const modelStreamRetryLimit = 3

var modelTerminalControl = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))`)

func normalizeModelTerminalOutput(output string) string {
	output = modelTerminalControl.ReplaceAllString(output, "")
	output = strings.ReplaceAll(output, "\r", "\n")
	return strings.TrimSpace(output)
}

const piErrorHelpLine = "If this looks like a pi bug, /bug sends a report to the developers."

var piRetryErrorHead = regexp.MustCompile(`(?i)^error:\s*retry failed after \d+ attempts:`)

type piRenderedError struct {
	// message is the lowercased error text without Pi's "Error:" prefix.
	message           string
	text              string
	streamErrorPrefix bool
}

// piRenderedErrors returns each error result Pi rendered with its fixed /bug
// help line and only terminal footer content after it.
func piRenderedErrors(output string) []piRenderedError {
	var rendered []piRenderedError
	lines := strings.Split(normalizeModelTerminalOutput(output), "\n")
	for helpAt := 1; helpAt < len(lines); helpAt++ {
		if strings.TrimSpace(lines[helpAt]) != piErrorHelpLine {
			continue
		}
		i := piErrorStart(lines, helpAt)
		if i < 0 || piErrorInsideToolOutput(lines, i, helpAt) {
			continue
		}
		errorLine := strings.TrimSpace(strings.Join(strings.Fields(strings.Join(lines[i:helpAt], " ")), " "))
		lowerErrorLine := strings.ToLower(errorLine)
		var message string
		streamErrorPrefix := false
		switch {
		case strings.HasPrefix(lowerErrorLine, "error:"):
			message = strings.TrimSpace(errorLine[len("Error:"):])
		case strings.HasPrefix(lowerErrorLine, "stream error:"):
			message = errorLine
			streamErrorPrefix = true
		default:
			continue
		}
		text := strings.TrimSpace(message)
		message = strings.ToLower(text)
		if len(message) > 2048 || !piFooterOnly(lines[helpAt+1:]) {
			continue
		}
		rendered = append(rendered, piRenderedError{message: message, text: text, streamErrorPrefix: streamErrorPrefix})
	}
	if len(rendered) > 0 {
		return rendered
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !piRetryErrorHead.MatchString(line) || piErrorInsideToolOutput(lines, i, -1) {
			continue
		}
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "" && !piTerminalBorder(strings.TrimSpace(lines[end])) {
			end++
		}
		text := strings.TrimSpace(strings.Join(strings.Fields(strings.Join(lines[i:end], " ")), " "))
		message := strings.TrimSpace(text[len("Error:"):])
		footer := lines[end:]
		if len(message) <= 2048 && piHasFooter(footer) && piFooterOnly(footer) {
			return append(rendered, piRenderedError{text: message, message: strings.ToLower(message)})
		}
	}
	return rendered
}

const piErrorMaxLines = 12

func piErrorHead(line string) bool {
	lower := strings.ToLower(strings.TrimSpace(line))
	return strings.HasPrefix(lower, "error:") || strings.HasPrefix(lower, "stream error:")
}

// piErrorStart returns the line where the error rendered above the help line
// begins, or -1. Pi wraps a long message across consecutive non-blank lines.
func piErrorStart(lines []string, helpAt int) int {
	for i := helpAt - 1; i >= 0 && helpAt-i <= piErrorMaxLines; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" || piTerminalBorder(line) {
			return -1
		}
		if piErrorHead(line) {
			return i
		}
	}
	return -1
}

// Pi brackets tool-result panels with horizontal rules. A pane tail may start
// midway through an earlier panel, making its closing rule appear unmatched.
// A rule directly before the candidate closes that truncated panel; tool text
// after an opening rule keeps the candidate inside the panel.
func piErrorInsideToolOutput(lines []string, errorLine, helpLine int) bool {
	insideToolOutput := false
	lastBorder := -1
	for i, line := range lines[:errorLine] {
		if piTerminalBorder(strings.TrimSpace(line)) {
			insideToolOutput = !insideToolOutput
			lastBorder = i
		}
	}
	if !insideToolOutput {
		return false
	}
	for _, line := range lines[lastBorder+1 : errorLine] {
		if strings.TrimSpace(line) != "" {
			return true
		}
	}
	// A border immediately after the error help line closes this panel. A
	// border after a blank footer gap may instead close an earlier panel in
	// a truncated pane tail.
	closingCheck, closingOffset := errorLine, 2
	if helpLine >= 0 {
		closingCheck, closingOffset = helpLine, 1
	}
	return closingCheck+closingOffset < len(lines) && piTerminalBorder(strings.TrimSpace(lines[closingCheck+closingOffset]))
}

func piHasFooter(lines []string) bool {
	cwdSeen, statusSeen := false, false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "%/") {
			statusSeen = true
		}
		if !cwdSeen && !statusSeen && (strings.HasPrefix(line, "/") || strings.HasPrefix(line, "~/")) {
			cwdSeen = true
		}
	}
	return cwdSeen || statusSeen
}

func piFooterOnly(lines []string) bool {
	cwdSeen, statusSeen := false, false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || piTerminalBorder(line) {
			continue
		}
		if strings.Contains(line, "%/") {
			statusSeen = true
			continue
		}
		if !cwdSeen && !statusSeen && (strings.HasPrefix(line, "/") || strings.HasPrefix(line, "~/")) {
			cwdSeen = true
			continue
		}
		return false
	}
	return true
}

func piTerminalBorder(line string) bool {
	if line == "" {
		return false
	}
	for _, char := range line {
		if char != '─' && char != '━' && char != '═' && char != '-' {
			return false
		}
	}
	return true
}
