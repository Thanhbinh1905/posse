package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/thanhbinh1905/posse/internal/config"
	posseproject "github.com/thanhbinh1905/posse/internal/project"
	"github.com/thanhbinh1905/posse/internal/store"
)

const claudeHookEnv = "POSSE_CLAUDE_HOOK"

func renderLeadInstructions(home string, project store.Project, cfg config.Config, kind string) (string, error) {
	claudeHook := os.Getenv(claudeHookEnv)
	if claudeHook == "" {
		claudeHook = "0"
		if claudeLeadSession(home, project) && claudeWakeHookInstalled(home, project) {
			claudeHook = "1"
		}
	}
	return renderLeadInstructionsForSession(home, project, cfg, kind, claudeHook == "1")
}

func claudeLeadSession(home string, project store.Project) bool {
	return os.Getenv("POSSE_HOME") == home && os.Getenv("POSSE_PROJECT") == project.Name && os.Getenv("POSSE_TASK") == ""
}

func claudeWakeHookInstalled(home string, project store.Project) bool {
	path := filepath.Join(home, "projects", project.Name, "events", "hooks", "hooks.json")
	contents, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var hooks struct {
		Hooks struct {
			Stop []struct {
				Hooks []struct {
					Command     string `json:"command"`
					AsyncRewake bool   `json:"asyncRewake"`
				} `json:"hooks"`
			} `json:"Stop"`
		} `json:"hooks"`
	}
	if json.Unmarshal(contents, &hooks) != nil {
		return false
	}
	for _, group := range hooks.Hooks.Stop {
		for _, hook := range group.Hooks {
			if hook.AsyncRewake && strings.Contains(hook.Command, " inbox --hook") {
				return true
			}
		}
	}
	return false
}

func renderLeadInstructionsForSession(home string, project store.Project, cfg config.Config, kind string, claudeHook bool) (string, error) {
	preferences, err := preferenceSources(home, project, "lead")
	if err != nil {
		return "", err
	}
	var knowledge []knowledgeEntry
	if cfg.Knowledge.Enabled {
		if knowledge, err = knowledgeSources(home, project); err != nil {
			return "", err
		}
	}
	delivery := noticeDelivery(cfg.Kinds[kind])
	if kind == "claude" && delivery == config.NoticeDeliveryWatch && claudeHook {
		delivery = "claude-hook"
	}
	text := posseproject.LeadInstructions(posseproject.Lead{
		Project:  project.Name,
		Identity: identityText(leadIdentity(cfg)),
		Language: leadLanguageRule(cfg),
		Delivery: delivery,
	})
	text = appendPreferenceInstructions(text, "lead", preferences)
	return appendKnowledgeInstructions(text, project, knowledge), nil
}

func leadIdentity(cfg config.Config) config.IdentityRole {
	identity := cfg.Identity.Lead
	if cfg.LeadLanguageDefault {
		identity.Language = ""
	}
	return identity
}

// artifactProseLanguage is fixed so Workers and reviewers read one language regardless of identity.lead.language.
const artifactProseLanguage = "English"

func artifactProseInstruction() string {
	return "Write Briefs, `posse send` instructions, reviews, decisions, Reports, commit messages, Signal notes and summaries, and other evidence in English in a neutral voice. Preserve User quotations exactly. Keep code identifiers, machine keys, Task IDs, issue numbers, branch refs, CLI commands, config keys and file paths unchanged."
}

func leadLanguageRule(cfg config.Config) string {
	if cfg.LeadLanguageDefault || cfg.Identity.Lead.Language == "" {
		return "Reply to the User in the language they write in."
	}
	return "Reply to the User in the explicitly configured language: " + cfg.Identity.Lead.Language + "."
}

func identityText(identity config.IdentityRole) string {
	parts := []string{}
	for _, field := range [][2]string{
		{"name", identity.Name},
		{"language", identity.Language},
	} {
		if value := strings.TrimSpace(field[1]); value != "" {
			parts = append(parts, field[0]+": "+value)
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, "; ")
}
