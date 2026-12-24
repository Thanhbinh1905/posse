package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	setupassets "github.com/thanhbinh1905/posse/internal/setup"
	"github.com/thanhbinh1905/posse/internal/store"
)

// roleSkillStep says when a Worker must invoke a bundled workflow skill and
// which of `publish` and `done` it applies to.
type roleSkillStep struct {
	when          string
	steps         []string
	diffTriggered bool
}

var proseSkillStep = roleSkillStep{when: "on PR text, commit messages and Reports, before `posse publish` and the `done` Signal", steps: []string{"publish", "done"}}

var roleSkillSteps = map[string]roleSkillStep{
	"posse-diagnose":          {when: "at the start of a Change, before product code edits for a bug fix; read and invoke it even when diagnosis does not apply, and state why you stopped in the done summary", steps: []string{"done"}},
	"posse-deslop":            {when: "when this Task changes code, before the `done` Signal", steps: []string{"done"}, diffTriggered: true},
	"posse-no-comments":       {when: "when this Task changes code, before the `done` Signal and after `posse-deslop`", steps: []string{"done"}, diffTriggered: true},
	"posse-technical-writing": proseSkillStep,
	"posse-unslop":            proseSkillStep,
	"posse-research":          {when: "for the whole investigation, before the `done` Signal", steps: []string{"done"}},
}

// planRoleSkills lists the workflow skills frozen into a plan, without the
// platform skills every session loads.
func planRoleSkills(plan *store.Plan) []string {
	if plan == nil {
		return nil
	}
	platform := setupassets.PlatformSkillNames()
	names := []string{}
	for _, input := range plan.Inputs {
		if input.Role == "skill" && !slices.Contains(platform, input.Source) {
			names = append(names, input.Source)
		}
	}
	return names
}

func taskRoleSkills(task store.Task, skills []string, members ...store.Member) []string {
	codeChanged := task.Type == "change" && taskHasCodeChanges(task, members...)
	var applicable []string
	for _, skill := range skills {
		if !codeChanged && (skill == "posse-deslop" || skill == "posse-no-comments") {
			continue
		}
		applicable = append(applicable, skill)
	}
	return applicable
}

func taskHasCodeChanges(task store.Task, members ...store.Member) bool {
	if task.WorktreePath == "" {
		return true
	}
	if len(members) > 0 {
		var hasChanges bool
		for _, member := range members {
			codeChanged, memberChanged, ok := repoChanges(filepath.Join(task.WorktreePath, member.Path), defaultValue(member.BaseCommit, member.Base))
			if !ok || codeChanged {
				return true
			}
			hasChanges = hasChanges || memberChanged
		}
		return !hasChanges
	}
	codeChanged, hasChanges, ok := repoChanges(task.WorktreePath, task.BaseRef)
	return !ok || codeChanged || !hasChanges
}

func repoChanges(worktreePath, baseRef string) (codeChanged, hasChanges, ok bool) {
	if worktreePath == "" || baseRef == "" {
		return false, false, false
	}
	if ref, err := sandboxTargetRef(context.Background(), worktreePath, baseRef); err == nil {
		baseRef = ref
	}
	commands := [][]string{
		{"diff", "--name-only", "--no-renames", baseRef + "...HEAD"},
		{"diff", "--name-only"},
		{"diff", "--cached", "--name-only"},
		{"ls-files", "--others", "--exclude-standard"},
	}
	for _, args := range commands {
		cmdArgs := append([]string{"-C", worktreePath}, args...)
		output, err := execgroup.Command("git", cmdArgs...).Output()
		if err != nil {
			return false, false, false
		}
		for _, path := range strings.Split(strings.TrimSpace(string(output)), "\n") {
			if path == "" {
				continue
			}
			hasChanges = true
			codeChanged = codeChanged || !prosePath(path)
		}
	}
	return codeChanged, hasChanges, true
}

func prosePath(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".md", ".mdx", ".rst", ".adoc":
		return true
	default:
		return false
	}
}

func roleSkillWhen(name string) string {
	if step, ok := roleSkillSteps[name]; ok {
		return step.when
	}
	return "when its description matches the work"
}

// roleSkillProtocol tells a Worker when to invoke each loaded role skill.
func roleSkillProtocol(plan *store.Plan, task store.Task) string {
	var members []store.Member
	if plan != nil {
		members = plan.Execution.Members
	}
	skills := taskRoleSkills(task, planRoleSkills(plan), members...)
	if len(skills) == 0 {
		return ""
	}
	var text strings.Builder
	text.WriteString("\n\n## Role skills\n\nPosse loaded these skills for this role. Invoke each one at its step, not from memory of it. Harness hooks record skill invocations and reads of SKILL.md:\n")
	for _, name := range skills {
		fmt.Fprintf(&text, "- `%s`: %s.\n", name, roleSkillWhen(name))
	}
	return text.String()
}

type roleSkillCheck struct {
	skill, when, invoked string
}

// roleSkillChecklist lists the skills that apply to step with whether the
// Worker invoked them; recorded is false when the harness reports no uses.
func roleSkillChecklist(skills []string, step string, uses map[string]int, recorded bool) []roleSkillCheck {
	var checks []roleSkillCheck
	for _, name := range skills {
		if !slices.Contains(roleSkillSteps[name].steps, step) {
			continue
		}
		invoked := "not recorded"
		if recorded {
			invoked = "no"
			if uses[name] > 0 {
				invoked = "yes"
			}
		}
		checks = append(checks, roleSkillCheck{skill: name, when: roleSkillWhen(name), invoked: invoked})
	}
	return checks
}

func configuredSkills(task store.Task) ([]string, error) {
	var names []string
	if task.SkillsJSON != "" {
		if err := json.Unmarshal([]byte(task.SkillsJSON), &names); err != nil {
			return nil, err
		}
	}
	return names, nil
}

func applicableSkills(task store.Task) ([]string, error) {
	names, err := configuredSkills(task)
	if err != nil || len(names) == 0 {
		return nil, err
	}
	var members []store.Member
	if task.Type == "change" {
		plan, err := task.AdmittedBrief()
		if err != nil {
			return nil, err
		}
		if plan != nil {
			members = plan.Execution.Members
		}
	}
	return taskRoleSkills(task, names, members...), nil
}

// unusedRoleSkills lists the configured role skills with 0 recorded uses.
// It returns nil when Posse does not record uses for the Task: they are
// unknown there, not zero.
func unusedRoleSkills(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) ([]string, error) {
	skills, err := applicableSkills(task)
	if err != nil || len(skills) == 0 {
		return nil, err
	}
	if !skillUsesRecorded(task.Harness, skillUseRecordingInstalled(home, project.Name, task.Seq)) {
		return nil, nil
	}
	uses, err := db.TaskSkillUses(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	var unused []string
	for _, name := range skills {
		if uses[name] == 0 {
			unused = append(unused, name)
		}
	}
	return unused, nil
}

// unusedRoleSkillsSummary appends the skills with 0 recorded uses to summary.
// A lookup failure leaves the summary unchanged: the Notice must still go out.
func (s *Service) unusedRoleSkillsSummary(ctx context.Context, db *store.DB, project store.Project, task store.Task, summary string) string {
	home, err := s.homePath()
	if err != nil {
		return summary
	}
	unused, err := unusedRoleSkills(ctx, db, home, project, task)
	if err != nil {
		return summary
	}
	return withUnusedRoleSkills(summary, unused)
}

func quotedSkillNames(skills []string) string {
	quoted := make([]string, len(skills))
	for i, name := range skills {
		quoted[i] = "`" + name + "`"
	}
	return strings.Join(quoted, ", ")
}

func withoutDiffSkills(skills []string, noCommits bool) []string {
	if !noCommits {
		return skills
	}
	return slices.DeleteFunc(skills, func(name string) bool { return roleSkillSteps[name].diffTriggered })
}

// skillUsesKnown is false when the Task has configured skills whose use its
// harness cannot report.
func skillUsesKnown(home string, project store.Project, task store.Task) bool {
	skills, err := configuredSkills(task)
	return err == nil && len(skills) == 0 || skillUsesRecorded(task.Harness, skillUseRecordingInstalled(home, project.Name, task.Seq))
}

// withUnusedRoleSkills appends the skills with 0 recorded uses to a Lead
// Notice summary.
func withUnusedRoleSkills(summary string, unused []string) string {
	if len(unused) == 0 {
		return summary
	}
	return summary + "; role skills with 0 recorded uses: " + quotedSkillNames(unused)
}

func skillUsesRecorded(harness string, recordingInstalled bool) bool {
	return recordingInstalled && (harness == "claude" || harness == "pi" || harness == "codex" || harness == "opencode")
}

// taskSkillChecklist is the `skill_checklist` field of publish and done
// output. It returns nil when no loaded role skill applies to step.
func taskSkillChecklist(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, step string) ([]axi.Field, error) {
	skills, err := applicableSkills(task)
	if err != nil || len(skills) == 0 {
		return nil, err
	}
	uses, err := db.TaskSkillUses(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	usesRecorded := skillUsesRecorded(task.Harness, skillUseRecordingInstalled(home, project.Name, task.Seq)) || len(uses) > 0
	checks := roleSkillChecklist(skills, step, uses, usesRecorded)
	if len(checks) == 0 {
		return nil, nil
	}
	rows := make([]any, 0, len(checks))
	for _, check := range checks {
		rows = append(rows, axi.Object{{Key: "skill", Value: check.skill}, {Key: "when", Value: check.when}, {Key: "invoked", Value: check.invoked}})
	}
	return []axi.Field{{Key: "skill_checklist", Value: rows}}, nil
}

// taskSkillUseView reports how often the Worker invoked each role skill.
func taskSkillUseView(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task, view map[string]any) error {
	skills, err := configuredSkills(task)
	if err != nil || len(skills) == 0 {
		return err
	}
	uses, err := db.TaskSkillUses(ctx, task.ID)
	if err != nil {
		return err
	}
	if len(uses) == 0 && !skillUsesRecorded(task.Harness, skillUseRecordingInstalled(home, project.Name, task.Seq)) {
		view["skill_uses_recorded_by"] = "skills_unverified: no harness skill events recorded"
		return nil
	}
	rows := make([]map[string]any, 0, len(skills))
	for _, name := range skills {
		rows = append(rows, map[string]any{"skill": name, "uses": uses[name]})
	}
	view["skill_uses_recorded_by"] = "Task skill-use records"
	view["role_skills"] = rows
	return nil
}

const (
	skillUseMarker        = "skill-use-recording"
	legacySkillHookMarker = "skill-hook"
)

func skillUseRecordingInstalled(home, project string, seq int) bool {
	dir := filepath.Join(home, "projects", project, "tasks", taskIDString(seq))
	for _, marker := range []string{skillUseMarker, legacySkillHookMarker} {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return true
		}
	}
	return false
}
