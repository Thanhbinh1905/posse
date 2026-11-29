package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/store"
)

const (
	modelStreamRetryLimit = 3
	modelStreamRetryDelay = 250 * time.Millisecond
)

type modelErrorPattern struct {
	kind   string
	marker string
}

const piErrorHelpLine = "If this looks like a pi bug, /bug sends a report to the developers."

var modelErrorPatterns = map[string][]modelErrorPattern{
	"pi": {
		{kind: "model_refused", marker: "this content was flagged for possible cybersecurity risk"},
		{kind: "model_stream_error", marker: "stream disconnected before completion: stream closed before response.completed"},
	},
}

var modelTerminalControl = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))`)
var piRetryErrorHead = regexp.MustCompile(`(?i)^error:\s*retry failed after \d+ attempts:`)

// classifyModelError recognizes Pi's rendered error result, not arbitrary
// transcript, User, or tool-output text containing a provider error string.
func classifyModelError(agent, output string) (kind, marker string, ok bool) {
	patterns := modelErrorPatterns[strings.ToLower(agent)]
	if len(patterns) == 0 {
		return "", "", false
	}
	for _, rendered := range piRenderedErrors(output) {
		for _, pattern := range patterns {
			if rendered.streamErrorPrefix && pattern.kind != "model_stream_error" {
				continue
			}
			if strings.Contains(rendered.message, pattern.marker) {
				return pattern.kind, pattern.marker, true
			}
		}
	}
	return "", "", false
}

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

func normalizeModelTerminalOutput(output string) string {
	output = modelTerminalControl.ReplaceAllString(output, "")
	output = strings.ReplaceAll(output, "\r", "\n")
	return strings.TrimSpace(output)
}

func modelOutputFingerprint(output string) string {
	sum := sha256.Sum256([]byte(normalizeModelTerminalOutput(output)))
	return hex.EncodeToString(sum[:])
}

func (s *Service) handleModelErrorTurnEnd(ctx context.Context, db *store.DB, project store.Project, task store.Task, pane herdr.Pane) ([]store.Notice, error) {
	if task.State != store.StateWorking || pane.Agent == "" {
		return nil, nil
	}
	output, err := (runtime.SystemProgress{}).ReadScreen(ctx, s.Herdr, pane.PaneID)
	if err != nil {
		return nil, err
	}
	kind, marker, found := classifyModelError(pane.Agent, output)
	if !found {
		previous, err := db.TaskModelErrorEpisode(ctx, task.ID)
		if err != nil {
			return nil, err
		}
		if previous.Launch == task.Launches && previous.Status == "active" {
			_, err := db.FinishModelErrorEpisode(ctx, task.ID, previous.Episode, "resolved", "Worker completed a turn without a recognized model error", nil, currentTime())
			return nil, err
		}
		return nil, nil
	}

	fingerprint := modelOutputFingerprint(output)
	now := currentTime()
	episode, observed, err := db.ObserveModelErrorEpisode(ctx, task.ID, task.Launches, pane.Agent, kind, fingerprint, now)
	if err != nil {
		return nil, err
	}
	if !observed {
		if episode.Status == "active" && store.ModelErrorNudgeExpired(episode, time.UnixMilli(now)) {
			notice := modelErrorNotice(project, task, episode, kind, "A continue attempt was interrupted or its delivery is uncertain; Posse did not replay it", marker)
			created, err := db.InterruptExpiredModelErrorNudge(ctx, task.ID, now, notice)
			if err != nil || created == nil {
				return nil, err
			}
			return []store.Notice{*created}, nil
		}
		return nil, nil
	}
	if kind == "model_refused" {
		notice := modelErrorNotice(project, task, episode, kind, "The provider refused the request; Posse did not retry the prompt", marker)
		created, err := db.FinishModelErrorEpisode(ctx, task.ID, episode.Episode, "refused", "Provider refusal recorded without an automatic retry", &notice, currentTime())
		if err != nil || created == nil {
			return nil, err
		}
		return []store.Notice{*created}, nil
	}

	if episode.Attempts >= modelStreamRetryLimit {
		notice := modelErrorNotice(project, task, episode, kind, fmt.Sprintf("Automatic continue nudges stopped after %d attempts", modelStreamRetryLimit), marker)
		created, err := db.FinishModelErrorEpisode(ctx, task.ID, episode.Episode, "exhausted", "Automatic stream-error recovery exhausted its bounded retry budget", &notice, currentTime())
		if err != nil || created == nil {
			return nil, err
		}
		return []store.Notice{*created}, nil
	}
	queued, err := db.OldestQueuedMessage(ctx, task.ID)
	if err != nil && !store.IsNotFound(err) {
		return nil, err
	}
	if err == nil {
		notice := modelErrorNotice(project, task, episode, kind, "Automatic retry was withheld because a Lead instruction is queued", marker)
		created, err := db.FinishModelErrorEpisode(ctx, task.ID, episode.Episode, "blocked", fmt.Sprintf("Automatic retry was withheld because queued Lead instruction #%d takes precedence", queued.ID), &notice, currentTime())
		if err != nil || created == nil {
			return nil, err
		}
		return []store.Notice{*created}, nil
	}

	attempt := episode.Attempts + 1
	backoff := modelStreamRetryDelay * time.Duration(1<<(attempt-1))
	claimed, ok, err := db.ClaimModelErrorNudge(ctx, task.ID, episode.Episode, episode.Fingerprint, modelStreamRetryLimit, currentTime(), backoff.Milliseconds())
	if err != nil || !ok {
		return nil, err
	}
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = s.promptModelErrorContinue(ctx, db, task, pane, episode.Episode)
	}
	if err != nil {
		status := "blocked"
		reason := "Automatic continue was withheld because the Worker pane was not safe to prompt"
		var failure *axi.Error
		if errors.As(err, &failure) && failure.Code == "pane_focused" {
			reason = "Automatic continue was withheld because the Worker pane is focused"
		} else if errors.As(err, &failure) && failure.Code == "agent_blocked" {
			reason = "Automatic continue was withheld because the Worker is blocked"
		} else if errors.As(err, &failure) && failure.Code == "model_error_message_queued" {
			reason = "Automatic continue was withheld because a Lead instruction was queued"
		} else if errors.As(err, &failure) && failure.Code == "model_error_not_idle" {
			reason = "Automatic continue was withheld because the Worker was no longer idle"
		} else if errors.As(err, &failure) && failure.Code == "model_error_task_not_working" {
			reason = "Automatic continue was withheld because the Task is no longer working"
		} else if ctx.Err() != nil {
			reason = "Automatic continue was interrupted before submission"
		}
		notice := modelErrorNotice(project, task, claimed, kind, reason, marker)
		created, finishErr := db.FinishModelErrorEpisode(ctx, task.ID, episode.Episode, status, reason, &notice, currentTime())
		if finishErr != nil {
			return nil, errors.Join(err, finishErr)
		}
		if created == nil {
			if ctx.Err() != nil {
				return nil, err
			}
			return nil, nil
		}
		return []store.Notice{*created}, nil
	}
	if err := db.CompleteModelErrorNudge(ctx, task.ID, episode.Episode, backoff.Milliseconds(), marker, currentTime()); err != nil {
		return nil, err
	}
	return nil, nil
}

func (s *Service) promptModelErrorContinue(ctx context.Context, db *store.DB, task store.Task, pane herdr.Pane, episode int) error {
	return s.safePromptWhenWithSubmissionGate(ctx, pane.PaneID, "continue", func(snapshot herdr.Snapshot) error {
		currentTask, err := db.TaskByID(ctx, task.ProjectID, task.ID)
		if err != nil {
			return err
		}
		if currentTask.State != store.StateWorking || currentTask.Launches != task.Launches || currentTask.PaneID != task.PaneID || currentTask.PaneLabel != task.PaneLabel || currentTask.HerdrWorkspaceID != task.HerdrWorkspaceID {
			return axi.Failure("model_error_task_not_working", "Task state, launch, or Worker ownership changed during model-error backoff", false)
		}
		current, found := findAppPane(snapshot.Panes, task.PaneID, task.PaneLabel)
		if !found || current.PaneID != pane.PaneID || current.Agent != pane.Agent || (current.AgentStatus != "idle" && current.AgentStatus != "done") {
			return axi.Failure("model_error_not_idle", "Worker is no longer at the end of an idle turn", false)
		}
		currentEpisode, err := db.TaskModelErrorEpisode(ctx, task.ID)
		if err != nil {
			return err
		}
		if currentEpisode.Episode != episode || currentEpisode.Launch != currentTask.Launches || currentEpisode.Status != "active" {
			return axi.Failure("model_error_task_not_working", "model-error episode is no longer eligible for an automatic continue", false)
		}
		_, err = db.OldestQueuedMessage(ctx, task.ID)
		if err == nil {
			return axi.Failure("model_error_message_queued", "a Lead instruction is queued for this Worker", false)
		}
		if !store.IsNotFound(err) {
			return err
		}
		return nil
	}, func(submit func() error) error {
		err := db.WithModelErrorPrompt(ctx, task, episode, submit)
		if errors.Is(err, store.ErrModelErrorPromptNotAllowed) {
			return axi.Failure("model_error_task_not_working", "Task or model-error episode changed before the continue could be submitted", false)
		}
		return err
	})
}

func modelErrorNotice(project store.Project, task store.Task, episode store.ModelErrorEpisode, kind, reason, marker string) store.Notice {
	maxAttempts := modelStreamRetryLimit
	attempts := fmt.Sprintf("%d/%d continue nudges", episode.Attempts, maxAttempts)
	if kind == "model_refused" {
		maxAttempts = 0
		attempts = "no automatic retries"
	}
	return store.Notice{
		ProjectID: project.ID,
		TaskID:    task.ID,
		Kind:      kind,
		Summary:   fmt.Sprintf("%s: %s (episode %d, %s)", task.Title, reason, episode.Episode, attempts),
		DataJSON:  marshalJSON(map[string]any{"episode": episode.Episode, "launch": episode.Launch, "agent": episode.Agent, "kind": kind, "attempts": episode.Attempts, "max_attempts": maxAttempts, "marker": marker}),
	}
}
