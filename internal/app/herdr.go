package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) herdrCall(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if s.Herdr == nil {
		return nil, cli.Fail("herdr_unavailable", "").WithRetry(true)
	}
	result, err := s.callFollowingPane(ctx, method, params)
	if err != nil {
		return nil, fmt.Errorf("call Herdr method %s: %w", method, herdrError(err))
	}
	return result, nil
}

// callFollowingPane repeats an agent read whose pane moved to another workspace.
// Input does not follow, because typeInto must first check the pane at its new id.
func (s *Service) callFollowingPane(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	result, err := s.Herdr.Call(ctx, method, params)
	target, _ := params["target"].(string)
	if failure, ok := errors.AsType[*herdr.Error](err); ok && failure.Code == "agent_not_found" && (method == "agent.get" || method == "agent.wait") {
		if current := s.currentPaneID(ctx, target); current != target {
			params["target"] = current
			return s.Herdr.Call(ctx, method, params)
		}
	}
	return result, err
}

// currentPaneID returns the id Herdr gave a moved pane. Only pane methods accept the old id.
func (s *Service) currentPaneID(ctx context.Context, paneID string) string {
	var current struct{ Pane herdr.Pane }
	raw, err := s.Herdr.Call(ctx, "pane.get", map[string]any{"pane_id": paneID})
	if err != nil || json.Unmarshal(raw, &current) != nil || current.Pane.PaneID == "" {
		return paneID
	}
	return current.Pane.PaneID
}

func (s *Service) snapshot(ctx context.Context) (herdr.Snapshot, error) {
	if s.Herdr == nil {
		return herdr.Snapshot{}, cli.Fail("herdr_unavailable", "").WithRetry(true)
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
	info, err := s.sandboxPaneProcessInfo(ctx, paneID)
	if err != nil {
		return cli.Fail("worker_exited", "Worker process is not available in its pane: "+err.Error())
	}
	name, _, _ := foregroundProcess(info, info.ForegroundProcessGroup)
	runsAgent := slices.ContainsFunc(info.ForegroundProcesses, func(process paneForegroundProcess) bool {
		return (process.PID == info.ForegroundProcessGroup || name == "bwrap") && processRunsAgent(process.Name, info.ForegroundProcesses, process.PID, agent)
	})
	if info.ForegroundProcessGroup <= 1 || !runsAgent {
		return cli.Fail("worker_exited", "Worker process is not the pane's foreground process", "Run `posse relaunch <task>` to restart the Worker")
	}
	if _, _, err := store.ProcessIdentityForPID(info.ForegroundProcessGroup); err != nil {
		return cli.Fail("worker_exited", "Worker process has exited: "+err.Error())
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
	if _, found := paneByID(snapshot.Panes, paneID); !found {
		paneID = s.currentPaneID(ctx, paneID)
		params["target"] = paneID
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID != paneID {
			continue
		}
		if !allowFocused && (pane.Focused || snapshot.FocusedPaneID == paneID) {
			return cli.Fail("pane_focused", "")
		}
		if pane.AgentStatus == "blocked" {
			return cli.Fail("agent_blocked", "")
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
	name, _, _ := foregroundProcess(info, info.ShellPID)
	return name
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
		// A foreground reporter looks like a replacement agent to stopPaneAgent.
		exitReport = shellQuote(binary) + ` _event herdr pane.exited '{}' & wait $!`
	}
	if longest > ttyLineMaxBytes {
		if !shellFunctionName.MatchString(command) {
			return cli.Fail("config_invalid", fmt.Sprintf("the %s launch needs a %d-byte shell line, over the %d-byte tty line limit, and %s cannot be a shell function name", kind, longest, ttyLineMaxBytes, command), "Shorten the Profile arguments or launch environment")
		}
		if shell := s.paneShellName(ctx, paneID); nonPOSIXShells[shell] {
			return cli.Fail("config_invalid", fmt.Sprintf("the %s launch needs a %d-byte shell line, over the %d-byte tty line limit, and the pane shell %s cannot source the POSIX launch script", kind, longest, ttyLineMaxBytes, shell), "Use a POSIX pane shell such as sh, bash or zsh, or shorten the Profile arguments or launch environment")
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
		if !cli.Is(err, "agent_pane_busy") || time.Now().After(deadline) {
			return result, err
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

func (s *Service) confirmPrompt(ctx context.Context, paneID, text string, send func(ctx context.Context, method string, params map[string]any) error) error {
	activity := map[string]any{"until": []string{"working", "blocked"}, "timeout_ms": launchPromptActivityWait.Milliseconds()}
	var lastErr error
	promptVisible := false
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
		if attempt > 1 && !promptVisible {
			promptVisible = s.promptOnScreen(attemptCtx, paneID, text)
		}
		if promptVisible {
			if !pressedEnter {
				pressedEnter = true
				lastErr = send(attemptCtx, "agent.send_keys", map[string]any{"target": paneID, "keys": []string{"enter"}})
				if lastErr == nil {
					_, lastErr = s.herdrCall(attemptCtx, "agent.wait", map[string]any{"target": paneID, "until": activity["until"], "timeout_ms": activity["timeout_ms"]})
				}
			} else {
				_, lastErr = s.herdrCall(attemptCtx, "agent.wait", map[string]any{"target": paneID, "until": activity["until"], "timeout_ms": activity["timeout_ms"]})
			}
		} else {
			lastErr = send(attemptCtx, "agent.prompt", map[string]any{"target": paneID, "text": text, "wait": activity})
		}
		cancel()
		if lastErr == nil {
			return nil
		}
		if isInactiveNamedAgent(lastErr) {
			continue
		}
		if !cli.Is(lastErr, "agent_timeout", "agent_blocked") {
			// Moving the pane ends the wait, not the agent.
			if current := s.currentPaneID(ctx, paneID); current != paneID {
				paneID = current
				if _, lastErr = s.herdrCall(ctx, "agent.wait", map[string]any{"target": paneID, "until": activity["until"], "timeout_ms": activity["timeout_ms"]}); lastErr == nil {
					return nil
				}
				continue
			}
			return lastErr
		}
		if failure := s.codexBlockingPrompt(ctx, paneID); failure != nil {
			return failure
		}
		if !cli.Is(lastErr, "agent_timeout") {
			return lastErr
		}
		if s.agentActive(ctx, paneID) {
			return nil
		}
	}
	if promptVisible && s.agentActive(ctx, paneID) {
		return nil
	}
	message := fmt.Sprintf("the agent did not start working after %d prompt attempts: %v", launchPromptAttempts, lastErr)
	if promptVisible {
		message = fmt.Sprintf("the launch prompt remained visible, but the agent did not start working after %d attempts: %v", launchPromptAttempts, lastErr)
	}
	if limit, late := s.unreportedPi.Load(paneID); late {
		message += fmt.Sprintf("; Pi never reported ready within %v", limit)
	}
	return cli.Fail("harness_unavailable", message, "Inspect the agent pane in Herdr, then retry").WithRetry(true)
}

// pastePlaceholder is how Claude Code shows a long or multi-line paste in its
// input box instead of the pasted text.
var pastePlaceholder = regexp.MustCompile(`\[Pasted text #[0-9]+`)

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
	screen, _ := s.visibleScreenResult(ctx, paneID)
	return screen
}

func (s *Service) visibleScreenResult(ctx context.Context, paneID string) (string, bool) {
	raw, err := s.herdrCall(ctx, "pane.read", map[string]any{"pane_id": paneID, "source": "visible"})
	if err != nil {
		return "", false
	}
	var screen struct {
		Read struct {
			Text string `json:"text"`
		} `json:"read"`
	}
	if json.Unmarshal(raw, &screen) != nil {
		return "", false
	}
	return screen.Read.Text, true
}

func (s *Service) codexScreen(ctx context.Context, paneID string) string {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return ""
	}
	pane, found := paneByID(snapshot.Panes, paneID)
	if !found || pane.Agent != "codex" {
		return ""
	}
	return strings.ToLower(s.visibleScreen(ctx, paneID))
}

func (s *Service) codexUpdatePrompt(ctx context.Context, paneID string) bool {
	screen := s.codexScreen(ctx, paneID)
	return strings.Contains(screen, "codex is available") &&
		(strings.Contains(screen, "update") || strings.Contains(screen, "upgrade"))
}

func (s *Service) codexHookReviewPrompt(ctx context.Context, paneID string) (bool, bool) {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return false, false
	}
	pane, found := paneByID(snapshot.Panes, paneID)
	if !found || pane.Agent != "codex" {
		return false, false
	}
	screen, readable := s.visibleScreenResult(ctx, paneID)
	if !readable {
		return false, false
	}
	return strings.Contains(strings.ToLower(screen), "hooks need review"), true
}

// Claude Code prints this after the User signs in to another account, then asks
// which account to use. A reply below it means the User already chose.
var claudeAccountNotice = regexp.MustCompile(`^\s*(?:∷\s*)?(?:Nothing was sent: )?[Tt]his session belongs to another account`)

func (s *Service) claudeAccountPrompt(ctx context.Context, paneID string) bool {
	lines := strings.Split(strings.TrimSpace(s.visibleScreen(ctx, paneID)), "\n")
	for i := len(lines) - 1; i >= max(0, len(lines)-15); i-- {
		if claudeAccountNotice.MatchString(lines[i]) {
			return true
		}
		if strings.HasPrefix(lines[i], "●") {
			break
		}
	}
	return false
}

func (s *Service) codexConversationOpenPrompt(ctx context.Context, paneID string) bool {
	screen := s.codexScreen(ctx, paneID)
	return strings.Contains(screen, "open in another app") &&
		(strings.Contains(screen, "conversation") || strings.Contains(screen, "thread"))
}

// codexBlockingPrompt names the Codex dialog a blocked pane shows.
func (s *Service) codexBlockingPrompt(ctx context.Context, paneID string) error {
	if s.codexUpdatePrompt(ctx, paneID) {
		return cli.Fail("harness_unavailable", "Codex is waiting at its interactive self-update prompt", "Dismiss the update prompt or update Codex, then relaunch the Task")
	}
	if s.codexConversationOpenPrompt(ctx, paneID) {
		return cli.Fail("harness_unavailable", "Codex reports that the conversation is open in another app", "Close the conversation in the other Codex app, then relaunch the Task")
	}
	return nil
}

func isInactiveNamedAgent(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not an active named agent")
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

func (s *Service) findTaskPane(ctx context.Context, snapshot herdr.Snapshot, task store.Task) (herdr.Pane, bool, error) {
	pane, found := findTaskPane(snapshot.Panes, task)
	if !found || pane.Label == task.PaneLabel {
		return pane, found, nil
	}
	if _, err := s.herdrCall(ctx, "pane.rename", map[string]any{"pane_id": pane.PaneID, "label": task.PaneLabel}); err != nil {
		return herdr.Pane{}, false, err
	}
	pane.Label = task.PaneLabel
	return pane, true, nil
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
	for _, step := range []struct {
		signal syscall.Signal
		grace  time.Duration
	}{{syscall.SIGTERM, agentStopGrace}, {syscall.SIGKILL, agentKillGrace}} {
		if err := syscall.Kill(-group, step.signal); err != nil && err != syscall.ESRCH {
			return fmt.Errorf("signal agent process group %d: %w", group, err)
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
				if current != 0 {
					return agentStopPaneChanged(paneID)
				}
				return s.clearStoppedPaneAgentAuthority(ctx, paneID, kind)
			}
			if current != group {
				return agentStopPaneChanged(paneID)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
	return cli.Fail("harness_unavailable", fmt.Sprintf("the agent in pane %s did not exit", paneID), "Close the pane, then retry").WithRetry(true)
}

func agentStopPaneChanged(paneID string) error {
	return cli.Fail("harness_unavailable", fmt.Sprintf("the foreground process in pane %s changed while stopping the Worker", paneID), "Preserve the replacement agent, then retry").WithRetry(true)
}

// paneHasAgentAuthority reports whether Herdr 0.9.1 holds an agent record in
// the pane: a detected agent's, kept after it exits, or a pending launch's,
// kept for 30 seconds when its agent stops undetected.
func (s *Service) paneHasAgentAuthority(ctx context.Context, paneID string) bool {
	active, _ := s.paneAgentRecord(ctx, paneID)
	return active
}

// paneRefusesAgentStart also counts the agent name that a pane keeps across a
// Herdr restart: Herdr rejects agent.start in every named pane.
func (s *Service) paneRefusesAgentStart(ctx context.Context, paneID string) bool {
	active, named := s.paneAgentRecord(ctx, paneID)
	return active || named
}

func (s *Service) paneAgentRecord(ctx context.Context, paneID string) (active, named bool) {
	raw, err := s.herdrCall(ctx, "agent.get", map[string]any{"target": paneID})
	if err != nil {
		return false, false
	}
	var response struct {
		Agent struct {
			Agent         string `json:"agent"`
			Name          string `json:"name"`
			LaunchPending bool   `json:"launch_pending"`
		} `json:"agent"`
	}
	if json.Unmarshal(raw, &response) != nil {
		return false, false
	}
	return response.Agent.Agent != "" || response.Agent.LaunchPending, response.Agent.Name != ""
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
	info, err := s.paneProcesses(ctx, paneID)
	if err != nil {
		return 0, err
	}
	group := info.ForegroundProcessGroup
	if group <= 1 || group == info.ShellPID {
		return 0, nil
	}
	return group, nil
}
