package app

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	"github.com/thanhbinh1905/posse/internal/store"
)

//go:embed lead_pi_loader.ts
var leadPiLoader string

//go:embed lead_pi_extension.ts
var leadPiReceiver string

//go:embed lead_opencode_plugin.js
var leadOpenCodePlugin string

// The prompt limit is a byte-based approximation, not a model tokenizer.
const (
	leadInstructionTokenBudget   = 7500
	leadInstructionBytesPerToken = 4
	leadInstructionMaxBytes      = leadInstructionTokenBudget * leadInstructionBytesPerToken
	codexQueueTimeout            = 5 * time.Second
)

// codexOpeningPrompt starts the first turn of a codex Lead so codex creates the
// session that `codex queue` needs. It is passed as codex's own start prompt, so
// nothing is typed into the pane.
const codexOpeningPrompt = "Run `posse` and give the User a short status of the Project."

// noPollRule forbids spending turns on waiting; each polling turn resends the
// Lead's whole context.
const noPollRule = "Never poll with sleep, `posse peek`, `posse list` or repeated `posse` calls to wait for Workers, CI or PRs; use `posse peek` only to inspect a specific concern."

const lowkeyReportingRule = "Lowkey mode on: message the User only about needs-decision, message_delivery_uncertain, maintenance_failing, merge_ready when autonomy.merge=ask, merge_readiness_withdrawn, failed/lost, task_exited, task_stuck, task_approval_wait, task_quota without a fallback relaunch, budget_exceeded, pr_closed, pr_merged_ungated, review_policy_violation, head_discontinuity, persistent pr_watch_failing/root_fetch_failing, and completed outcomes (done after review, pr_merged). Handle routine Notices (pr_opened, task_quota with a fallback relaunch, working notes, pr_watch_recovered, root_fetch_recovered, first pr_watch_failing, restarts) silently. Never answer a needs-decision Notice for the User. Use `posse show <task>` if the Notice lacks detail."

const normalReportingRule = "Lowkey mode off: handle every Notice and tell the User the outcome in your own words without waiting to be asked. Posse runs configured `notify.command` with JSON User-actionable Notices on stdin."

func reportingRule(lowkey bool) string {
	if lowkey {
		return lowkeyReportingRule + " Posse runs configured `notify.command` with JSON User-actionable Notices on stdin."
	}
	return normalReportingRule
}

func noticeRule(delivery, kind string) string {
	fallback := " If Posse types `[posse] <n> items: run posse inbox`, run `posse inbox` and handle what it prints. " + noPollRule
	switch delivery {
	case config.NoticeDeliveryWatch:
		return "Keep exactly one `posse inbox --wait` running as a background command without a timeout. When it completes, read its output: it holds new Notices. Handle them, then start the next `posse inbox --wait` in the background and end your turn." + fallback
	case config.NoticeDeliveryCodexQueue:
		return "Posse queues each batch of Notices into this conversation as a `[posse] Notices:` message, also while your pane is focused or the User is typing. Do not run `posse inbox --wait`." + fallback + " End your turn and let that message wake you."
	case config.NoticeDeliveryPiExtension:
		return "The Pi extension forwards each batch of Notices into this conversation as a Posse Notice message. Do not run `posse inbox --wait`." + fallback + " End your turn and let that message wake you."
	case config.NoticeDeliveryOpenCodePlugin:
		return "The OpenCode plugin forwards each batch of Notices into this conversation once the session is idle. Do not run `posse inbox --wait`." + fallback + " End your turn and let that message wake you."
	default:
		return "Run `posse inbox` before you answer the User so waiting Notices are not missed." + fallback + " End your turn and let that prompt wake you."
	}
}

// workerWaitRules tells a Worker how to wait on long commands and PRs.
func workerWaitRules(kind config.Kind) string {
	rules := "\n\nWaiting:\n"
	if kind.BackgroundCommands {
		rules += "- Run long commands (full test suites, e2e, builds) as background commands and never poll them with sleep, ps or repeated reads; do other work or end your turn until they finish.\n"
	}
	rules += "- Never end a turn while a detached command (shell `&`, `nohup`, `setsid`, a polling loop) runs: nothing wakes you when it finishes. Wait in the foreground" + backgroundAlternative(kind) + ".\n"
	return rules + "- Do not wait for PR CI after `posse signal done`; posse watches the PR and the Lead sends fix instructions."
}

func backgroundAlternative(kind config.Kind) string {
	if kind.BackgroundCommands {
		return " or use a background command the harness tracks"
	}
	return ""
}

func noticeDelivery(kind config.Kind) string {
	if kind.NoticeDelivery == "" {
		return config.NoticeDeliveryPrompt
	}
	return kind.NoticeDelivery
}

// leadLaunch is how one Lead agent is started: its arguments and, for kinds
// that cannot receive instructions as a system prompt, the prompt to type once
// it is ready.
type leadLaunch struct {
	Args          []string
	Env           map[string]string
	TypedPrompt   string
	HandoffLoaded bool
	// StartsBusy is true when Args carry the agent's first prompt, so the
	// agent is working as soon as it launches.
	StartsBusy bool
	// OpeningPromptArg is true when the last of Args is that first prompt.
	OpeningPromptArg bool
}

func (s *Service) waitLeadStarted(ctx context.Context, paneID string, launch leadLaunch) error {
	if launch.StartsBusy {
		return s.waitAgentLaunched(ctx, paneID)
	}
	return s.waitAgentReady(ctx, paneID)
}

func (s *Service) prepareLeadLaunch(home string, project store.Project, cfg config.Config, kind string, readiness ...[]readinessGap) (leadLaunch, error) {
	kindConfig := cfg.Kinds[kind]
	var gaps []readinessGap
	if len(readiness) > 0 {
		gaps = readiness[0]
	}
	composed, err := composeLeadInstructionsMode(home, project, cfg, kind, gaps, true)
	if err != nil {
		return leadLaunch{}, err
	}
	instructions := composed.Text
	var skills posseLaunchSkills
	if kind == "claude" || kind == "codex" || kind == "pi" {
		skills, err = freezePosseLaunchSkills(home, project.Name, project.Root, cfg, "lead")
		if err != nil {
			return leadLaunch{}, err
		}
		if kind == "codex" {
			instructions += "\n\n## Posse skills\n\n" + skills.CodexInstructions
		}
	}
	if size := len(instructions); size > leadInstructionMaxBytes {
		message := fmt.Sprintf("Lead instructions exceed the %d-token budget: %d bytes (maximum %d bytes at %d bytes per token)", leadInstructionTokenBudget, size, leadInstructionMaxBytes, leadInstructionBytesPerToken)
		return leadLaunch{}, axi.Failure("lead_instructions_too_large", message, false)
	}
	instructionsFile := filepath.Join(home, "projects", project.Name, "lead.md")
	if err := writeFile(instructionsFile, []byte(instructions)); err != nil {
		return leadLaunch{}, err
	}
	launch := leadLaunch{
		Args:          make([]string, 0, len(kindConfig.AutoApproveArgs)+len(kindConfig.LeadArgs)+len(kindConfig.SystemPromptArgs)+2),
		HandoffLoaded: composed.HandoffLoaded && len(kindConfig.SystemPromptArgs) > 0,
	}
	if kindConfig.LeadAutoApprove {
		launch.Args = append(launch.Args, kindConfig.AutoApproveArgs...)
	}
	launch.Args = append(launch.Args, kindConfig.LeadArgs...)
	text := instructions
	if kind == "codex" {
		// Codex parses -c values as TOML. A JSON string is also a valid TOML
		// basic string, preserving every instruction byte after Codex parses it.
		encoded, err := json.Marshal(instructions)
		if err != nil {
			return leadLaunch{}, err
		}
		text = string(encoded)
	}
	for _, argument := range kindConfig.SystemPromptArgs {
		argument = strings.ReplaceAll(argument, "{file}", instructionsFile)
		launch.Args = append(launch.Args, strings.ReplaceAll(argument, "{text}", text))
	}
	if kind == "claude" {
		launch.Args = append(launch.Args, "--plugin-dir", skills.ClaudePluginDir)
		launch.Args, err = appendResearchLaunchArgs(context.Background(), home, project, cfg, kind, launch.Args)
		if err != nil {
			return leadLaunch{}, err
		}
		launch.Args = prependAttributionArgs(kind, cfg.Profiles[cfg.Lead.Profiles[kind]], launch.Args)
	}
	if kind == "opencode" && noticeDelivery(kindConfig) == config.NoticeDeliveryOpenCodePlugin {
		plugin, err := s.writeLeadOpenCodePlugin(home, project)
		if err != nil {
			return leadLaunch{}, err
		}
		content, err := openCodePluginConfig(os.Getenv("OPENCODE_CONFIG_CONTENT"), plugin)
		if err != nil {
			return leadLaunch{}, err
		}
		launch.Env = map[string]string{"OPENCODE_CONFIG_CONTENT": content}
	}
	if noticeDelivery(kindConfig) == config.NoticeDeliveryPiExtension {
		extension, err := s.writeLeadPiExtension(home, project)
		if err != nil {
			return leadLaunch{}, err
		}
		launch.Args = append(launch.Args, "--extension", extension)
	}
	if kind == "pi" {
		launch.Args = append(launch.Args, skills.PiArgs...)
	}
	if profileName := cfg.Lead.Profiles[kind]; profileName != "" {
		profile, ok := cfg.Profiles[profileName]
		if !ok {
			return leadLaunch{}, axi.Failure("config_invalid", "Lead Profile "+profileName+" does not exist", false)
		}
		if profile.Kind != kind {
			return leadLaunch{}, axi.Failure("config_invalid", "Lead Profile "+profileName+" kind does not match "+kind, false)
		}
		profileArgs := resolvedProfileArgs(profile, kindConfig)
		if kindConfig.LeadAutoApprove {
			profileArgs = withoutArgumentSequence(profileArgs, kindConfig.AutoApproveArgs)
		}
		launch.Args = append(launch.Args, profileArgs...)
	}
	launch.Args, err = appendEventLaunchArgs(home, project, 0, kind, launch.Args)
	if err != nil {
		return leadLaunch{}, err
	}
	launch.Env, err = eventEnvironment(home, project.Name, "", filepath.Join(home, "projects", project.Name, "events"), kind, launch.Env)
	if err != nil {
		return leadLaunch{}, err
	}
	if kind == "opencode" {
		// --prompt starts a turn without typing into the pane. The first turn
		// creates the session required by the plugin's session API delivery.
		opening := codexOpeningPrompt
		if launch.Env == nil {
			opening = "Run `posse lead` and follow it."
		}
		launch.Args = append(launch.Args, "--prompt", opening)
		launch.StartsBusy = true
	} else if len(kindConfig.SystemPromptArgs) == 0 {
		launch.TypedPrompt = "Run `posse lead` and follow it."
	} else if noticeDelivery(kindConfig) == config.NoticeDeliveryCodexQueue {
		launch.Args = append(launch.Args, codexOpeningPrompt)
		launch.StartsBusy = true
		launch.OpeningPromptArg = true
	}
	return launch, nil
}

// withoutArgumentSequence removes Profile copies of the kind's already-added
// auto-approve arguments without changing unrelated Profile arguments.
func withoutArgumentSequence(args, sequence []string) []string {
	if len(sequence) == 0 || len(args) < len(sequence) {
		return args
	}
	result := make([]string, 0, len(args))
	for index := 0; index < len(args); {
		matches := index+len(sequence) <= len(args)
		if matches {
			for offset, argument := range sequence {
				if args[index+offset] != argument {
					matches = false
					break
				}
			}
		}
		if matches {
			index += len(sequence)
			continue
		}
		result = append(result, args[index])
		index++
	}
	return result
}

func (s *Service) writeLeadPiExtension(home string, project store.Project) (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate posse executable for the pi extension: %w", err)
	}
	contents, err := renderLeadPiExtension(executable, false)
	if err != nil {
		return "", err
	}
	path := filepath.Join(home, "projects", project.Name, "lead-pi-extension.ts")
	return path, writeFile(path, contents)
}

// The global copy is the one `posse setup` installs for every Pi start. The
// loader changes only with the executable, never with the Posse version.
func renderLeadPiExtension(executable string, global bool) ([]byte, error) {
	quoted, err := json.Marshal(executable)
	if err != nil {
		return nil, err
	}
	contents := strings.Replace(leadPiLoader, `"posse"; // POSSE_EXECUTABLE`, string(quoted)+";", 1)
	if global {
		contents = strings.Replace(contents, `false; // POSSE_GLOBAL_COPY`, "true;", 1)
	}
	return []byte(contents), nil
}

// piLead writes this binary's Notice receiver for the Pi Lead loader. Without
// --launched it does so only in the recorded Lead pane of a Project whose Pi
// Lead uses the Pi extension, so the global loader runs only there.
func (s *Service) piLead(ctx *axi.Context, args []string) error {
	notLead := axi.Failure("not_pi_lead", "this pane is not a Pi Lead that uses the Pi extension", false)
	launched := len(args) == 1 && args[0] == "--launched"
	if len(args) != 0 && !launched {
		return notLead
	}
	home, err := s.homePath()
	if err != nil {
		return notLead
	}
	if !launched && !s.inPiLeadPane(ctx.Context, home) {
		return notLead
	}
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate posse executable for the pi receiver: %w", err)
	}
	quoted, err := json.Marshal(executable)
	if err != nil {
		return err
	}
	refreshPiLeadLoader(home)
	receiver := filepath.Join(home, "lead-pi-receiver.ts")
	if err := writeFile(receiver, []byte(strings.Replace(leadPiReceiver, `"posse"; // POSSE_EXECUTABLE`, string(quoted)+";", 1))); err != nil {
		return err
	}
	return ctx.Print(axi.Object{{Key: "receiver", Value: receiver}})
}

func (s *Service) inPiLeadPane(ctx context.Context, home string) bool {
	paneID := os.Getenv("HERDR_PANE_ID")
	if paneID == "" {
		return false
	}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return false
	}
	defer db.Close()
	project, err := db.ProjectByLeadPane(ctx, paneID)
	if err != nil || project.IsDown() || s.leadNoticeDelivery(project, "pi") != config.NoticeDeliveryPiExtension {
		return false
	}
	lead, err := db.ProjectLeadAgent(ctx, project.ID)
	return err == nil && lead.Kind == "pi"
}

// refreshPiLeadLoader replaces the global copy that an older `posse setup`
// installed, unless the User changed it, so an upgrade needs no setup run.
func refreshPiLeadLoader(home string) {
	manifestPath := filepath.Join(home, setupManifestName)
	manifest, found, err := readSetupManifest(manifestPath)
	if err != nil || !found || manifest.PiLeadPath == "" || manifest.Binary == "" {
		return
	}
	contents, err := renderLeadPiExtension(manifest.Binary, true)
	if err != nil || fileHash(contents) == manifest.PiLeadHash {
		return
	}
	if _, err := installManagedFile(manifest.PiLeadPath, contents, manifest.PiLeadHash, 0o600); err != nil {
		return
	}
	manifest.PiLeadHash = fileHash(contents)
	_ = writeSetupManifest(manifestPath, manifest)
}

func (s *Service) writeLeadOpenCodePlugin(home string, project store.Project) (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate posse executable for the OpenCode plugin: %w", err)
	}
	quotedExec, err := json.Marshal(executable)
	if err != nil {
		return "", err
	}
	quotedLead, err := json.Marshal(filepath.Join(home, "projects", project.Name, "lead.md"))
	if err != nil {
		return "", err
	}
	contents := strings.Replace(leadOpenCodePlugin, `"posse"; // POSSE_EXECUTABLE`, string(quotedExec)+";", 1)
	contents = strings.Replace(contents, `"lead.md"; // POSSE_LEAD_FILE`, string(quotedLead)+";", 1)
	path := filepath.Join(home, "projects", project.Name, "lead-opencode-plugin.js")
	return path, writeFile(path, []byte(contents))
}

// OpenCode merges OPENCODE_CONFIG_CONTENT after user and project config,
// concatenating plugin lists. Preserve any existing inline config as well.
func openCodePluginConfig(existing, plugin string) (string, error) {
	cfg := map[string]any{}
	if existing != "" {
		if err := json.Unmarshal([]byte(existing), &cfg); err != nil {
			return "", fmt.Errorf("OPENCODE_CONFIG_CONTENT must be a JSON object to add the Lead plugin: %w", err)
		}
		if cfg == nil {
			return "", fmt.Errorf("OPENCODE_CONFIG_CONTENT must be a JSON object to add the Lead plugin")
		}
	}
	plugins, ok := cfg["plugin"]
	if ok {
		list, valid := plugins.([]any)
		if !valid {
			return "", fmt.Errorf("OPENCODE_CONFIG_CONTENT plugin must be an array")
		}
		cfg["plugin"] = append(list, "file://"+plugin)
	} else {
		cfg["plugin"] = []string{"file://" + plugin}
	}
	encoded, err := json.Marshal(cfg)
	return string(encoded), err
}

// queueCodexPrompt hands the prompt to the Lead's own codex session. codex
// holds it until the current turn ends and never touches the composer, so it is
// safe while the pane is focused or the User is typing.
func queueCodexPrompt(ctx context.Context, cwd, session, prompt string) error {
	commandContext, cancel := context.WithTimeout(ctx, codexQueueTimeout)
	defer cancel()
	command := execgroup.CommandContext(commandContext, "codex", "queue", "--thread", session, "--message", prompt)
	command.Dir = cwd
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("codex queue: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}
