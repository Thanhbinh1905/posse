package config

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
)

type ValueType string

const (
	TypeString      ValueType = "string"
	TypeInteger     ValueType = "integer"
	TypeNumber      ValueType = "number"
	TypeBoolean     ValueType = "boolean"
	TypeDuration    ValueType = "duration"
	TypeStringArray ValueType = "array of strings"
	TypeTableArray  ValueType = "array of tables"
)

type KeySpec struct {
	Key      string
	legacy   string
	Type     ValueType
	Allowed  []string
	Default  any
	Meaning  string
	UserOnly bool
}

var keySpecs = []KeySpec{
	{Key: "identity.name", legacy: "identity.lead.name", Type: TypeString, Default: "Lead", Meaning: "Display name and Lead voice toward the User."},
	{Key: "identity.persona", legacy: "identity.lead.persona", Type: TypeString, Default: "", Meaning: "Lead persona used only when speaking to the User."},
	{Key: "identity.language", legacy: "identity.lead.language", Type: TypeString, Default: "en", Meaning: "Language for Lead messages to the User. Briefs, send instructions, reviews, Reports, commit messages and other artifacts stay in English."},
	{Key: "identity.address_user", legacy: "identity.lead.address_user", Type: TypeString, Default: "", Meaning: "How the Lead addresses the User."},
	{Key: "lead.harness", legacy: "lead.kind", Type: TypeString, Default: "", Meaning: "Default agent kind used by posse up."},
	{Key: "notify.command", Type: TypeString, Default: "", Meaning: "Command that receives JSON User-actionable Notices on stdin; command failures and timeouts are logged without delaying Notice delivery.", UserOnly: true},
	{Key: "knowledge.enabled", Type: TypeBoolean, Default: true, Meaning: "Load curated User and Project knowledge into Lead instructions and new Worker launches, and allow knowledge writes. Knowledge is reference context, not authority (ADR 0032).", UserOnly: true},
	{Key: "skills.lead", Type: TypeStringArray, Default: []string{}, Meaning: "Workflow skills the Lead loads on top of the platform skills: bundled skill names or absolute or ~/ paths to directories holding SKILL.md. A Project list replaces the User list."},
	{Key: "skills.change", Type: TypeStringArray, Default: []string{}, Meaning: "Workflow skills Change Task Workers load on top of the platform skills, frozen at admission; entries as in skills.lead."},
	{Key: "skills.review", Type: TypeStringArray, Default: []string{}, Meaning: "Workflow skills Review Task Workers load on top of the platform skills, frozen at admission; entries as in skills.lead."},
	{Key: "skills.research", Type: TypeStringArray, Default: []string{}, Meaning: "Workflow skills Research Workers load on top of the platform skills, frozen at admission; entries as in skills.lead."},
	{Key: "max_workers", legacy: "defaults.max_workers", Type: TypeInteger, Default: 4, Meaning: "Maximum concurrent Workers for a Project."},
	{Key: "stall_after", legacy: "defaults.stall_after", Type: TypeDuration, Default: "20m", Meaning: "Time within a turn without a harness event or worktree change before a Worker is stalled."},
	{Key: "idle_after", legacy: "defaults.idle_after", Type: TypeDuration, Default: "3m", Meaning: "Time after a Worker's turn ends without a Signal before a Notice is raised."},
	{Key: "delivery", legacy: "defaults.delivery", Type: TypeString, Allowed: []string{"greenhouse", "pr", "local"}, Default: "greenhouse", Meaning: "How Change Task changes are Delivered: greenhouse (a Greenhouse run reviews and repairs the branch and opens a green PR; needs Greenhouse installed), pr (the Worker opens the PR and forge CI gates it) or local (Merge into the local target)."},
	{Key: "target_branch", legacy: "defaults.target_branch", Type: TypeString, Default: "", Meaning: "Default PR/MR target branch for Change Tasks; empty uses each repository's default branch."},
	{Key: "merge_method", legacy: "defaults.merge_method", Type: TypeString, Allowed: []string{"squash", "merge", "rebase"}, Default: "squash", Meaning: "Merge method used for pull requests."},
	{Key: "delete_branch_on_merge", legacy: "defaults.delete_branch_on_merge", Type: TypeBoolean, Default: true, Meaning: "Delete a merged Task branch locally and, for PR/MR delivery, on origin at the exact merged head; false keeps both. Frozen at admission."},
	{Key: "sandbox.setup", legacy: "pool.setup", Type: TypeStringArray, Default: []string{}, Meaning: "Commands run in a Sandbox after it is acquired.", UserOnly: true},
	{Key: "retention", legacy: "retention.task_artifacts", Type: TypeDuration, Default: "2160h", Meaning: "How long Teardown keeps Reports, saved Task attachments and approved discard-tip bundles; the Project Watch reclaims expired artifacts hourly, and `posse pool prune --yes` applies cleanup immediately."},
	{Key: "harness.<kind>.args", legacy: "kinds.<kind>.lead_args", Type: TypeStringArray, Default: map[string][]string{"codex": {"--sandbox", "danger-full-access"}}, Meaning: "Arguments every Lead of this kind gets so it can run posse commands; codex's default sandbox cannot write the posse home. Approvals are unchanged.", UserOnly: true},
	{Key: "profiles.<name>.harness", legacy: "profiles.<name>.kind", Type: TypeString, Meaning: "Agent kind used by this Profile.", UserOnly: true},
	{Key: "profiles.<name>.model", Type: TypeString, Default: "", Meaning: "Model argument value supplied through the kind template."},
	{Key: "profiles.<name>.effort", Type: TypeString, Default: "", Meaning: "Reasoning effort supplied through the kind template."},
	{Key: "profiles.<name>.args", Type: TypeStringArray, Default: []string{}, Meaning: "Additional arguments passed to this Profile's agent.", UserOnly: true},
	{Key: "profiles.<name>.fallback", Type: TypeString, Default: "", Meaning: "Profile that relaunches a Worker in the same Sandbox when this Profile's quota or usage limit runs out; chains may not loop."},
	{Key: "dispatch_rules", legacy: "dispatch", Type: TypeTableArray, Default: []any{}, Meaning: "Dispatch rules with type, when prose, and use naming one Profile or a nonempty list of alternatives for one Worker."},
	{Key: "dispatch.default", legacy: "dispatch.default.use", Type: TypeString, Default: "", Meaning: "Fallback Profile used when no dispatch rule matches."},
	{Key: "autonomy.merge", Type: TypeString, Allowed: []string{"ask", "auto"}, Default: "ask", Meaning: "Whether the Lead may Merge changes without asking the User.", UserOnly: true},
}

var namePart = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func numericValue(value any) (float64, bool) {
	switch number := value.(type) {
	case float64:
		return number, true
	case int64:
		return float64(number), true
	case int:
		return float64(number), true
	default:
		return 0, false
	}
}

func Schema() []KeySpec {
	result := append([]KeySpec(nil), keySpecs...)
	for i, spec := range result {
		result[i].Allowed = append([]string(nil), spec.Allowed...)
	}
	return result
}

func Lookup(key string) (KeySpec, bool) {
	for _, spec := range keySpecs {
		if schemaKeyMatches(spec.Key, key) {
			return spec, true
		}
	}
	return KeySpec{}, false
}

func IsUserOnly(key string) bool {
	spec, found := Lookup(key)
	return found && spec.UserOnly
}

func ValidateSetting(key string, value any, projectFile bool) error {
	spec, found := Lookup(key)
	if !found {
		return fmt.Errorf("%s: %s", key, unknownKeyReason(key))
	}
	if strings.HasPrefix(key, "autonomy.") && !projectFile {
		return fmt.Errorf("autonomy is valid only in a Project config")
	}
	valid := false
	switch spec.Type {
	case TypeString, TypeDuration:
		_, valid = value.(string)
	case TypeInteger:
		switch value.(type) {
		case int64, int, int32:
			valid = true
		}
	case TypeNumber:
		_, valid = numericValue(value)
	case TypeBoolean:
		_, valid = value.(bool)
	case TypeStringArray:
		valid = stringArray(value)
	case TypeTableArray:
		if key == "dispatch_rules" {
			valid = dispatchRules(value)
		}
	}
	if !valid {
		return fmt.Errorf("%s must be %s", key, spec.Type)
	}
	if number, ok := numericValue(value); ok && (math.IsNaN(number) || math.IsInf(number, 0) || number < 0) {
		return fmt.Errorf("%s must be a non-negative finite number", key)
	}
	if text, ok := value.(string); ok {
		if key == "delivery" {
			if err := ValidateDelivery(text); err != nil {
				return err
			}
		}
		if len(spec.Allowed) > 0 && !oneOf(text, spec.Allowed...) {
			return fmt.Errorf("%s must be one of %s", key, strings.Join(spec.Allowed, ", "))
		}
		if spec.Type == TypeDuration {
			parsed, err := time.ParseDuration(text)
			if err != nil || parsed <= 0 {
				return fmt.Errorf("%s must be a positive duration", key)
			}
		}
	}
	if key == "max_workers" {
		if number, ok := integerValue(value); ok && number < 1 {
			return fmt.Errorf("%s must be positive", key)
		}
	}
	if strings.HasPrefix(key, "profiles.") && strings.HasSuffix(key, ".harness") {
		if text, ok := value.(string); ok && text == "" {
			return fmt.Errorf("%s must name an agent kind", key)
		}
	}
	return nil
}

// settingIssue keeps a MigrationError as the cause so callers can report the
// replacement the User must choose.
func settingIssue(file, key string, err error) *InvalidError {
	var migration *MigrationError
	if errors.As(err, &migration) {
		return &InvalidError{File: file, Key: key, Cause: err}
	}
	return &InvalidError{File: file, Key: key, Reason: strings.TrimPrefix(err.Error(), key+" ")}
}

func sortedMapKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func schemaKeyMatches(pattern, key string) bool {
	patternParts, keyParts := strings.Split(pattern, "."), strings.Split(key, ".")
	if len(patternParts) != len(keyParts) {
		return false
	}
	for i, part := range patternParts {
		if strings.HasPrefix(part, "<") && strings.HasSuffix(part, ">") {
			if !namePart.MatchString(keyParts[i]) {
				return false
			}
			continue
		}
		if part != keyParts[i] {
			return false
		}
	}
	return true
}

func stringArray(value any) bool {
	switch list := value.(type) {
	case []string:
		return true
	case []any:
		for _, item := range list {
			if _, ok := item.(string); !ok {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func dispatchRules(value any) bool {
	entries, ok := tableEntries(value)
	if !ok {
		return false
	}
	for _, entry := range entries {
		for key, field := range entry {
			if key == "use" {
				if len((Rule{Use: field}).ProfileNames()) == 0 {
					return false
				}
			} else if _, isString := field.(string); !isString || key != "type" && key != "when" {
				return false
			}
		}
	}
	return true
}

func integerValue(value any) (int64, bool) {
	switch number := value.(type) {
	case int:
		return int64(number), true
	case int32:
		return int64(number), true
	case int64:
		return number, true
	default:
		return 0, false
	}
}
