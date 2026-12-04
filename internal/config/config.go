package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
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
	AutoTeardown        string `toml:"auto_teardown" json:"auto_teardown"`
	RecoveryAttempts    int    `toml:"recovery_attempts" json:"recovery_attempts"`
	RecoveryBackoff     string `toml:"recovery_backoff" json:"recovery_backoff"`
	Delivery            string `toml:"delivery" json:"delivery"`
	MergeMode           string `toml:"-" json:"-"`
	TargetBranch        string `toml:"target_branch" json:"target_branch"`
	MergeMethod         string `toml:"merge_method" json:"merge_method"`
	// RequireCurrentTarget enables ADR 0019's current-target rule and the
	// ADR 0031 merge queue; off by default.
	RequireCurrentTarget bool   `toml:"require_current_target" json:"require_current_target"`
	LegacyForge          string `toml:"forge" json:"-"`
	PRPoll               string `toml:"pr_poll" json:"pr_poll"`
	Review               string `toml:"-" json:"-"`
	DeleteBranchOnMerge  bool   `toml:"delete_branch_on_merge" json:"delete_branch_on_merge"`
}

type ReviewLoop struct {
	Enabled           bool     `toml:"enabled" json:"enabled"`
	GreenhouseTimeout string   `toml:"greenhouse_timeout" json:"greenhouse_timeout"`
	MaxRounds         int      `toml:"max_rounds" json:"max_rounds"`
	BlockAt           string   `toml:"block_at" json:"block_at"`
	AutoStart         bool     `toml:"auto_start" json:"auto_start"`
	Docs              bool     `toml:"docs" json:"docs"`
	Guidance          []string `toml:"guidance" json:"guidance"`
	Profile           string   `toml:"profile" json:"profile"`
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

type FullPipeline struct {
	RunWorkflows bool `toml:"run_workflows" json:"run_workflows"`
}

type Pipeline struct {
	CandidateFiles []string `toml:"candidate_files" json:"candidate_files"`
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
	NoticeDeliveryWatch          = "watch"           // Claude owns a bounded Stop hook; other kinds use a background Watch
	NoticeDeliveryCodexQueue     = "codex-queue"     // posse queues the prompt with `codex queue`
	NoticeDeliveryPiExtension    = "pi-extension"    // a posse pi extension runs `posse watch`
	NoticeDeliveryOpenCodePlugin = "opencode-plugin" // a Lead-only plugin queues watch batches through the session API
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
	CandidateFiles []string `toml:"candidate_files" json:"candidate_files"`
	Delivery       string   `toml:"delivery" json:"delivery"`
	Review         string   `toml:"-" json:"-"`
	ReviewProvider string   `toml:"-" json:"-"`
	MergeMode      string   `toml:"-" json:"-"`
	TargetBranch   string   `toml:"target_branch" json:"target_branch"`
	Forge          string   `toml:"forge" json:"forge,omitempty"`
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

type Budget struct {
	DailyTokens int64 `toml:"daily_tokens" json:"daily_tokens"`
	TaskTokens  int64 `toml:"task_tokens" json:"task_tokens"`
}

const DefaultKnowledgeBudgetBytes = 8192

type Config struct {
	ReviewParallel      string                `toml:"review_parallel" json:"review_parallel"`
	Repositories        map[string]Repository `toml:"repositories" json:"repositories"`
	ReviewProvider      string                `toml:"-" json:"-"`
	Lowkey              Lowkey                `toml:"lowkey" json:"lowkey"`
	Notify              Notify                `toml:"notify" json:"notify"`
	Knowledge           Knowledge             `toml:"knowledge" json:"knowledge"`
	Budget              Budget                `toml:"budget" json:"budget"`
	Skills              Skills                `toml:"skills" json:"skills"`
	Identity            Identity              `toml:"identity" json:"identity"`
	Lead                Lead                  `toml:"lead" json:"lead"`
	Defaults            Defaults              `toml:"defaults" json:"defaults"`
	ReviewLoop          ReviewLoop            `toml:"review_loop" json:"review_loop"`
	CILoop              CILoop                `toml:"ci_loop" json:"ci_loop"`
	FullPipeline        FullPipeline          `toml:"full_pipeline" json:"full_pipeline"`
	Pipeline            Pipeline              `toml:"pipeline" json:"pipeline"`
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

func Load(home, projectName string) (Config, error) {
	return loadConfig(home, projectName, true)
}

func LoadReadOnly(home, projectName string) (Config, error) {
	return loadConfig(home, projectName, false)
}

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
	if _, err := loadConfig(home, "", false); err != nil {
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
		if _, err := loadConfig(home, entry.Name(), false); err != nil {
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
	globalPath := filepath.Join(home, "config.toml")
	global, _, globalErr := readConfigMap(globalPath, false)
	issues := []error{}
	if globalErr != nil {
		issues = append(issues, globalErr)
		global = map[string]any{}
	}
	removeLegacyGateSettings(globalPath, global)
	if _, found := global["autonomy"]; found {
		issues = append(issues, &InvalidError{File: globalPath, Key: "autonomy", Reason: "autonomy is valid only in a Project config"})
	}
	issues = append(issues, SchemaValidationErrors(globalPath, global, false)...)

	projectPath := ""
	var project map[string]any
	var projectErr error
	if projectName != "" {
		projectPath = filepath.Join(home, "projects", projectName, "config.toml")
		project, _, projectErr = readConfigMap(projectPath, false)
		if projectErr != nil {
			issues = append(issues, projectErr)
			project = map[string]any{}
		}
		removeLegacyGateSettings(projectPath, project)
		for _, table := range userConfigOnlyTables {
			if _, found := project[table]; found {
				issues = append(issues, &InvalidError{File: projectPath, Key: table, Reason: userConfigOnlyReason(table)})
			}
		}
		issues = append(issues, SchemaValidationErrors(projectPath, project, true)...)
	}
	if globalErr == nil && projectErr == nil {
		cfg, err := configFromMaps(globalPath, global, projectPath, project, projectName)
		if err != nil {
			issues = append(issues, err)
		} else {
			issues = append(issues, cfg.ValidationIssues(projectName != "")...)
		}
	}
	return uniqueValidationErrors(issues)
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

func loadConfig(home, projectName string, migrate bool) (Config, error) {
	if home == "" {
		var err error
		home, err = DefaultHome()
		if err != nil {
			return Config{}, err
		}
	}
	globalPath := filepath.Join(home, "config.toml")
	global, globalMigrationReport, err := readConfigMap(globalPath, migrate)
	if err != nil {
		return Config{}, err
	}
	warnings := append([]string(nil), globalMigrationReport...)
	warnings = append(warnings, removeLegacyGateSettings(globalPath, global)...)
	warnings = append(warnings, removeDeprecatedSettings(globalPath, global)...)
	warnings = append(warnings, legacyForgeWarnings(globalPath, "", global)...)
	if _, found := global["autonomy"]; found {
		return Config{}, &InvalidError{File: globalPath, Key: "autonomy", Reason: "autonomy is valid only in a Project config"}
	}
	if err := ValidateSchemaMap(globalPath, global, false); err != nil {
		return Config{}, err
	}
	projectPath := ""
	var project map[string]any
	if projectName != "" {
		projectPath = filepath.Join(home, "projects", projectName, "config.toml")
		var projectMigrationReport []string
		project, projectMigrationReport, err = readConfigMap(projectPath, migrate)
		if err != nil {
			return Config{}, err
		}
		warnings = append(warnings, projectMigrationReport...)
		warnings = append(warnings, removeLegacyGateSettings(projectPath, project)...)
		warnings = append(warnings, removeDeprecatedSettings(projectPath, project)...)
		warnings = append(warnings, legacyForgeWarnings(projectPath, projectName, project)...)
		for _, table := range userConfigOnlyTables {
			if _, found := project[table]; found {
				return Config{}, &InvalidError{File: projectPath, Key: table, Reason: userConfigOnlyReason(table)}
			}
		}
		if err := ValidateSchemaMap(projectPath, project, true); err != nil {
			return Config{}, err
		}
	}
	cfg, err := configFromMaps(globalPath, global, projectPath, project, projectName)
	if err != nil {
		return Config{}, err
	}
	cfg.Warnings = warnings
	if err := cfg.Validate(projectName != ""); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// autoRecoverRemoved explains defaults.auto_recover: Posse never restarts
// agents on its own (ADR 0035), so a config that sets it fails to load.
const autoRecoverRemoved = "was removed: Posse no longer restarts agents automatically. Delete the key; run `posse up --all` to restore Projects after a Herdr restart"

func removeLegacyGateSettings(path string, values map[string]any) []string {
	warnings := []string{}
	if _, found := values["gate"]; found {
		delete(values, "gate")
		warnings = append(warnings, fmt.Sprintf("%s: gate was removed and is ignored", path))
	}
	if defaults, ok := values["defaults"].(map[string]any); ok {
		if _, found := defaults["gate"]; found {
			delete(defaults, "gate")
			warnings = append(warnings, fmt.Sprintf("%s: defaults.gate was removed and is ignored; PR delivery uses forge CI, local delivery has no automated verification", path))
		}
	}
	if repositories, ok := values["repositories"].(map[string]any); ok {
		for name, raw := range repositories {
			if repository, ok := raw.(map[string]any); ok {
				if _, found := repository["gate"]; found {
					delete(repository, "gate")
					warnings = append(warnings, fmt.Sprintf("%s: repositories.%s.gate was removed and is ignored", path, name))
				}
			}
		}
	}
	if _, found := values["gate_loop"]; found {
		delete(values, "gate_loop")
		warnings = append(warnings, fmt.Sprintf("%s: gate_loop was removed and is ignored", path))
	}
	return warnings
}

func removeDeprecatedSettings(path string, values map[string]any) []string {
	identity, ok := values["identity"].(map[string]any)
	if !ok {
		return nil
	}
	worker, ok := identity["worker"].(map[string]any)
	if !ok {
		return nil
	}
	if _, found := worker["display_prefix"]; !found {
		return nil
	}
	delete(worker, "display_prefix")
	if len(worker) == 0 {
		delete(identity, "worker")
	}
	return []string{fmt.Sprintf("%s: identity.worker.display_prefix was removed and is ignored as deprecated", path)}
}

func legacyForgeWarnings(path, projectName string, values map[string]any) []string {
	var warnings []string
	warn := func(key string, value any) {
		guidance := "To use auto-detection, remove this entry. To keep an explicit forge, first set " + repositoryForgeKey + " for each affected repository."
		if value == "auto" {
			guidance = "Remove this entry once any inherited explicit defaults.forge has been migrated."
		}
		warnings = append(warnings, fmt.Sprintf("%s: %s was removed from the public schema but is still honored for compatibility. %s", path, key, guidance))
	}
	if defaults, ok := values["defaults"].(map[string]any); ok {
		if value, found := defaults["forge"]; found {
			warn(legacyForgeKey, value)
		}
	}
	if value, found := values["forge"]; projectName != "" && found {
		warn("forge", value)
	}
	return warnings
}

func configFromMaps(globalPath string, global map[string]any, projectPath string, project map[string]any, projectName string) (Config, error) {
	globalRules, globalDefault := extractDispatch(global)
	merged := mergeMaps(defaultMap(), global)
	projectRuleCount, defaultSource := 0, "global"
	if projectName != "" {
		projectRules, projectDefault := extractDispatch(project)
		project = applyProjectScalars(project)
		merged = mergeMaps(merged, project)
		merged["dispatch_rules"] = append(projectRules, globalRules...)
		projectRuleCount = len(projectRules)
		if projectDefault != "" {
			globalDefault, defaultSource = projectDefault, "project"
		}
	} else {
		merged["dispatch_rules"] = globalRules
	}
	if globalDefault != "" {
		merged["dispatch_default"] = map[string]any{"use": globalDefault}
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
	if cfg.Autonomy.Yolo {
		cfg.Autonomy.Review = "lead"
		cfg.Autonomy.Merge = "auto"
	}
	return cfg, nil
}

func hasLeadLanguage(values map[string]any) bool {
	identity, _ := values["identity"].(map[string]any)
	lead, _ := identity["lead"].(map[string]any)
	_, found := lead["language"]
	return found
}

func readConfigMap(path string, migrate bool) (map[string]any, []string, error) {
	var migrationReport []string
	if migrate {
		if err := migrateVocabularyFile(path); err != nil {
			return nil, nil, err
		}
		migrationReport = takeDeliveryMigrationReport(path)
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, migrationReport, nil
	}
	if err != nil {
		return nil, nil, err
	}
	var decoded map[string]any
	if _, err := toml.Decode(string(data), &decoded); err != nil {
		return nil, nil, &InvalidError{File: path, Key: tomlErrorKey(err), Cause: err}
	}
	if decoded == nil {
		decoded = map[string]any{}
	}
	if !migrate {
		version, err := vocabularyVersion(data, path)
		if err != nil {
			return nil, nil, err
		}
		if version < 3 {
			if version == 1 {
				migrateReviewPolicies(decoded, "")
			} else if _, err := migrateVocabularyMap(decoded, ""); err != nil {
				return nil, nil, &InvalidError{File: path, Key: "config", Cause: err}
			}
		}
		_, _, err = migrateDeliverySettings(decoded, "")
		if err != nil {
			var invalid *InvalidError
			if errors.As(err, &invalid) {
				invalid.File = path
			}
			return nil, nil, err
		}
	}
	return decoded, migrationReport, nil
}

func extractDispatch(values map[string]any) ([]any, string) {
	raw, found := values["dispatch"]
	if !found {
		return nil, ""
	}
	delete(values, "dispatch")
	entries, _ := raw.([]map[string]any)
	var rules []any
	defaultProfile := ""
	if table, ok := raw.(map[string]any); ok {
		if fallback, ok := table["default"].(map[string]any); ok {
			defaultProfile, _ = fallback["use"].(string)
		}
		return rules, defaultProfile
	}
	for _, entry := range entries {
		if fallback, ok := entry["default"].(map[string]any); ok {
			if use, ok := fallback["use"].(string); ok {
				defaultProfile = use
			}
			delete(entry, "default")
		}
		if len(entry) > 0 {
			rules = append(rules, entry)
		}
	}
	return rules, defaultProfile
}

func applyProjectScalars(project map[string]any) map[string]any {
	defaults, ok := project["defaults"].(map[string]any)
	if !ok {
		defaults = map[string]any{}
	}
	for _, key := range []string{"max_workers", "stall_after", "idle_after", "auto_teardown", "delivery", "merge_method", "forge", "pr_poll"} {
		if value, found := project[key]; found {
			defaults[key] = value
			delete(project, key)
		}
	}
	if len(defaults) > 0 {
		project["defaults"] = defaults
	}
	return project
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
		"review_loop":     map[string]any{"enabled": true, "max_rounds": 3, "block_at": "P1", "auto_start": true, "docs": false, "guidance": []string{}, "profile": "", "greenhouse_timeout": "90m"},
		"ci_loop":         map[string]any{"max_fix_rounds": 3, "rerun_cancelled": 1, "flake_window": "168h"},
		"full_pipeline":   map[string]any{"run_workflows": false},
		"pipeline":        map[string]any{"candidate_files": []string{}},
		"lead":            map[string]any{"kind": "", "profiles": map[string]any{}},
		"lowkey":          map[string]any{"lead": false},
		"notify":          map[string]any{"command": ""},
		"knowledge":       map[string]any{"enabled": true, "budget_bytes": DefaultKnowledgeBudgetBytes},
		"defaults": map[string]any{
			"max_workers": 4, "dispatch_inheritance": "kind", "stall_after": "20m", "idle_after": "3m", "auto_teardown": "finished", "recovery_attempts": 3, "recovery_backoff": "5s", "delivery": "pr",
			"merge_method": "squash", "require_current_target": false, "pr_poll": "2m",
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
	if c.ReviewProvider == "" {
		c.ReviewProvider = "builtin"
	}
	if c.Defaults.Delivery == "" {
		c.Defaults.Delivery = c.Defaults.MergeMode
	}
	if c.Defaults.Delivery == "" {
		c.Defaults.Delivery = "pr"
	}
	c.Defaults.MergeMode = c.Defaults.Delivery
	if c.Defaults.Review == "" {
		if c.Defaults.Delivery == "greenhouse" {
			c.Defaults.Review = "full-pipeline"
		} else {
			c.Defaults.Review = "none"
		}
	}
	if c.Defaults.Delivery == "greenhouse" {
		c.ReviewProvider = "greenhouse"
	} else {
		c.ReviewProvider = "builtin"
	}
	for name, repository := range c.Repositories {
		if repository.Delivery == "" {
			repository.Delivery = repository.MergeMode
		}
		repository.MergeMode = repository.Delivery
		c.Repositories[name] = repository
	}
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

func validCandidatePath(path string) bool {
	return path != "" && filepath.IsLocal(path) && filepath.Clean(path) == path && path != "." && !strings.ContainsAny(path, `\\*?[]`)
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
	if !oneOf(c.Defaults.AutoTeardown, "finished", "merged", "never") {
		add("defaults.auto_teardown", "must be one of finished, merged, never")
	}
	if err := ValidateMergeMode(c.Defaults.Delivery); err != nil {
		addErr("defaults.delivery", err)
	}
	for _, name := range sortedMapKeys(c.Repositories) {
		repo := c.Repositories[name]
		for _, path := range repo.CandidateFiles {
			if !validCandidatePath(path) {
				add("repositories."+name+".candidate_files", "entries must be plain repository-relative paths without glob characters")
				break
			}
		}
		if repo.Review != "" {
			if err := ValidateReview(repo.Review); err != nil {
				addErr("repositories."+name+".review", err)
			}
		}
		if repo.Delivery != "" && !oneOf(repo.Delivery, "greenhouse", "pr", "local") {
			add("repositories."+name+".delivery", "must be greenhouse, pr or local")
		}
		if !oneOf(repo.Forge, "", "auto", "github", "gitlab") {
			add("repositories."+name+".forge", "must be auto, github or gitlab")
		}
	}
	for _, path := range c.Pipeline.CandidateFiles {
		if !validCandidatePath(path) {
			add("pipeline.candidate_files", "entries must be plain repository-relative paths without glob characters")
			break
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
			add("dispatch.default.use", "references unknown Profile "+c.DispatchDefault.Use)
		}
	}
	if timeout, err := time.ParseDuration(c.ReviewLoop.GreenhouseTimeout); err != nil || timeout <= 0 {
		add("review_loop.greenhouse_timeout", "must be a positive duration")
	}
	if c.ReviewLoop.Profile != "" {
		if _, ok := c.Profiles[c.ReviewLoop.Profile]; !ok {
			add("review_loop.profile", "references unknown Profile "+c.ReviewLoop.Profile)
		}
	}
	for i, rule := range c.Dispatch {
		if rule.Type != "" && !oneOf(rule.Type, "change", "research", "review") {
			add(fmt.Sprintf("dispatch[%d].type", i), "must be change, research or review")
		}
		names := rule.ProfileNames()
		if len(names) == 0 {
			add(fmt.Sprintf("dispatch[%d].use", i), "must name a Profile or a nonempty list of Profiles")
		}
		for _, name := range names {
			if _, ok := c.Profiles[name]; !ok {
				add(fmt.Sprintf("dispatch[%d].use", i), "references unknown Profile "+name)
			}
		}
	}
	for _, name := range sortedMapKeys(c.Profiles) {
		profile := c.Profiles[name]
		if profile.Kind == "" {
			add("profiles."+name+".kind", "must name a Worker kind")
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
