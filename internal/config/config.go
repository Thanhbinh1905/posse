package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

type Identity struct {
	Lead IdentityRole `toml:"lead" json:"lead"`
}

type IdentityRole struct {
	Name        string `toml:"name" json:"name"`
	Persona     string `toml:"persona" json:"persona"`
	Language    string `toml:"language" json:"language"`
	AddressUser string `toml:"address_user" json:"address_user"`
}

type Lead struct {
	Kind     string            `toml:"kind" json:"kind"`
	Profiles map[string]string `toml:"profiles" json:"profiles"`
}

type Defaults struct {
	MaxWorkers          int    `toml:"max_workers" json:"max_workers"`
	DispatchInheritance string `toml:"dispatch_inheritance" json:"dispatch_inheritance"`
	StallAfter          string `toml:"stall_after" json:"stall_after"`
	IdleAfter           string `toml:"idle_after" json:"idle_after"`
	RecoveryAttempts    int    `toml:"recovery_attempts" json:"recovery_attempts"`
	RecoveryBackoff     string `toml:"recovery_backoff" json:"recovery_backoff"`
	Delivery            string `toml:"delivery" json:"delivery"`
	TargetBranch        string `toml:"target_branch" json:"target_branch"`
	MergeMethod         string `toml:"merge_method" json:"merge_method"`
	LegacyForge         string `toml:"forge" json:"-"`
	PRPoll              string `toml:"pr_poll" json:"pr_poll"`
	DeleteBranchOnMerge bool   `toml:"delete_branch_on_merge" json:"delete_branch_on_merge"`
}

type CILoop struct {
	MaxFixRounds   int    `toml:"max_fix_rounds" json:"max_fix_rounds"`
	RerunCancelled int    `toml:"rerun_cancelled" json:"rerun_cancelled"`
	FlakeWindow    string `toml:"flake_window" json:"flake_window,omitempty"`
}

// FlakeWindowDuration is how far back a failure on another branch makes a
// failing test a known flake. Zero, including a plan frozen before the
// setting existed, disables flake reruns.
func (c CILoop) FlakeWindowDuration() time.Duration {
	window, err := time.ParseDuration(c.FlakeWindow)
	if err != nil {
		return 0
	}
	return window
}

type Pool struct {
	Clean    string   `toml:"clean" json:"clean"`
	Setup    []string `toml:"setup" json:"setup"`
	KeepIdle int      `toml:"keep_idle" json:"keep_idle"`
}

// Research bounds tracked native research children (ADR 0029).
type Research struct {
	Native         string `toml:"native" json:"native"`
	MaxActive      int    `toml:"max_active" json:"max_active"`
	MaxResultBytes int    `toml:"max_result_bytes" json:"max_result_bytes"`
	MaxOutputBytes int    `toml:"max_output_bytes" json:"max_output_bytes"`
	Timeout        string `toml:"timeout" json:"timeout"`
}

// Research modes: tracked admits read-only children through Posse; off leaves
// harness children unmanaged and refuses `posse research start`.
const (
	ResearchTracked = "tracked"
	ResearchOff     = "off"
)

var DefaultResearch = Research{Native: ResearchTracked, MaxActive: 2, MaxResultBytes: 256 << 10, MaxOutputBytes: 8 << 20, Timeout: "30m"}

type Retention struct {
	TaskArtifacts string `toml:"task_artifacts" json:"task_artifacts"`
}

// Up selects the Projects `posse up --all` restores; nil Projects restores
// every Project that is not down.
type Up struct {
	Projects []string `toml:"projects" json:"projects"`
}

// WorkerGoCache bounds the Posse-owned Go build cache shared by every Worker.
// It is valid only in the User config because the cache spans Projects.
type WorkerGoCache struct {
	MaxSize  string `toml:"max_size" json:"max_size"`
	MinAge   string `toml:"min_age" json:"min_age"`
	Interval string `toml:"interval" json:"interval"`
}

type Sandbox struct {
	Confine string `toml:"confine" json:"confine"`
}

// MinWorkerGoCacheAge is the shortest allowed worker_go_cache.min_age. Go
// refreshes a cache entry's mtime only when it is over an hour old, so a
// longer floor keeps every entry used within the last hour.
const MinWorkerGoCacheAge = 2 * time.Hour

var DefaultWorkerGoCache = WorkerGoCache{MaxSize: "8GiB", MinAge: "6h", Interval: "1h"}

type Kind struct {
	Disabled           bool     `toml:"disabled" json:"disabled"`
	AutoApproveArgs    []string `toml:"auto_approve_args" json:"auto_approve_args"`
	LeadAutoApprove    bool     `toml:"lead_auto_approve" json:"lead_auto_approve"`
	ModelArgs          []string `toml:"model_args" json:"model_args"`
	EffortArgs         []string `toml:"effort_args" json:"effort_args"`
	ResumeArgs         []string `toml:"resume_args" json:"resume_args"`
	SystemPromptArgs   []string `toml:"system_prompt_args" json:"system_prompt_args"`
	LeadArgs           []string `toml:"lead_args" json:"lead_args"`
	Prepare            string   `toml:"prepare" json:"prepare"`
	NoticeDelivery     string   `toml:"notice_delivery" json:"notice_delivery"`
	BackgroundCommands bool     `toml:"background_commands" json:"background_commands"`
	Steer              bool     `toml:"steer" json:"steer"`
	InterruptKeys      []string `toml:"interrupt_keys" json:"interrupt_keys"`
}

// Notice delivery modes: how Notices reach a Lead of this kind. An empty value
// means NoticeDeliveryPrompt.
const (
	NoticeDeliveryPrompt         = "prompt"          // type a prompt when the pane is idle and unfocused
	NoticeDeliveryWatch          = "watch"           // the Lead keeps a background `posse inbox --wait`
	NoticeDeliveryCodexQueue     = "codex-queue"     // the daemon queues each batch with `codex queue`
	NoticeDeliveryPiExtension    = "pi-extension"    // a posse pi extension runs `posse inbox --wait`
	NoticeDeliveryOpenCodePlugin = "opencode-plugin" // a Lead-only plugin runs `posse inbox --wait` once the session is idle
)

var NoticeDeliveries = []string{NoticeDeliveryPrompt, NoticeDeliveryWatch, NoticeDeliveryCodexQueue, NoticeDeliveryPiExtension, NoticeDeliveryOpenCodePlugin}

type ModelPrices struct {
	InputPerMillion      *float64 `toml:"input_per_million" json:"input_per_million,omitempty"`
	OutputPerMillion     *float64 `toml:"output_per_million" json:"output_per_million,omitempty"`
	CacheReadPerMillion  *float64 `toml:"cache_read_per_million" json:"cache_read_per_million,omitempty"`
	CacheWritePerMillion *float64 `toml:"cache_write_per_million" json:"cache_write_per_million,omitempty"`
}

type Profile struct {
	Kind   string      `toml:"kind" json:"kind"`
	Model  string      `toml:"model" json:"model"`
	Prices ModelPrices `toml:"prices" json:"prices,omitempty"`
	Effort string      `toml:"effort" json:"effort"`
	Args   []string    `toml:"args" json:"args"`
	// Attribution keeps the agent's commit and PR attribution; off by default.
	Attribution bool `toml:"attribution" json:"attribution,omitempty"`
	// Fallback names the Profile a Worker is relaunched with when this
	// Profile's quota runs out.
	Fallback string `toml:"fallback" json:"fallback,omitempty"`
}

type Rule struct {
	Type   string `toml:"type" json:"type"`
	When   string `toml:"when" json:"when"`
	Use    any    `toml:"use" json:"use"`
	Source string `toml:"-" json:"source"`
}

type Autonomy struct {
	Yolo   bool   `toml:"yolo" json:"yolo"`
	Review string `toml:"review" json:"review"`
	Merge  string `toml:"merge" json:"merge"`
}

// Repository is the per-member policy of a workspace Project.
type Repository struct {
	Delivery     string `toml:"delivery" json:"delivery"`
	TargetBranch string `toml:"target_branch" json:"target_branch"`
	Forge        string `toml:"forge" json:"forge,omitempty"`
	// DeleteBranchOnMerge is nil when the Member inherits the Project value.
	DeleteBranchOnMerge *bool `toml:"delete_branch_on_merge" json:"delete_branch_on_merge,omitempty"`
}

// MemberDeleteBranchOnMerge reports whether Posse deletes a merged Task branch
// of this workspace Member.
func (c Config) MemberDeleteBranchOnMerge(name string) bool {
	if value := c.Repositories[name].DeleteBranchOnMerge; value != nil {
		return *value
	}
	return c.Defaults.DeleteBranchOnMerge
}

type Lowkey struct {
	Lead bool `toml:"lead" json:"lead"`
}

type Notify struct {
	Command string `toml:"command" json:"command"`
}

// Knowledge controls curated User and Project knowledge (ADR 0032).
type Knowledge struct {
	Enabled     bool `toml:"enabled" json:"enabled"`
	BudgetBytes int  `toml:"budget_bytes" json:"budget_bytes"`
}

const DefaultKnowledgeBudgetBytes = 8192

type Config struct {
	Repositories        map[string]Repository `toml:"repositories" json:"repositories"`
	Lowkey              Lowkey                `toml:"lowkey" json:"lowkey"`
	Notify              Notify                `toml:"notify" json:"notify"`
	Knowledge           Knowledge             `toml:"knowledge" json:"knowledge"`
	Skills              Skills                `toml:"skills" json:"skills"`
	Identity            Identity              `toml:"identity" json:"identity"`
	Lead                Lead                  `toml:"lead" json:"lead"`
	Defaults            Defaults              `toml:"defaults" json:"defaults"`
	CILoop              CILoop                `toml:"ci_loop" json:"ci_loop"`
	Pool                Pool                  `toml:"pool" json:"pool"`
	Retention           Retention             `toml:"retention" json:"retention"`
	Research            Research              `toml:"research" json:"research"`
	WorkerGoCache       WorkerGoCache         `toml:"worker_go_cache" json:"worker_go_cache"`
	Sandbox             Sandbox               `toml:"sandbox" json:"sandbox"`
	Up                  Up                    `toml:"up" json:"up"`
	Kinds               map[string]Kind       `toml:"kinds" json:"kinds"`
	Profiles            map[string]Profile    `toml:"profiles" json:"profiles"`
	Dispatch            []Rule                `toml:"dispatch_rules" json:"dispatch"`
	DispatchDefault     DispatchDefault       `toml:"dispatch_default" json:"dispatch_default"`
	Autonomy            Autonomy              `toml:"autonomy" json:"autonomy"`
	ProjectName         string                `toml:"-" json:"-"`
	Files               []string              `toml:"-" json:"-"`
	LeadLanguageDefault bool                  `toml:"-" json:"-"`
	Warnings            []string              `toml:"-" json:"-"`
}

type DispatchDefault struct {
	Use    string `toml:"use" json:"use"`
	Source string `toml:"-" json:"source,omitempty"`
}

type InvalidError struct {
	File   string
	Key    string
	Reason string
	Cause  error
}

func (e *InvalidError) Error() string {
	if e.Cause != nil {
		return fmt.Sprintf("%s: %s: %v", e.File, e.Key, e.Cause)
	}
	return fmt.Sprintf("%s: %s: %s", e.File, e.Key, e.Reason)
}

func (e *InvalidError) Unwrap() error { return e.Cause }

func LoadReadOnly(home, projectName string) (Config, error) { return Load(home, projectName) }

// ValidateAll checks every stored User and Project config without writing
// vocabulary migrations or markers.
func ValidateAll(home string) error {
	if home == "" {
		var err error
		home, err = DefaultHome()
		if err != nil {
			return err
		}
	}
	if _, err := Load(home, ""); err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(home, "projects"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		projectDir := filepath.Join(home, "projects", entry.Name())
		info, err := os.Stat(projectDir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			continue
		}
		path := filepath.Join(projectDir, "config.toml")
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if _, err := Load(home, entry.Name()); err != nil {
			return err
		}
	}
	return nil
}

// ValidationIssues reports every detectable issue in the global config and the
// selected Project config without writing vocabulary migrations or markers.
func ValidationIssues(home, projectName string) []error {
	if home == "" {
		var err error
		home, err = DefaultHome()
		if err != nil {
			return []error{err}
		}
	}
	_, issues := loadConfig(home, projectName)
	return issues
}

func uniqueValidationErrors(issues []error) []error {
	seen := make(map[string]struct{}, len(issues))
	unique := make([]error, 0, len(issues))
	for _, issue := range issues {
		if issue == nil {
			continue
		}
		key := issue.Error()
		if _, found := seen[key]; found {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, issue)
	}
	return unique
}

func Load(home, projectName string) (Config, error) {
	if home == "" {
		var err error
		home, err = DefaultHome()
		if err != nil {
			return Config{}, err
		}
	}
	cfg, issues := loadConfig(home, projectName)
	if len(issues) > 0 {
		return Config{}, issues[0]
	}
	return cfg, nil
}

func loadConfig(home, projectName string) (Config, []error) {
	globalPath := ConfigPath(home, "")
	global, removed, issues := readSettings(globalPath, false)
	var project map[string]any
	projectPath := ""
	if projectName != "" {
		projectPath = ConfigPath(home, projectName)
		values, ignored, errs := readSettings(projectPath, true)
		project = values
		removed = append(removed, ignored...)
		issues = append(issues, errs...)
	}
	cfg, err := configFromMaps(globalPath, global, projectPath, project, projectName)
	if err != nil {
		return Config{}, append(issues, err)
	}
	if len(removed) > 0 {
		slices.Sort(removed)
		cfg.Warnings = append(cfg.Warnings, "ignored removed config keys: "+strings.Join(slices.Compact(removed), ", "))
	}
	return cfg, uniqueValidationErrors(append(issues, cfg.ValidationIssues(projectName != "")...))
}

func configFromMaps(globalPath string, global map[string]any, projectPath string, project map[string]any, projectName string) (Config, error) {
	globalRules, _ := tableEntries(global["dispatch_rules"])
	projectRules, _ := tableEntries(project["dispatch_rules"])
	projectRuleCount := len(projectRules)
	merged := mergeMaps(defaultMap(), runtimeValues(global))
	merged = mergeMaps(merged, runtimeValues(project))
	merged["dispatch_rules"] = append(projectRules, globalRules...)
	defaultSource := "global"
	if _, ok := project["dispatch.default"]; ok {
		defaultSource = "project"
	}
	var buffer bytes.Buffer
	if err := toml.NewEncoder(&buffer).Encode(merged); err != nil {
		return Config{}, &InvalidError{File: globalPath, Key: "config", Cause: err}
	}
	var cfg Config
	metadata, err := toml.Decode(buffer.String(), &cfg)
	if err != nil {
		file := globalPath
		if projectPath != "" {
			file = projectPath
		}
		return Config{}, &InvalidError{File: file, Key: tomlErrorKey(err), Cause: err}
	}
	if undecoded := metadata.Undecoded(); len(undecoded) > 0 {
		field := undecoded[0]
		return Config{}, &InvalidError{File: globalPath, Key: field.String(), Reason: "unknown configuration key"}
	}
	for i := range cfg.Dispatch {
		cfg.Dispatch[i].Source = "global"
		if i < projectRuleCount {
			cfg.Dispatch[i].Source = "project"
		}
	}
	if cfg.DispatchDefault.Use != "" {
		cfg.DispatchDefault.Source = defaultSource
	}
	cfg.ProjectName = projectName
	cfg.LeadLanguageDefault = !hasLeadLanguage(global) && !hasLeadLanguage(project)
	cfg.Files = []string{globalPath}
	if projectPath != "" {
		cfg.Files = append(cfg.Files, projectPath)
	}
	cfg.normalizeBuiltins()
	cfg.ignoreRemovedSkills()
	return cfg, nil
}

func hasLeadLanguage(values map[string]any) bool {
	_, found := values["identity.language"]
	return found
}

func mergeMaps(base, override map[string]any) map[string]any {
	result := make(map[string]any, len(base)+len(override))
	for key, value := range base {
		result[key] = clone(value)
	}
	for key, value := range override {
		if baseMap, ok := result[key].(map[string]any); ok {
			if overrideMap, overrideOK := value.(map[string]any); overrideOK {
				result[key] = mergeMaps(baseMap, overrideMap)
				continue
			}
		}
		result[key] = clone(value)
	}
	return result
}

func clone(value any) any {
	switch v := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for key, item := range v {
			out[key] = clone(item)
		}
		return out
	case []map[string]any:
		out := make([]map[string]any, len(v))
		for i, item := range v {
			copyMap := clone(item).(map[string]any)
			out[i] = copyMap
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = clone(item)
		}
		return out
	default:
		return value
	}
}

func defaultMap() map[string]any {
	return map[string]any{
		"identity": map[string]any{
			"lead": map[string]any{"name": "Lead", "persona": "", "language": "en", "address_user": ""},
		},
		"pool":            map[string]any{"clean": "warm", "setup": []string{}, "keep_idle": 4},
		"retention":       map[string]any{"task_artifacts": "2160h"},
		"research":        map[string]any{"native": DefaultResearch.Native, "max_active": DefaultResearch.MaxActive, "max_result_bytes": DefaultResearch.MaxResultBytes, "max_output_bytes": DefaultResearch.MaxOutputBytes, "timeout": DefaultResearch.Timeout},
		"worker_go_cache": map[string]any{"max_size": DefaultWorkerGoCache.MaxSize, "min_age": DefaultWorkerGoCache.MinAge, "interval": DefaultWorkerGoCache.Interval},
		"sandbox":         map[string]any{"confine": "auto"},
		"ci_loop":         map[string]any{"max_fix_rounds": 3, "rerun_cancelled": 1, "flake_window": "168h"},
		"lead":            map[string]any{"kind": "", "profiles": map[string]any{}},
		"lowkey":          map[string]any{"lead": false},
		"notify":          map[string]any{"command": ""},
		"knowledge":       map[string]any{"enabled": true, "budget_bytes": DefaultKnowledgeBudgetBytes},
		"defaults": map[string]any{
			"max_workers": 4, "dispatch_inheritance": "kind", "stall_after": "20m", "idle_after": "3m", "recovery_attempts": 3, "recovery_backoff": "5s", "delivery": "greenhouse",
			"merge_method": "squash", "pr_poll": "2m",
			"delete_branch_on_merge": true,
		},
		"kinds": map[string]any{
			"claude":   map[string]any{"disabled": false, "auto_approve_args": []string{"--dangerously-skip-permissions"}, "lead_auto_approve": true, "model_args": []string{"--model", "{model}"}, "effort_args": []string{"--effort", "{effort}"}, "resume_args": []string{"--resume", "{session}"}, "system_prompt_args": []string{"--append-system-prompt-file", "{file}"}, "prepare": "claude-trust", "notice_delivery": NoticeDeliveryWatch, "background_commands": true, "steer": true, "interrupt_keys": []string{"ctrl+c"}},
			"codex":    map[string]any{"disabled": false, "auto_approve_args": []string{"--dangerously-bypass-approvals-and-sandbox"}, "lead_auto_approve": true, "model_args": []string{"-m", "{model}"}, "effort_args": []string{"-c", "model_reasoning_effort={effort}"}, "resume_args": []string{"resume", "{session}"}, "system_prompt_args": []string{"-c", "developer_instructions={text}"}, "lead_args": []string{"--sandbox", "danger-full-access"}, "prepare": "codex-trust", "notice_delivery": NoticeDeliveryCodexQueue, "steer": true, "interrupt_keys": []string{"esc"}},
			"pi":       map[string]any{"disabled": false, "model_args": []string{"--model", "{model}"}, "effort_args": []string{"--thinking", "{effort}"}, "resume_args": []string{"--session", "{session}"}, "system_prompt_args": []string{"--append-system-prompt", "{file}"}, "notice_delivery": NoticeDeliveryPiExtension, "steer": true, "interrupt_keys": []string{"esc"}},
			"opencode": map[string]any{"disabled": false, "auto_approve_args": []string{"--auto"}, "lead_auto_approve": true, "model_args": []string{"--model", "{model}"}, "resume_args": []string{"--session", "{session}"}, "notice_delivery": NoticeDeliveryOpenCodePlugin, "interrupt_keys": []string{"esc"}},
		},
		"profiles":         map[string]any{},
		"dispatch_default": map[string]any{"use": ""},
	}
}

func (c *Config) normalizeBuiltins() {
	if c.Kinds == nil {
		c.Kinds = map[string]Kind{}
	}
	if _, ok := c.Kinds["claude"]; !ok {
		c.Kinds["claude"] = Kind{AutoApproveArgs: []string{"--dangerously-skip-permissions"}, LeadAutoApprove: true, ModelArgs: []string{"--model", "{model}"}, EffortArgs: []string{"--effort", "{effort}"}, ResumeArgs: []string{"--resume", "{session}"}, SystemPromptArgs: []string{"--append-system-prompt-file", "{file}"}, Prepare: "claude-trust", NoticeDelivery: NoticeDeliveryWatch, BackgroundCommands: true, Steer: true, InterruptKeys: []string{"ctrl+c"}}
	}
	if _, ok := c.Kinds["codex"]; !ok {
		c.Kinds["codex"] = Kind{AutoApproveArgs: []string{"--dangerously-bypass-approvals-and-sandbox"}, LeadAutoApprove: true, ModelArgs: []string{"-m", "{model}"}, EffortArgs: []string{"-c", "model_reasoning_effort={effort}"}, ResumeArgs: []string{"resume", "{session}"}, SystemPromptArgs: []string{"-c", "developer_instructions={text}"}, LeadArgs: []string{"--sandbox", "danger-full-access"}, Prepare: "codex-trust", NoticeDelivery: NoticeDeliveryCodexQueue, Steer: true, InterruptKeys: []string{"esc"}}
	}
	if _, ok := c.Kinds["pi"]; !ok {
		c.Kinds["pi"] = Kind{ModelArgs: []string{"--model", "{model}"}, EffortArgs: []string{"--thinking", "{effort}"}, ResumeArgs: []string{"--session", "{session}"}, SystemPromptArgs: []string{"--append-system-prompt", "{file}"}, NoticeDelivery: NoticeDeliveryPiExtension, Steer: true, InterruptKeys: []string{"esc"}}
	}
	if _, ok := c.Kinds["opencode"]; !ok {
		c.Kinds["opencode"] = Kind{AutoApproveArgs: []string{"--auto"}, LeadAutoApprove: true, ModelArgs: []string{"--model", "{model}"}, ResumeArgs: []string{"--session", "{session}"}, NoticeDelivery: NoticeDeliveryOpenCodePlugin, InterruptKeys: []string{"esc"}}
	}
	if c.Pool.Clean == "" {
		c.Pool.Clean = "warm"
	}
	if c.Retention.TaskArtifacts == "" {
		c.Retention.TaskArtifacts = "2160h"
	}
	if c.Research.Native == "" {
		c.Research.Native = DefaultResearch.Native
	}
	if c.Research.Timeout == "" {
		c.Research.Timeout = DefaultResearch.Timeout
	}
	if c.WorkerGoCache.MaxSize == "" {
		c.WorkerGoCache.MaxSize = DefaultWorkerGoCache.MaxSize
	}
	if c.WorkerGoCache.MinAge == "" {
		c.WorkerGoCache.MinAge = DefaultWorkerGoCache.MinAge
	}
	if c.WorkerGoCache.Interval == "" {
		c.WorkerGoCache.Interval = DefaultWorkerGoCache.Interval
	}
	if c.Profiles == nil {
		c.Profiles = map[string]Profile{}
	}
	if c.Repositories == nil {
		c.Repositories = map[string]Repository{}
	}
	if c.Lead.Profiles == nil {
		c.Lead.Profiles = map[string]string{}
	}
}

func (c Config) Validate(projectFile bool) error {
	issues := c.ValidationIssues(projectFile)
	if len(issues) == 0 {
		return nil
	}
	return issues[0]
}

// ValidationIssues returns all independent semantic config errors in stable
// order. Validate retains the first error for normal load and setup paths.
func (c Config) ValidationIssues(projectFile bool) []error {
	file := "config.toml"
	if len(c.Files) > 0 {
		file = c.Files[len(c.Files)-1]
	}
	var issues []error
	add := func(key, reason string) {
		issues = append(issues, &InvalidError{File: file, Key: key, Reason: reason})
	}
	addErr := func(key string, err error) {
		issues = append(issues, settingIssue(file, key, err))
	}
	if c.Defaults.MaxWorkers < 1 {
		add("defaults.max_workers", "must be positive")
	}
	if !oneOf(c.Defaults.DispatchInheritance, "kind", "lead_profile") {
		add("defaults.dispatch_inheritance", "must be kind or lead_profile")
	}
	if !oneOf(c.Research.Native, ResearchTracked, ResearchOff) {
		add("research.native", "must be tracked or off")
	}
	if c.Knowledge.BudgetBytes < 1 {
		add("knowledge.budget_bytes", "must be positive")
	}
	if c.Research.MaxActive < 1 {
		add("research.max_active", "must be positive")
	}
	if c.Research.MaxResultBytes < 1 {
		add("research.max_result_bytes", "must be positive")
	}
	if c.Research.MaxOutputBytes < c.Research.MaxResultBytes {
		add("research.max_output_bytes", "must be at least research.max_result_bytes")
	}
	if timeout, err := time.ParseDuration(c.Research.Timeout); err != nil || timeout <= 0 {
		add("research.timeout", "must be a positive duration")
	}
	if c.Defaults.RecoveryAttempts < 1 {
		add("defaults.recovery_attempts", "must be positive")
	}
	if backoff, err := time.ParseDuration(c.Defaults.RecoveryBackoff); err != nil || backoff <= 0 {
		add("defaults.recovery_backoff", "must be a positive duration")
	}
	if stall, err := time.ParseDuration(c.Defaults.StallAfter); err != nil || stall <= 0 {
		add("defaults.stall_after", "must be a positive duration")
	}
	if idle, err := time.ParseDuration(c.Defaults.IdleAfter); err != nil || idle <= 0 {
		add("defaults.idle_after", "must be a positive duration")
	}
	if prPoll, err := time.ParseDuration(c.Defaults.PRPoll); err != nil || prPoll <= 0 {
		add("defaults.pr_poll", "must be a positive duration")
	}
	if err := ValidateDelivery(c.Defaults.Delivery); err != nil {
		addErr("defaults.delivery", err)
	}
	for _, name := range sortedMapKeys(c.Repositories) {
		repo := c.Repositories[name]
		if !oneOf(repo.Forge, "", "auto", "github", "gitlab") {
			add("repositories."+name+".forge", "must be auto, github or gitlab")
		}
	}
	if !oneOf(c.Defaults.MergeMethod, "squash", "merge", "rebase") {
		add("defaults.merge_method", "must be squash, merge or rebase")
	}
	if !oneOf(c.Pool.Clean, "warm", "pristine") {
		add("pool.clean", "must be warm or pristine")
	}
	if projectFile {
		if c.Autonomy.Yolo {
			c.Autonomy.Review = "lead"
			c.Autonomy.Merge = "auto"
		}
		if c.Autonomy.Review != "" && !oneOf(c.Autonomy.Review, "ask", "lead") {
			add("autonomy.review", "must be ask or lead")
		}
		if c.Autonomy.Merge != "" && !oneOf(c.Autonomy.Merge, "ask", "auto") {
			add("autonomy.merge", "must be ask or auto")
		}
	} else if !reflect.DeepEqual(c.Autonomy, Autonomy{}) {
		add("autonomy", "autonomy is valid only in a Project config")
	}
	if c.DispatchDefault.Use != "" {
		if _, ok := c.Profiles[c.DispatchDefault.Use]; !ok {
			add("dispatch.default", "references unknown Profile "+c.DispatchDefault.Use)
		}
	}
	for i, rule := range c.Dispatch {
		if rule.Type != "" && !oneOf(rule.Type, "change", "research", "review") {
			add(fmt.Sprintf("dispatch_rules[%d].type", i), "must be change, research or review")
		}
		names := rule.ProfileNames()
		if len(names) == 0 {
			add(fmt.Sprintf("dispatch_rules[%d].use", i), "must name a Profile or a nonempty list of Profiles")
		}
		for _, name := range names {
			if _, ok := c.Profiles[name]; !ok {
				add(fmt.Sprintf("dispatch_rules[%d].use", i), "references unknown Profile "+name)
			}
		}
	}
	for _, name := range sortedMapKeys(c.Profiles) {
		profile := c.Profiles[name]
		if profile.Kind == "" {
			add("profiles."+name+".harness", "must name a Worker kind")
			continue
		}
		kind := c.Kinds[profile.Kind]
		profileFile := c.profileFile(name, file)
		if profile.Model != "" && len(kind.ModelArgs) == 0 {
			issues = append(issues, &InvalidError{File: profileFile, Key: "profiles." + name + ".model", Reason: "Worker kind has no model_args template"})
		}
		if profile.Effort != "" && len(kind.EffortArgs) == 0 {
			issues = append(issues, &InvalidError{File: profileFile, Key: "profiles." + name + ".effort", Reason: "Worker kind has no effort_args template"})
		}
		if reason := c.fallbackIssue(name); reason != "" {
			issues = append(issues, &InvalidError{File: profileFile, Key: "profiles." + name + ".fallback", Reason: reason})
		}
	}
	for _, kind := range sortedMapKeys(c.Lead.Profiles) {
		profileName := c.Lead.Profiles[kind]
		if profileName == "" {
			add("lead.profiles."+kind, "must name a Profile")
			continue
		}
		profile, ok := c.Profiles[profileName]
		if !ok {
			add("lead.profiles."+kind, "references unknown Profile "+profileName)
			continue
		}
		if profile.Kind != kind {
			add("lead.profiles."+kind, "Profile kind must be "+kind)
		}
	}
	for _, name := range sortedMapKeys(c.Kinds) {
		kind := c.Kinds[name]
		if kind.NoticeDelivery != "" && !oneOf(kind.NoticeDelivery, NoticeDeliveries...) {
			add("kinds."+name+".notice_delivery", "must be one of "+strings.Join(NoticeDeliveries, ", "))
		}
		if name != "claude" && kind.NoticeDelivery == NoticeDeliveryWatch && !kind.BackgroundCommands {
			add("kinds."+name+".notice_delivery", "watch requires background_commands = true")
		}
	}
	if c.Pool.KeepIdle < 0 {
		add("pool.keep_idle", "cannot be negative")
	}
	issues = append(issues, c.skillIssues(file)...)
	return uniqueValidationErrors(issues)
}

// fallbackIssue reports why a Profile's fallback chain cannot terminate in
// known Profiles, or "" when it does.
func (c Config) fallbackIssue(name string) string {
	seen := map[string]bool{name: true}
	for current := name; ; {
		next := c.Profiles[current].Fallback
		if next == "" {
			return ""
		}
		if _, ok := c.Profiles[next]; !ok {
			if current == name {
				return "references unknown Profile " + next
			}
			return ""
		}
		if seen[next] {
			if next == name {
				return "fallback chain returns to " + name
			}
			return ""
		}
		seen[next] = true
		current = next
	}
}

func (c Config) profileFile(name, fallback string) string {
	return c.tableKeyFile("profiles", name, fallback)
}

// tableKeyFile names the last config file that sets table.key.
func (c Config) tableKeyFile(table, key, fallback string) string {
	for i := len(c.Files) - 1; i >= 0; i-- {
		contents, err := os.ReadFile(c.Files[i])
		if err != nil {
			continue
		}
		var values map[string]any
		if _, err := toml.Decode(string(contents), &values); err != nil {
			continue
		}
		if entries, ok := values[table].(map[string]any); ok {
			if _, found := entries[key]; found {
				return c.Files[i]
			}
		}
	}
	return fallback
}

func oneOf(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if value == candidate {
			return true
		}
	}
	return false
}

func tomlErrorKey(err error) string {
	message := err.Error()
	if index := strings.Index(message, "(at "); index >= 0 {
		return strings.TrimSpace(message[:index])
	}
	return "config"
}

// EqualConfig is useful in tests that verify deep merge and map isolation.
func EqualConfig(left, right Config) bool { return reflect.DeepEqual(left, right) }
