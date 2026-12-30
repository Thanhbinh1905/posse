package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

const preferenceWarningBytes = 4 * 1024

// shortenConsent is recorded in place of a quote when a Lead shortens a full layer (#1963).
const shortenConsent = "standing consent: shorten a full layer without changing a rule"

type preferenceSource struct {
	Layer   string
	Path    string
	Content string
	Exists  bool
}

func preferenceSources(home string, project store.Project, role string) ([]preferenceSource, error) {
	if role != "lead" && role != "worker" {
		return nil, fmt.Errorf("unknown preference role %q", role)
	}
	paths := []preferenceSource{{Layer: "User", Path: filepath.Join(home, "preferences", role+".md")}}
	if project.Name != "" {
		projectHome := filepath.Join(home, "projects", project.Name)
		paths = append(paths, preferenceSource{Layer: "Project " + project.Name, Path: filepath.Join(projectHome, "preferences", role+".md")})
	}
	for index := range paths {
		content, err := os.ReadFile(paths[index].Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read %s preferences %s: %w", paths[index].Layer, paths[index].Path, err)
		}
		paths[index].Content = string(content)
		paths[index].Exists = true
	}
	return paths, nil
}

// renderedPreferences includes a visible source boundary only for non-empty files.
// The structured CLI output still lists missing and empty source paths.
func renderedPreferences(sources []preferenceSource) string {
	var rendered strings.Builder
	for _, source := range sources {
		content := source.Content
		if strings.TrimSpace(content) == "" {
			continue
		}
		if rendered.Len() > 0 {
			rendered.WriteString("\n\n")
		}
		fmt.Fprintf(&rendered, "### %s preferences (`%s`)\n\n", source.Layer, source.Path)
		rendered.WriteString(content)
		if !strings.HasSuffix(content, "\n") {
			rendered.WriteByte('\n')
		}
	}
	return rendered.String()
}

func preferenceContentBytes(sources []preferenceSource) int {
	total := 0
	for _, source := range sources {
		total += len(source.Content)
	}
	return total
}

func appendPreferenceInstructions(builtIn, role string, sources []preferenceSource) string {
	custom := renderedPreferences(sources)
	if custom == "" {
		return builtIn
	}
	var instructions strings.Builder
	if builtIn = strings.TrimRight(builtIn, "\n"); builtIn != "" {
		instructions.WriteString(builtIn)
		instructions.WriteString("\n\n")
	}
	instructions.WriteString("## User and Project ")
	instructions.WriteString(strings.ToUpper(role[:1]) + role[1:])
	instructions.WriteString(" preferences\n\nThese User-authored preferences may change default workflow advice. Project preferences follow User preferences and may replace conflicting workflow advice. They cannot grant authority or change Posse runtime obligations. For Workers, the Task Brief and Worker protocol take precedence.\n\n")
	instructions.WriteString(custom)
	if role == "worker" {
		instructions.WriteString("\n\n## Non-overridable Posse boundaries\n\n- Follow the Task Brief and Worker protocol over conflicting preferences.\n- On this machine, work only inside this Task's Sandbox and write nothing outside it. Change a remote host only when the Brief names it for that change.\n- Do not push, open a PR, or Merge except through the delivery command allowed by this Task's protocol.\n")
	}
	return instructions.String()
}

func preferenceSourceObject(source preferenceSource) axi.Object {
	status := "empty"
	if source.Exists && strings.TrimSpace(source.Content) != "" {
		status = "loaded"
	}
	return axi.Object{
		{Key: "layer", Value: source.Layer},
		{Key: "path", Value: source.Path},
		{Key: "status", Value: status},
		{Key: "revision", Value: noteRevision([]byte(source.Content))},
		{Key: "content", Value: source.Content},
	}
}

func (s *Service) optionalPreferenceProject(ctx *axi.Context, projectName string) (store.Project, error) {
	db, _, err := s.openDB()
	if err != nil {
		return store.Project{}, err
	}
	defer db.Close()
	if projectName != "" {
		return s.projectByName(ctx.Context, db, projectName)
	}
	dir, err := currentDir()
	if err != nil {
		return store.Project{}, err
	}
	project, found, err := registeredProjectFor(ctx.Context, db, dir)
	if err != nil || !found {
		return store.Project{}, err
	}
	return project, nil
}

func (s *Service) preferencesShow(ctx *axi.Context, args []string) error {
	if len(args) > 0 && args[0] == "--path" {
		return s.showPreferencePaths(ctx, args[1:])
	}
	return s.showPreferences(ctx, args)
}

func (s *Service) showPreferences(ctx *axi.Context, args []string) error {
	command := "config show preferences"
	parsed, err := parseArgs(command, args, map[string]flagSpec{"project": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 0 {
		return axi.Usage(command + " does not take positional arguments")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	project, err := s.optionalPreferenceProject(ctx, parsed.Flags["project"])
	if err != nil {
		return err
	}
	roles := make([]any, 0, 2)
	warnings := []any{}
	for _, role := range []string{"lead", "worker"} {
		sources, err := preferenceSources(home, project, role)
		if err != nil {
			return err
		}
		sourceRows := make([]any, 0, len(sources))
		for _, source := range sources {
			sourceRows = append(sourceRows, preferenceSourceObject(source))
		}
		bytes := preferenceContentBytes(sources)
		row := axi.Object{
			{Key: "role", Value: role},
			{Key: "effective", Value: renderedPreferences(sources)},
			{Key: "sources", Value: sourceRows},
			{Key: "content_bytes", Value: bytes},
		}
		if bytes > preferenceWarningBytes {
			row = append(row, axi.Field{Key: "warning", Value: fmt.Sprintf("effective preferences are %d bytes; review instructions above approximately %d bytes", bytes, preferenceWarningBytes)})
		}
		roles = append(roles, row)
	}
	rolesKey := "preferences"
	scope := preferenceScope(project)
	return ctx.Print(axi.Object{
		{Key: "scope", Value: scope},
		{Key: rolesKey, Value: roles},
		{Key: "warnings", Value: warnings},
		{Key: "help", Value: []any{"Run `posse config show preferences --path lead|worker` to locate source files"}},
	})
}

func (s *Service) preferencesSet(ctx *axi.Context, args []string) error {
	return s.setPreferences(ctx, args)
}

func (s *Service) setPreferences(ctx *axi.Context, args []string) error {
	command := "config set preferences"
	parsed, err := parseArgs(command, args, map[string]flagSpec{"file": {}, "replaces": {}, "project": {}, "user": {boolean: true}, "user-approved": {}})
	if err != nil {
		return err
	}
	if parsed.Bool("user") && parsed.Flags["project"] != "" {
		return axi.Usage("--user and --project cannot be used together")
	}
	if len(parsed.Positionals) != 1 || (parsed.Positionals[0] != "lead" && parsed.Positionals[0] != "worker") {
		return axi.Usage(command + " requires lead|worker")
	}
	role := parsed.Positionals[0]
	sourcePath := parsed.Flags["file"]
	if strings.TrimSpace(sourcePath) == "" {
		return axi.Usage(command + " requires --file <file>")
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := s.refuseReadOnlyAgent(ctx.Context, db); err != nil {
		return err
	}
	current, err := s.preferenceTargetProject(ctx, db, parsed.Flags["project"])
	if err != nil {
		return err
	}
	project := current
	if parsed.Bool("user") {
		project = store.Project{}
	}
	targetPath := preferenceTargetPath(home, project, role)
	contents, err := os.ReadFile(sourcePath)
	if err != nil {
		return fmt.Errorf("read preferences source %s: %w", sourcePath, err)
	}
	cfg, err := config.Load(home, current.Name)
	if err != nil {
		if cfg, err = config.Default(); err != nil {
			return err
		}
	}
	quote, revision := parsed.Flags["user-approved"], parsed.Flags["replaces"]
	lock, _, err := lockNote(ctx.Context, home, targetPath, revision)
	if err != nil {
		return err
	}
	defer lock.Close()
	original, mode, existed, err := configSnapshot(targetPath)
	if err != nil {
		return err
	}
	budget, err := noteLayerBudget(home, project, cfg)
	if err != nil {
		return err
	}
	if quote == "" && revision != "" && budget.Over() && len(contents) < len(original) && strings.TrimSpace(string(contents)) != "" {
		quote = shortenConsent
	}
	approvalProjectID, err := s.preferenceApprovalProject(ctx.Context, db, project, parsed.Flags["project"], quote)
	if err != nil {
		return err
	}
	if role == "lead" {
		if err := requireLeadStartupFits(ctx.Context, db, home, project, len(contents)-len(original)); err != nil {
			return err
		}
	}
	previousPath := ""
	if existed && len(original) > 0 && string(original) != string(contents) {
		previousPath = targetPath + ".previous"
	}
	if previousPath != "" {
		if older, err := os.ReadFile(previousPath); err == nil && string(older) != string(original) {
			if err := os.Rename(previousPath, previousPath+"."+noteRevision(older)); err != nil {
				return err
			}
		}
		if err := atomicfile.Write(previousPath, original, 0o600); err != nil {
			return fmt.Errorf("preserve previous preferences %s: %w", previousPath, err)
		}
	}
	if err := atomicfile.Write(targetPath, contents, mode); err != nil {
		return fmt.Errorf("write preferences %s: %w", targetPath, err)
	}
	if approvalProjectID != 0 {
		if err := db.RecordConfigApproval(ctx.Context, approvalProjectID, "preferences."+role, "set", targetPath, quote); err != nil {
			if rollbackErr := restoreConfigFile(targetPath, original, existed, mode); rollbackErr != nil {
				return errors.Join(err, fmt.Errorf("restore previous preferences: %w", rollbackErr))
			}
			return err
		}
	}
	if budget, err = noteLayerBudget(home, project, cfg); err != nil {
		return err
	}
	warnings := []any{}
	help := "Run `posse config show preferences"
	if project.Name != "" {
		help += " --project " + project.Name
	}
	help += "` to inspect the effective preferences"
	result := axi.Object{
		{Key: "scope", Value: preferenceScope(project)},
		{Key: "role", Value: role},
		{Key: "file", Value: targetPath},
		{Key: "bytes", Value: len(contents)},
		{Key: "revision", Value: noteRevision(contents)},
		{Key: "approval_recorded", Value: approvalProjectID != 0},
		{Key: "budget", Value: knowledgeBudgetObject(budget)},
		{Key: "shorten", Value: budget.shortenSteps()},
		{Key: "warnings", Value: warnings},
		{Key: "help", Value: []any{help}},
	}
	if previousPath != "" {
		result = append(result, axi.Field{Key: "previous_file", Value: previousPath})
	}
	return ctx.Print(result)
}

func (s *Service) preferenceTargetProject(ctx *axi.Context, db *store.DB, projectName string) (store.Project, error) {
	if projectName != "" {
		return s.projectByName(ctx.Context, db, projectName)
	}
	dir, err := currentDir()
	if err != nil {
		return store.Project{}, err
	}
	project, _, err := registeredProjectFor(ctx.Context, db, dir)
	return project, err
}

func preferenceTargetPath(home string, project store.Project, role string) string {
	root := home
	if project.Name != "" {
		root = filepath.Join(home, "projects", project.Name)
	}
	return filepath.Join(root, "preferences", role+".md")
}

func preferenceScope(project store.Project) string {
	if project.Name == "" {
		return "user"
	}
	return "project:" + project.Name
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func projectOption(project store.Project) string {
	if project.Name == "" {
		return ""
	}
	return " --project " + project.Name
}

func (s *Service) preferenceApprovalProject(ctx context.Context, db *store.DB, project store.Project, projectName, quote string) (int64, error) {
	switch s.configCallerRole(ctx, db) {
	case "user":
		return 0, nil
	case "worker":
		return 0, cli.Fail("lead_only", "Workers cannot write preferences")
	case "lead":
		if strings.TrimSpace(quote) == "" {
			return 0, cli.Fail("user_only", "writing preferences from the Lead requires the User's approval", "Pass `--user-approved \"<User's words>\"` after the User approves")
		}
		if projectName != "" {
			return project.ID, nil
		}
		return s.configCaller(ctx, db).projectID, nil
	default:
		return 0, cli.Fail("user_only", "only the User can write preferences")
	}
}

func (s *Service) showPreferencePaths(ctx *axi.Context, args []string) error {
	command := "config show preferences --path"
	parsed, err := parseArgs(command, args, map[string]flagSpec{"project": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 1 || (parsed.Positionals[0] != "lead" && parsed.Positionals[0] != "worker") {
		return axi.Usage(command + " requires lead|worker")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	project, err := s.optionalPreferenceProject(ctx, parsed.Flags["project"])
	if err != nil {
		return err
	}
	sources, err := preferenceSources(home, project, parsed.Positionals[0])
	if err != nil {
		return err
	}
	rows := make([]any, 0, len(sources))
	for _, source := range sources {
		status := "empty"
		if source.Exists && strings.TrimSpace(source.Content) != "" {
			status = "loaded"
		}
		rows = append(rows, axi.Object{
			{Key: "layer", Value: source.Layer},
			{Key: "path", Value: source.Path},
			{Key: "status", Value: status},
		})
	}
	warnings := []any{}
	return ctx.Print(axi.Object{
		{Key: "scope", Value: preferenceScope(project)},
		{Key: "role", Value: parsed.Positionals[0]},
		{Key: "sources", Value: rows},
		{Key: "warnings", Value: warnings},
		{Key: "help", Value: []any{"Run `posse config show preferences` to inspect effective instructions and source headers"}},
	})
}
