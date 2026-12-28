package app

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

//go:embed all:claude_lowkey
var claudeLowkeyFS embed.FS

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

// leadSetupPrompt is the start prompt of every agent `posse up` opens, so
// nothing is typed into the pane. Its turn also creates the session that
// `codex queue` and the OpenCode plugin need.
const leadSetupPrompt = "Run `posse up --instructions`, follow it, and give the User a short status of the Project."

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

func claudeLeadHasWakeHook(cfg config.Config, kind string) bool {
	return kind == "claude" && noticeDelivery(cfg.Kinds[kind]) == config.NoticeDeliveryWatch
}

func noticeDelivery(kind config.Kind) string {
	if kind.NoticeDelivery == "" {
		return config.NoticeDeliveryPrompt
	}
	return kind.NoticeDelivery
}

// leadLaunch is how one Lead agent is started. Opening holds the arguments
// after Args that carry the first prompt; the prompt is the last of them.
type leadLaunch struct {
	Args    []string
	Env     map[string]string
	Opening []string
}

func (s *Service) prepareLeadLaunch(home string, project store.Project, cfg config.Config, kind string) (leadLaunch, error) {
	instructions, err := renderLeadInstructionsForSession(home, project, cfg, kind, claudeLeadHasWakeHook(cfg, kind))
	if err != nil {
		return leadLaunch{}, err
	}
	return s.leadLaunchWith(home, project, cfg, kind, instructions)
}

// prepareBareLeadLaunch opens the agent on the built-in config when cause
// keeps the configured one from starting, so the agent can explain cause.
func (s *Service) prepareBareLeadLaunch(home string, project store.Project, kind string, cause error) (leadLaunch, error) {
	cfg, err := config.Default()
	if err != nil {
		return leadLaunch{}, err
	}
	return s.leadLaunchWith(home, project, cfg, kind, "`posse up` opened you for Project "+project.Name+" with built-in settings because the configured start failed: "+cause.Error()+"\n\nRun `posse up --instructions`, follow what it prints, and tell the User about this failure and its fix.\n")
}

func (s *Service) leadLaunchWith(home string, project store.Project, cfg config.Config, kind, instructions string) (leadLaunch, error) {
	kindConfig := cfg.Kinds[kind]
	var skills posseLaunchSkills
	var err error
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
		return leadLaunch{}, cli.Fail("config_invalid", message)
	}
	instructionsFile := filepath.Join(home, "projects", project.Name, "lead.md")
	if err := writeFile(instructionsFile, []byte(instructions)); err != nil {
		return leadLaunch{}, err
	}
	launch := leadLaunch{
		Args: make([]string, 0, len(kindConfig.AutoApproveArgs)+len(kindConfig.LeadArgs)+len(kindConfig.SystemPromptArgs)+2),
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
		lowkey := filepath.Join(home, "projects", project.Name, "claude-lowkey")
		if err := errors.Join(os.RemoveAll(lowkey), os.CopyFS(lowkey, claudeLowkeyFS)); err != nil {
			return leadLaunch{}, err
		}
		launch.Args = append(launch.Args, "--plugin-dir", skills.ClaudePluginDir, "--plugin-dir", filepath.Join(lowkey, "claude_lowkey"))
		// Claude Code takes the last --autocompact, so the User's harness.claude.args win.
		launch.Args = append([]string{"--autocompact", "250000"}, launch.Args...)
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
			return leadLaunch{}, cli.Fail("config_invalid", "Lead Profile "+profileName+" does not exist")
		}
		if profile.Kind != kind {
			return leadLaunch{}, cli.Fail("config_invalid", "Lead Profile "+profileName+" kind does not match "+kind)
		}
		profileArgs := resolvedProfileArgs(profile, kindConfig)
		if kindConfig.LeadAutoApprove {
			profileArgs = withoutArgumentSequence(profileArgs, kindConfig.AutoApproveArgs)
		}
		launch.Args = append(launch.Args, profileArgs...)
	}
	launch.Args, err = appendEventLaunchArgs(home, project, 0, kind, launch.Args, kind == "claude" && noticeDelivery(kindConfig) == config.NoticeDeliveryWatch)
	if err != nil {
		return leadLaunch{}, err
	}
	launch.Env, err = eventEnvironment(home, project.Name, "", filepath.Join(home, "projects", project.Name, "events"), kind, launch.Env)
	if err != nil {
		return leadLaunch{}, err
	}
	if kind == "claude" {
		launch.Env[claudeHookEnv] = "0"
		if claudeLeadHasWakeHook(cfg, kind) {
			launch.Env[claudeHookEnv] = "1"
		}
	}
	launch.Opening = []string{leadSetupPrompt}
	if kind == "opencode" {
		launch.Opening = []string{"--prompt", leadSetupPrompt}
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

// The global copy is the one `posse update --integrations` installs for every Pi start. The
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
	notLead := cli.Fail("lead_only", "this pane is not a Pi Lead that uses the Pi extension")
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
	paneID := s.callerPane(ctx)
	if paneID == "" {
		return false
	}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return false
	}
	defer db.Close()
	project, found := s.reopenedLead(ctx, db, paneID)
	if !found {
		if project, err = s.projectByLeadPane(ctx, db, paneID); err != nil {
			return false
		}
	}
	if project.IsDown() || s.leadNoticeDelivery(project, "pi") != config.NoticeDeliveryPiExtension {
		return false
	}
	lead, err := db.ProjectLeadAgent(ctx, project.ID)
	return err == nil && lead.Kind == "pi"
}

// refreshPiLeadLoader replaces the global copy that an older `posse update --integrations`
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
	output, err := runExternalCommand(ctx, codexQueueTimeout, cwd, nil, false, "codex", "queue", "--thread", session, "--message", prompt)
	if err != nil {
		return fmt.Errorf("codex queue: %w: %s", err, strings.TrimSpace(output))
	}
	return nil
}
