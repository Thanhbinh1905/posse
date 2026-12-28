package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) configSchema(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("config schema", args, map[string]flagSpec{"all": {boolean: true}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 0 {
		return axi.Usage("config schema takes no positional arguments")
	}
	schema := config.Schema()
	rows := make([]map[string]any, 0, len(schema))
	for _, spec := range schema {
		rows = append(rows, map[string]any{
			"key": spec.Key, "type": string(spec.Type), "allowed_values": spec.Allowed,
			"default": spec.Default, "meaning": spec.Meaning, "user_only": spec.UserOnly,
		})
	}
	help := []any{"Run `posse config show --effective` to inspect effective values", "Run `posse config set <key> <value>` to update a key"}
	return ctx.Print(axi.Object{{Key: "keys", Value: rows}, {Key: "help", Value: help}})
}

func (s *Service) configShow(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("config show", args, map[string]flagSpec{"project": {}, "effective": {boolean: true}, "all": {boolean: true}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 0 {
		return axi.Usage("config show takes no positional arguments")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	projectName := parsed.Flags["project"]
	if projectName != "" {
		if _, err := s.projectByName(ctx.Context, db, projectName); err != nil {
			return err
		}
	}
	cfg, err := config.Load(home, projectName)
	if err != nil {
		return configError(err)
	}
	warnConfig(ctx, cfg)
	keys := []string{}
	for _, spec := range config.Schema() {
		keys = append(keys, spec.Key)
	}
	values, sources, err := cfg.Settings(parsed.Bool("effective"))
	if err != nil {
		return configError(err)
	}
	result := axi.Object{{Key: "scope", Value: configScope(projectName)}, {Key: "keys", Value: keys}}
	if parsed.Bool("effective") {
		result = append(result, axi.Field{Key: "effective", Value: values}, axi.Field{Key: "sources", Value: sources}, axi.Field{Key: "dispatch_rules", Value: effectiveDispatchRules(cfg)}, axi.Field{Key: "dispatch_precedence", Value: stringsToAny(dispatch.Precedence)})
	} else {
		result = append(result, axi.Field{Key: "file", Value: config.ConfigPath(home, projectName)}, axi.Field{Key: "values", Value: values})
	}
	return ctx.Print(append(result, axi.Field{Key: "help", Value: []any{"Run `posse config schema` to inspect key types and defaults"}}))
}

func (s *Service) configSet(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("config set", args, map[string]flagSpec{"project": {}, "user-approved": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 2 {
		return axi.Usage("config set requires <key> <value>")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	projectName := parsed.Flags["project"]
	var project store.Project
	if projectName != "" {
		if project, err = s.projectByName(ctx.Context, db, projectName); err != nil {
			return err
		}
	}
	key := parsed.Positionals[0]
	if _, field, isMember := repositorySetting(key); strings.Trim(parsed.Positionals[1], `"'`) == "greenhouse" && (key == "delivery" || isMember && field == "delivery") {
		if err := requireGreenhouseInstalled(home); err != nil {
			return err
		}
	}
	approvalProjectID, err := s.configApprovalProject(ctx.Context, db, key, projectName, parsed.Flags["user-approved"])
	if err != nil {
		return err
	}
	value, updated, err := config.SetFileContents(config.ConfigPath(home, projectName), key, parsed.Positionals[1], projectName != "")
	if err != nil {
		return configError(err)
	}
	if err := s.writeConfig(ctx.Context, db, home, projectName, updated, func() error {
		if projectName != "" {
			if err := requireRepositorySetting(ctx.Context, db, home, project, key, value); err != nil {
				return err
			}
		}
		if approvalProjectID != 0 {
			return db.RecordConfigApproval(ctx.Context, approvalProjectID, key, "set", parsed.Positionals[1], parsed.Flags["user-approved"])
		}
		return nil
	}); err != nil {
		return err
	}
	return printConfigChange(ctx, db, home, projectName, axi.Object{{Key: "scope", Value: configScope(projectName)}, {Key: "setting", Value: key}, {Key: "value", Value: value}})
}

func (s *Service) configUnset(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("config unset", args, map[string]flagSpec{"project": {}, "user-approved": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 1 {
		return axi.Usage("config unset requires <key>")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	projectName := parsed.Flags["project"]
	if projectName != "" {
		if _, err := s.projectByName(ctx.Context, db, projectName); err != nil {
			return err
		}
	}
	key := parsed.Positionals[0]
	approvalProjectID, err := s.configApprovalProject(ctx.Context, db, key, projectName, parsed.Flags["user-approved"])
	if err != nil {
		return err
	}
	updated, err := config.UnsetFile(config.ConfigPath(home, projectName), key, projectName != "")
	if err != nil {
		return configError(err)
	}
	if err := s.writeConfig(ctx.Context, db, home, projectName, updated, func() error {
		if approvalProjectID != 0 {
			return db.RecordConfigApproval(ctx.Context, approvalProjectID, key, "unset", "", parsed.Flags["user-approved"])
		}
		return nil
	}); err != nil {
		return err
	}
	return printConfigChange(ctx, db, home, projectName, axi.Object{{Key: "scope", Value: configScope(projectName)}, {Key: "unset", Value: key}})
}

func printConfigChange(ctx *axi.Context, db *store.DB, home, scope string, result axi.Object) error {
	projects, _ := db.Projects(ctx.Context)
	var warnings []string
	for _, project := range projects {
		cfg, _ := config.LoadReadOnly(home, project.Name)
		targets, _ := projectTargets(ctx.Context, db, project)
		for _, target := range targets {
			if project.Kind != store.ProjectKindWorkspace || scope != "" && scope != project.Name || memberMergeMode(cfg, target.Name, originHost(ctx.Context, target.Root)) != "greenhouse" || originHost(ctx.Context, target.Root) == "" {
				continue
			}
			if refusal, ok := errors.AsType[*cli.Error](requireGreenhouseMember(ctx.Context, cfg, target)); ok {
				warnings = append(warnings, refusal.Message+". "+refusal.Help[0])
			}
		}
	}
	if warnings != nil {
		result = append(result, axi.Field{Key: "warnings", Value: warnings})
	}
	return ctx.Print(append(result, axi.Field{Key: "help", Value: []any{"Run `posse config show --effective` to inspect merged settings"}}))
}

func (s *Service) configApprovalProject(ctx context.Context, db *store.DB, key, projectName, quote string) (int64, error) {
	if !config.IsUserOnly(key) {
		return 0, s.refuseReadOnlyAgent(ctx, db)
	}
	return s.requireUserApproval(ctx, db, key, projectName, quote)
}

// requireUserApproval lets the User through and a Lead with the User's quote,
// returning the Project the approval is recorded under.
func (s *Service) requireUserApproval(ctx context.Context, db *store.DB, key, projectName, quote string) (int64, error) {
	actor := s.configCaller(ctx, db)
	role := actor.role
	if role == "user" {
		return 0, nil
	}
	if role != "lead" || strings.TrimSpace(quote) == "" {
		return 0, cli.Fail("user_only", key+" requires the User's approval", "Pass `--user-approved \"<User's words>\"` from the Lead pane or run this command from the User's shell")
	}
	if projectName != "" {
		project, err := s.projectByName(ctx, db, projectName)
		if err != nil {
			return 0, err
		}
		return project.ID, nil
	}
	return actor.projectID, nil
}

func (s *Service) writeConfig(ctx context.Context, db *store.DB, home, projectName string, updated []byte, record func() error) error {
	path := config.ConfigPath(home, projectName)
	original, mode, existed, err := configSnapshot(path)
	if err != nil {
		return err
	}
	if updated != nil {
		if err := validateConfigContents(ctx, db, home, projectName, updated); err != nil {
			return configError(err)
		}
		if err := atomicfile.Write(path, updated, mode); err != nil {
			return err
		}
	}
	if err := record(); err != nil {
		if rollbackErr := restoreConfigFile(path, original, existed, mode); rollbackErr != nil {
			err = errors.Join(err, fmt.Errorf("restore previous config: %w", rollbackErr))
		}
		return err
	}
	return s.regenerateProjects(ctx, db)
}

func validateConfigContents(ctx context.Context, db *store.DB, home, projectName string, updated []byte) error {
	scopes := []string{projectName}
	if projectName == "" {
		projects, err := db.Projects(ctx)
		if err != nil {
			return err
		}
		for _, project := range projects {
			scopes = append(scopes, project.Name)
		}
	}
	stagingHome, err := os.MkdirTemp("", "posse-config-validate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingHome)
	stage := func(scope string, contents []byte) error {
		target := config.ConfigPath(stagingHome, scope)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		return os.WriteFile(target, contents, 0o600)
	}
	for _, scope := range append([]string{""}, scopes...) {
		contents, err := os.ReadFile(config.ConfigPath(home, scope))
		if err == nil {
			err = stage(scope, contents)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	previous := map[string]bool{}
	for _, scope := range scopes {
		for _, issue := range config.ValidationIssues(stagingHome, scope) {
			previous[scope+issue.Error()] = true
		}
	}
	if err := stage(projectName, updated); err != nil {
		return err
	}
	var own error
	var ownKeys, broken []string
	for _, scope := range scopes {
		values, _, _ := config.ReadFile(config.ConfigPath(stagingHome, scope))
		for _, issue := range config.ValidationIssues(stagingHome, scope) {
			if previous[scope+issue.Error()] {
				continue
			}
			invalid, ok := errors.AsType[*config.InvalidError](issue)
			if !ok {
				return issue
			}
			key := strings.TrimPrefix(invalid.Error(), invalid.File+": ")
			path := strings.FieldsFunc(key, func(r rune) bool { return strings.ContainsRune(".[:", r) })
			entries, nested := values[path[0]].(map[string]any)
			if scope == projectName {
				ownKeys = append(ownKeys, key)
				if own == nil {
					invalid.File = home + strings.TrimPrefix(invalid.File, stagingHome)
					own = invalid
				}
			} else if !slices.Contains(ownKeys, key) || values[path[0]] != nil && (!nested || entries[path[1]] != nil) && invalid.File != config.ConfigPath(stagingHome, "") {
				broken = append(broken, "Project "+scope+": "+key)
			}
		}
	}
	if broken != nil {
		return cli.Fail("config_invalid", "not saved: "+strings.Join(append(ownKeys, broken...), "; "), "Change those keys first (add `--project <name>` for a Project), then repeat this command")
	}
	return own
}

func (s *Service) configCallerRole(ctx context.Context, db *store.DB) string {
	return s.configCaller(ctx, db).role
}

func configSnapshot(path string) ([]byte, os.FileMode, bool, error) {
	original, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0o600, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, 0, false, err
	}
	return original, info.Mode().Perm(), true, nil
}

func restoreConfigFile(path string, original []byte, existed bool, mode os.FileMode) error {
	if existed {
		return atomicfile.Write(path, original, mode)
	}
	err := os.Remove(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func configScope(project string) string {
	if project == "" {
		return "global"
	}
	return "project:" + strings.TrimSpace(project)
}

func effectiveDispatchRules(cfg config.Config) []any {
	rows := []any{}
	for _, rule := range cfg.Dispatch {
		rows = append(rows, axi.Object{
			{Key: "use", Value: strings.Join(rule.ProfileNames(), ", ")},
			{Key: "type", Value: defaultValue(rule.Type, "any")},
			{Key: "when", Value: rule.When},
			{Key: "source", Value: rule.Source},
			{Key: "precedence", Value: dispatch.RulePrecedence(rule)},
		})
	}
	if cfg.DispatchDefault.Use != "" {
		rows = append(rows, axi.Object{
			{Key: "use", Value: cfg.DispatchDefault.Use},
			{Key: "type", Value: "dispatch.default"},
			{Key: "when", Value: ""},
			{Key: "source", Value: cfg.DispatchDefault.Source},
			{Key: "precedence", Value: "default when no unconditional rule applies"},
		})
	}
	return rows
}
