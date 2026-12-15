package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) herdrCall(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if s.Herdr == nil {
		return nil, axi.Failure("herdr_unavailable", "Herdr adapter is not configured", true, "Run `posse doctor` to inspect setup")
	}
	result, err := s.Herdr.Call(ctx, method, params)
	if err != nil {
		return nil, fmt.Errorf("call Herdr method %s: %w", method, herdrError(err))
	}
	return result, nil
}

func (s *Service) snapshot(ctx context.Context) (herdr.Snapshot, error) {
	if s.Herdr == nil {
		return herdr.Snapshot{}, axi.Failure("herdr_unavailable", "Herdr adapter is not configured", true)
	}
	if err := s.Herdr.CheckProtocol(ctx); err != nil {
		return herdr.Snapshot{}, herdrError(err)
	}
	snapshot, err := s.Herdr.Snapshot(ctx)
	if err != nil {
		return herdr.Snapshot{}, fmt.Errorf("call Herdr method session.snapshot: %w", herdrError(err))
	}
	return snapshot, nil
}

func (s *Service) safePrompt(ctx context.Context, paneID, text string) error {
	return s.safePromptWhen(ctx, paneID, text, nil)
}

func (s *Service) safePromptWhen(ctx context.Context, paneID, text string, allowed func(herdr.Snapshot) error) error {
	return s.prompt(ctx, paneID, map[string]any{"target": paneID, "text": text}, allowed)
}

func (s *Service) prompt(ctx context.Context, paneID string, params map[string]any, allowed func(herdr.Snapshot) error) error {
	return s.promptBefore(ctx, paneID, params, allowed, nil)
}

func (s *Service) promptBefore(ctx context.Context, paneID string, params map[string]any, allowed func(herdr.Snapshot) error, beforePrompt func() error) error {
	return s.typeIntoBefore(ctx, paneID, "agent.prompt", params, allowed, beforePrompt)
}

// typeInto sends input unless the pane is focused or the agent waits at a dialog.
func (s *Service) typeInto(ctx context.Context, paneID, method string, params map[string]any, allowed func(herdr.Snapshot) error) error {
	return s.typeIntoBefore(ctx, paneID, method, params, allowed, nil)
}

func (s *Service) typeIntoFocused(ctx context.Context, paneID, method string, params map[string]any, allowed func(herdr.Snapshot) error) error {
	return s.typeIntoBeforeWithSubmissionGate(ctx, paneID, method, params, allowed, nil, nil, true)
}

func (s *Service) typeIntoBefore(ctx context.Context, paneID, method string, params map[string]any, allowed func(herdr.Snapshot) error, beforeSend func() error) error {
	return s.typeIntoBeforeWithSubmissionGate(ctx, paneID, method, params, allowed, beforeSend, nil, false)
}

func (s *Service) verifyWorkerForeground(ctx context.Context, paneID, agent string) error {
	raw, err := s.herdrCall(ctx, "pane.process_info", map[string]any{"pane_id": paneID})
	if err != nil {
		return axi.Failure("worker_exited", "Worker process is not available in its pane", false, err.Error())
	}
	var response struct {
		ProcessInfo paneProcessInfo `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return err
	}
	info := response.ProcessInfo
	if info.PaneID != paneID || info.ShellPID <= 1 || info.ForegroundProcessGroup <= 1 {
		return axi.Failure("worker_exited", "Worker process is not the pane's foreground process", false, "Run `posse relaunch <task>` to restart the Worker")
	}
	name, _, found := foregroundProcess(info, info.ForegroundProcessGroup)
	if !found || !processRunsAgent(name, info.ForegroundProcesses, info.ForegroundProcessGroup, agent) {
		return axi.Failure("worker_exited", "Worker process is not the pane's foreground process", false, "Run `posse relaunch <task>` to restart the Worker")
	}
	if _, _, err := store.ProcessIdentityForPID(info.ForegroundProcessGroup); err != nil {
		return axi.Failure("worker_exited", "Worker process has exited", false, err.Error())
	}
	return nil
}

func processRunsAgent(name string, processes []paneForegroundProcess, foreground int, agent string) bool {
	if strings.EqualFold(name, agent) {
		return true
	}
	for _, process := range processes {
		if process.PID != foreground || len(process.Argv) == 0 {
			continue
		}
		if strings.EqualFold(filepath.Base(process.Argv[0]), agent) {
			return true
		}
		if len(process.Argv) < 2 {
			continue
		}
		interpreter := strings.ToLower(filepath.Base(process.Argv[0]))
		switch interpreter {
		case "bash", "node", "perl", "python", "python2", "python3", "ruby", "sh":
			if strings.EqualFold(filepath.Base(process.Argv[1]), agent) {
				return true
			}
		}
	}
	return false
}

func (s *Service) typeIntoBeforeWithSubmissionGate(ctx context.Context, paneID, method string, params map[string]any, allowed func(herdr.Snapshot) error, beforeSend func() error, gate func(func() error) error, allowFocused bool) error {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID != paneID {
			continue
		}
		if !allowFocused && (pane.Focused || snapshot.FocusedPaneID == paneID) {
			return axi.Failure("pane_focused", "refusing to type into a focused pane", false, "Unfocus the pane, then retry")
		}
		if pane.AgentStatus == "blocked" {
			return axi.Failure("agent_blocked", "refusing to type into a blocked agent", false, "Inspect the Worker dialog before retrying")
		}
	}
	if allowed != nil {
		if err := allowed(snapshot); err != nil {
			return err
		}
	}
	if beforeSend != nil {
		if err := beforeSend(); err != nil {
			return err
		}
	}
	submit := func() error {
		if method == "agent.prompt" {
			crashActionAt("send", "before", "message.prompt")
		}
		_, err := s.herdrCall(ctx, method, params)
		return err
	}
	if gate != nil {
		return gate(submit)
	}
	return submit()
}

var (
	agentStartBusyWait   = 10 * time.Second
	agentStartRetryDelay = 250 * time.Millisecond
)

// ttyLineMaxBytes is the longest line a tty in canonical mode accepts, as in a
// /bin/sh pane. The kernel discards a longer line without an error.
const ttyLineMaxBytes = 4095

var nonPOSIXShells = map[string]bool{"fish": true, "csh": true, "tcsh": true, "nu": true, "elvish": true, "xonsh": true, "pwsh": true}

// paneShellName names the pane's shell while it is the foreground process, or
// returns "" when Herdr cannot tell.
func (s *Service) paneShellName(ctx context.Context, paneID string) string {
	info, err := s.sandboxPaneProcessInfo(ctx, paneID)
	if err != nil {
		return ""
	}
	for _, process := range info.ForegroundProcesses {
		if process.PID == info.ShellPID {
			return process.Name
		}
	}
	return ""
}

var shellFunctionName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// launchAgent exports env into a pane's shell and starts an agent there. Each
// is typed as one shell line, so when a line would pass the tty limit the
// exports and a shell function named after the agent's command, holding its
// arguments, are written to script. The pane sources script, and Herdr then
// types the bare command, which runs the function once.
func (s *Service) launchAgent(ctx context.Context, paneID, name, kind string, args []string, env map[string]string, script string) error {
	if kind == "codex" {
		updateCheck := []string{"-c", "check_for_update_on_startup=false"}
		insertAt := len(args)
		for index, arg := range args {
			if arg == "resume" {
				insertAt = index
				break
			}
		}
		if insertAt == len(args) && insertAt > 0 && args[insertAt-1] == codexOpeningPrompt {
			insertAt--
		}
		args = append(args[:insertAt], append(updateCheck, args[insertAt:]...)...)
	}
	command := agentCLIName(kind)
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, key := range keys {
		if env[key] == "" {
			lines = append(lines, "unset "+key)
			continue
		}
		lines = append(lines, "export "+key+"="+shellQuote(env[key]))
	}
	launch := command
	for _, argument := range args {
		launch += " " + shellQuote(argument)
	}
	longest := len(launch)
	for _, line := range lines {
		longest = max(longest, len(line))
	}
	exitReport := ""
	if env["POSSE_TASK"] != "" && shellFunctionName.MatchString(command) && !nonPOSIXShells[s.paneShellName(ctx, paneID)] {
		binary, err := os.Executable()
		if err != nil {
			return err
		}
		exitReport = shellQuote(binary) + ` _event herdr pane.exited '{}'; true`
	}
	if longest > ttyLineMaxBytes {
		if !shellFunctionName.MatchString(command) {
			return axi.Failure("launch_line_too_long", fmt.Sprintf("the %s launch needs a %d-byte shell line, over the %d-byte tty line limit, and %s cannot be a shell function name", kind, longest, ttyLineMaxBytes, command), false, "Shorten the Profile arguments or launch environment")
		}
		if shell := s.paneShellName(ctx, paneID); nonPOSIXShells[shell] {
			return axi.Failure("launch_shell_unsupported", fmt.Sprintf("the %s launch needs a %d-byte shell line, over the %d-byte tty line limit, and the pane shell %s cannot source the POSIX launch script", kind, longest, ttyLineMaxBytes, shell), false, "Use a POSIX pane shell such as sh, bash or zsh, or shorten the Profile arguments or launch environment")
		}
		body := []string{command + "() {", "\tunset -f " + command, "\tcommand " + launch + ` "$@"`}
		if exitReport != "" {
			body = append(body, "\t"+exitReport)
		}
		body = append(body, "}")
		contents := strings.Join(append(lines, body...), "\n") + "\n"
		if err := writeFile(script, []byte(contents)); err != nil {
			return err
		}
		lines, args = []string{". " + shellQuote(script)}, []string{}
	} else if exitReport != "" {
		lines = append(lines, command+"() { unset -f "+command+"; command "+command+` "$@"; `+exitReport+"; }")
	}
	for _, line := range lines {
		if err := s.sendLaunchInput(ctx, paneID, line); err != nil {
			return err
		}
	}
	_, err := s.startAgent(ctx, map[string]any{"name": name, "kind": kind, "pane_id": paneID, "args": args})
	return err
}

// startAgent starts an agent in a pane that may have just opened. Herdr queues
// a launch before the pane's shell starts, but rejects it with agent_pane_busy
// while the shell is still running its startup commands, so the start is
// retried until the shell reaches its prompt. Exhausting that bound reports a
// retryable busy error so a later relaunch can try again after Herdr catches up.
func (s *Service) sendLaunchInput(ctx context.Context, paneID, text string) error {
	_, err := retryAgentPaneBusy(ctx, func() (json.RawMessage, error) {
		return s.herdrCall(ctx, "pane.send_input", map[string]any{"pane_id": paneID, "text": text, "keys": []string{"enter"}})
	})
	return err
}

func (s *Service) startAgent(ctx context.Context, params map[string]any) (json.RawMessage, error) {
	return retryAgentPaneBusy(ctx, func() (json.RawMessage, error) {
		return s.herdrCall(ctx, "agent.start", params)
	})
}

func retryAgentPaneBusy(ctx context.Context, attempt func() (json.RawMessage, error)) (json.RawMessage, error) {
	deadline := time.Now().Add(agentStartBusyWait)
	for {
		result, err := attempt()
		var failure *axi.Error
		if err == nil || !errors.As(err, &failure) || failure.Code != "agent_pane_busy" {
			return result, err
		}
		if time.Now().After(deadline) {
			return nil, axi.Failure("agent_pane_busy", failure.Message, true, "Wait for the Worker pane's shell to become available, then retry")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(agentStartRetryDelay):
		}
	}
}

const (
	launchPromptAttempts     = 4
	launchPromptActivityWait = 10 * time.Second
)

var launchPromptRetryDelay = time.Second

// deliverLaunchPrompt submits the first prompt to a freshly started agent and
// confirms that the agent started working on it. An agent TUI can report
// interactive readiness before it reads input, and Codex then silently drops
// the submission, so the prompt is resent until Herdr observes activity.
func (s *Service) deliverLaunchPrompt(ctx context.Context, paneID, text string) error {
	return s.confirmPrompt(ctx, paneID, text, func(ctx context.Context, method string, params map[string]any) error {
		return s.typeInto(ctx, paneID, method, params, nil)
	})
}

func (s *Service) deliverLaunchPromptFocused(ctx context.Context, paneID, text string) error {
	return s.confirmPrompt(ctx, paneID, text, func(ctx context.Context, method string, params map[string]any) error {
		return s.typeIntoFocused(ctx, paneID, method, params, nil)
	})
}

// deliverLeadPrompt is deliverLaunchPrompt for a Lead started in the pane that
// ran `posse up`. That pane is focused by design, so the focused-pane guard
// that protects Worker panes from typing over the User does not apply.
func (s *Service) deliverLeadPrompt(ctx context.Context, paneID, text string) error {
	return s.confirmPrompt(ctx, paneID, text, func(ctx context.Context, method string, params map[string]any) error {
		_, err := s.herdrCall(ctx, method, params)
		return err
	})
}

// confirmPrompt types text into the agent and submits it until Herdr observes
// the agent working. When a submission stalls with the text still on screen,
// only its Enter was lost, as with Pi, so Enter is pressed instead of retyping
// the text next to the unsubmitted copy.
func (s *Service) confirmPrompt(ctx context.Context, paneID, text string, send func(ctx context.Context, method string, params map[string]any) error) error {
	activity := map[string]any{"until": []string{"working", "blocked"}, "timeout_ms": launchPromptActivityWait.Milliseconds()}
	var lastErr error
	pressedEnter := false
	for attempt := 1; attempt <= launchPromptAttempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(launchPromptRetryDelay):
			}
		}
		attemptCtx, cancel := context.WithTimeout(ctx, launchPromptActivityWait+5*time.Second)
		if attempt > 1 && !pressedEnter && s.promptOnScreen(attemptCtx, paneID, text) {
			pressedEnter = true
			lastErr = send(attemptCtx, "agent.send_keys", map[string]any{"target": paneID, "keys": []string{"enter"}})
			if lastErr == nil {
				_, lastErr = s.herdrCall(attemptCtx, "agent.wait", map[string]any{"target": paneID, "until": activity["until"], "timeout_ms": activity["timeout_ms"]})
			}
		} else {
			pressedEnter = false
			lastErr = send(attemptCtx, "agent.prompt", map[string]any{"target": paneID, "text": text, "wait": activity})
		}
		cancel()
		if lastErr == nil {
			return nil
		}
		if isInactiveNamedAgent(lastErr) {
			continue
		}
		if !isPromptStall(lastErr) && !isAgentBlocked(lastErr) {
			return lastErr
		}
		if failure := s.codexBlockingPrompt(ctx, paneID); failure != nil {
			return failure
		}
		if !isPromptStall(lastErr) {
			return lastErr
		}
		if s.agentActive(ctx, paneID) {
			return nil
		}
	}
	return axi.Failure("prompt_not_delivered", fmt.Sprintf("the agent did not start working after %d prompt attempts: %v", launchPromptAttempts, lastErr), true, "Inspect the agent pane in Herdr, then retry")
}

// pastePlaceholder is how Claude Code shows a long or multi-line paste in its
// input box instead of the pasted text.
var pastePlaceholder = regexp.MustCompile(`\[Pasted text #[0-9]+`)

// promptOnScreen reports whether the pane shows text, ignoring whitespace so a
// prompt wrapped by the agent's input box still matches, or shows a paste
// placeholder. A stalled prompt was never submitted, so a copy on screen is
// the one left in the input.
func (s *Service) promptOnScreen(ctx context.Context, paneID, text string) bool {
	screen := s.visibleScreen(ctx, paneID)
	compact := func(value string) string { return strings.Join(strings.Fields(value), "") }
	want := compact(text)
	return want != "" && (strings.Contains(compact(screen), want) || pastePlaceholder.MatchString(screen))
}

func (s *Service) pastePlaceholderOnScreen(ctx context.Context, paneID string) bool {
	return pastePlaceholder.MatchString(s.visibleScreen(ctx, paneID))
}

func (s *Service) visibleScreen(ctx context.Context, paneID string) string {
	raw, err := s.herdrCall(ctx, "pane.read", map[string]any{"pane_id": paneID, "source": "visible"})
	if err != nil {
		return ""
	}
	var screen struct {
		Read struct {
			Text string `json:"text"`
		} `json:"read"`
	}
	if json.Unmarshal(raw, &screen) != nil {
		return ""
	}
	return screen.Read.Text
}

func (s *Service) codexUpdatePrompt(ctx context.Context, paneID string) bool {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return false
	}
	pane, found := paneByID(snapshot.Panes, paneID)
	if !found || pane.Agent != "codex" {
		return false
	}
	screen := strings.ToLower(s.visibleScreen(ctx, paneID))
	return strings.Contains(screen, "codex is available") &&
		(strings.Contains(screen, "update") || strings.Contains(screen, "upgrade"))
}

func (s *Service) codexConversationOpenPrompt(ctx context.Context, paneID string) bool {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return false
	}
	pane, found := paneByID(snapshot.Panes, paneID)
	if !found || pane.Agent != "codex" {
		return false
	}
	screen := strings.ToLower(s.visibleScreen(ctx, paneID))
	return strings.Contains(screen, "open in another app") &&
		(strings.Contains(screen, "conversation") || strings.Contains(screen, "thread"))
}

// codexBlockingPrompt names the Codex dialog a blocked pane shows.
func (s *Service) codexBlockingPrompt(ctx context.Context, paneID string) error {
	if s.codexUpdatePrompt(ctx, paneID) {
		return axi.Failure("codex_update_prompt", "Codex is waiting at its interactive self-update prompt", false, "Dismiss the update prompt or update Codex, then relaunch the Task")
	}
	if s.codexConversationOpenPrompt(ctx, paneID) {
		return axi.Failure("codex_conversation_open", "Codex reports that the conversation is open in another app", false, "Close the conversation in the other Codex app, then relaunch the Task")
	}
	return nil
}

func isAgentBlocked(err error) bool {
	var failure *axi.Error
	return errors.As(err, &failure) && failure.Code == "agent_blocked"
}

func isInactiveNamedAgent(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not an active named agent")
}

func isPromptStall(err error) bool {
	var failure *axi.Error
	return errors.As(err, &failure) && (failure.Code == "agent_prompt_stalled" || failure.Code == "timeout")
}

func (s *Service) agentActive(ctx context.Context, paneID string) bool {
	raw, err := s.herdrCall(ctx, "agent.get", map[string]any{"target": paneID})
	if err != nil {
		return false
	}
	var response struct {
		Agent struct {
			AgentStatus string `json:"agent_status"`
		} `json:"agent"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return false
	}
	return response.Agent.AgentStatus == "working" || response.Agent.AgentStatus == "blocked"
}

// paneByID matches the pane id in a fresh snapshot, labeled or not.
func paneByID(panes []herdr.Pane, paneID string) (herdr.Pane, bool) {
	for _, pane := range panes {
		if pane.PaneID == paneID {
			return pane, true
		}
	}
	return herdr.Pane{}, false
}

func findAppPane(panes []herdr.Pane, paneID, label string) (herdr.Pane, bool) {
	return herdr.FindPane(panes, paneID, label)
}

var (
	agentStopGrace = 5 * time.Second
	agentKillGrace = 2 * time.Second
)

// stopPaneAgent ends the agent in the pane and waits until the pane's shell is
// back in the foreground. Herdr may retain lifecycle authority after the
// process exits, so the final clear uses the stopped authority's source and
// sequence when Herdr exposes that session identity. The extra shell check
// also closes the common interleaving in which a User starts a replacement
// while the stop operation is in flight.
func (s *Service) stopPaneAgent(ctx context.Context, paneID string, expectedAgent ...string) error {
	kind := ""
	if len(expectedAgent) > 0 {
		kind = expectedAgent[0]
	}
	group, err := s.paneAgentGroup(ctx, paneID)
	if err != nil {
		return err
	}
	if group == 0 {
		if kind != "" || s.paneHasAgentAuthority(ctx, paneID) {
			current, err := s.paneAgentGroup(ctx, paneID)
			if err != nil {
				return err
			}
			if current != 0 {
				return agentStopPaneChanged(paneID)
			}
		}
		return s.clearStoppedPaneAgentAuthority(ctx, paneID, kind)
	}
	// The launch's exit report runs in its own foreground group after the
	// agent exits, so only a group that outlasts the grace is a replacement.
	exited := false
	for _, step := range []struct {
		signal syscall.Signal
		grace  time.Duration
	}{{syscall.SIGTERM, agentStopGrace}, {syscall.SIGKILL, agentKillGrace}} {
		if !exited {
			if err := syscall.Kill(-group, step.signal); err != nil && err != syscall.ESRCH {
				return fmt.Errorf("signal agent process group %d: %w", group, err)
			}
		}
		deadline := time.Now().Add(step.grace)
		for time.Now().Before(deadline) {
			current, err := s.paneAgentGroup(ctx, paneID)
			if err != nil {
				return err
			}
			if current == 0 {
				// Do not clear after observing a shell if another process became
				// foreground between the wait and this mutation.
				current, err = s.paneAgentGroup(ctx, paneID)
				if err != nil {
					return err
				}
				if current == 0 {
					return s.clearStoppedPaneAgentAuthority(ctx, paneID, kind)
				}
			}
			exited = exited || current != group
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	if exited {
		return agentStopPaneChanged(paneID)
	}
	return axi.Failure("agent_stop_failed", fmt.Sprintf("the agent in pane %s did not exit", paneID), true, "Close the pane, then retry")
}

func agentStopPaneChanged(paneID string) error {
	return axi.Failure("agent_stop_failed", fmt.Sprintf("the foreground process in pane %s changed while stopping the Worker", paneID), true, "Preserve the replacement agent, then retry")
}

// paneHasAgentAuthority reports whether Herdr 0.9.1 holds an agent record that
// rejects agent.start in the pane: a detected agent's, kept after it exits, or
// a pending launch's, kept for 30 seconds when its agent stops undetected.
func (s *Service) paneHasAgentAuthority(ctx context.Context, paneID string) bool {
	raw, err := s.herdrCall(ctx, "agent.get", map[string]any{"target": paneID})
	if err != nil {
		return false
	}
	var response struct {
		Agent struct {
			Agent         string `json:"agent"`
			LaunchPending bool   `json:"launch_pending"`
		} `json:"agent"`
	}
	return json.Unmarshal(raw, &response) == nil && (response.Agent.Agent != "" || response.Agent.LaunchPending)
}

func (s *Service) paneAgentAuthority(ctx context.Context, paneID, expectedKind string) (string, uint64, bool) {
	source := ""
	seq := uint64(0)
	hasSession := false
	raw, err := s.herdrCall(ctx, "agent.get", map[string]any{"target": paneID})
	if err == nil {
		var response struct {
			Agent struct {
				Agent          string `json:"agent"`
				StateChangeSeq uint64 `json:"state_change_seq"`
			} `json:"agent"`
		}
		if json.Unmarshal(raw, &response) == nil {
			if expectedKind == "" {
				expectedKind = response.Agent.Agent
			}
			seq = response.Agent.StateChangeSeq
		}
	}
	if snapshot, err := s.Herdr.Snapshot(ctx); err == nil {
		for _, pane := range snapshot.Panes {
			if pane.PaneID != paneID || len(pane.AgentSession) == 0 || string(pane.AgentSession) == "null" {
				continue
			}
			var session struct {
				Source string `json:"source"`
				Agent  string `json:"agent"`
			}
			if json.Unmarshal(pane.AgentSession, &session) == nil && (session.Agent == "" || session.Agent == expectedKind) {
				source = session.Source
				hasSession = source != ""
			}
		}
	}
	return source, seq, hasSession
}

func (s *Service) clearStoppedPaneAgentAuthority(ctx context.Context, paneID, expectedKind string) error {
	source, seq, hasSession := s.paneAgentAuthority(ctx, paneID, expectedKind)
	params := map[string]any{"pane_id": paneID}
	if source != "" {
		params["source"] = source
	}
	if hasSession && seq != 0 {
		params["seq"] = seq
	}
	_, err := s.herdrCall(ctx, "pane.clear_agent_authority", params)
	return err
}

// paneAgentGroup returns the pane's foreground process group when it is not
// the pane's shell, and 0 when the shell is in the foreground.
func (s *Service) paneAgentGroup(ctx context.Context, paneID string) (int, error) {
	raw, err := s.herdrCall(ctx, "pane.process_info", map[string]any{"pane_id": paneID})
	if err != nil {
		return 0, err
	}
	var result struct {
		ProcessInfo struct {
			ForegroundProcessGroupID int `json:"foreground_process_group_id"`
			ShellPID                 int `json:"shell_pid"`
		} `json:"process_info"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return 0, fmt.Errorf("decode pane process info: %w", err)
	}
	group := result.ProcessInfo.ForegroundProcessGroupID
	if group <= 1 || group == result.ProcessInfo.ShellPID {
		return 0, nil
	}
	return group, nil
}

func herdrHelp(code string) string {
	if code == "agent_not_running" {
		return "The agent exited; run `posse peek <task>` to see why, such as a usage limit or a dialog"
	}
	return "Run `posse doctor` to inspect Herdr connectivity"
}
