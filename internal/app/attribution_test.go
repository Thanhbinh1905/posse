package app

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

func TestAgentAttributionTrailer(t *testing.T) {
	for line, want := range map[string]bool{
		"Co-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>":        true,
		"co-authored-by: Claude <noreply@anthropic.com>":                 true,
		"Co-authored-by: Codex <codex@openai.com>":                       true,
		"Co-authored-by: aider (gpt-5) <noreply@aider.chat>":             true,
		"Co-authored-by: Bot <bot@mail.anthropic.com>":                   true,
		"Assisted-by: Gemini":                                            true,
		"Co-authored-by: Jane Doe <jane@example.com>":                    false,
		"Co-authored-by: Claudette Smith <claudette@example.com>":        false,
		"Signed-off-by: Claude Shannon <claude@example.com>":             false,
		"Reviewed-by: Claude <noreply@anthropic.com>":                    false,
		"Co-authored-by: Mallory <mallory@anthropic.com.example.org>":    false,
		"Refs: Co-Authored-By: Claude <noreply@anthropic.com>":           false,
		"🤖 Generated with [Claude Code](https://claude.com/claude-code)": false,
	} {
		if got := agentAttributionTrailer(line); got != want {
			t.Errorf("agentAttributionTrailer(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestClaudeLaunchesDisableAttributionUnlessProfileKeepsIt(t *testing.T) {
	args := []string{"--model", "opus", "--settings", "profile.json"}
	got := prependAttributionArgs("claude", config.Profile{Kind: "claude"}, args)
	if !equalStrings(got, append([]string{"--settings", claudeNoAttributionSettings}, args...)) {
		t.Fatalf("default Claude launch args = %q", got)
	}
	if got := prependAttributionArgs("claude", config.Profile{Kind: "claude", Attribution: true}, args); !equalStrings(got, args) {
		t.Fatalf("attribution Profile changed args: %q", got)
	}
	if got := prependAttributionArgs("codex", config.Profile{Kind: "codex"}, args); !equalStrings(got, args) {
		t.Fatalf("Codex launch args changed: %q", got)
	}
}

func TestAttributionCheckCoversOnlyTaskCommitsAndHonorsProfile(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	gitTest(t, repo, "commit", "--allow-empty", "-m", "old main\n\nCo-Authored-By: Claude <noreply@anthropic.com>")
	gitTest(t, repo, "checkout", "-b", "posse/t1")
	gitTest(t, repo, "commit", "--allow-empty", "-m", "task change")
	task := store.Task{BaseRef: "main", TargetBranch: "main"}
	if err := refuseAgentAttribution(ctx, repo, "HEAD", task); err != nil {
		t.Fatalf("base commit trailer was checked: %v", err)
	}

	gitTest(t, repo, "commit", "--allow-empty", "-m", "agent change\n\nCo-Authored-By: Claude <noreply@anthropic.com>")
	if err := refuseAgentAttribution(ctx, repo, "HEAD", task); err == nil || !strings.Contains(err.Error(), "attribute an agent") {
		t.Fatalf("Task trailer was not refused: %v", err)
	}
	plan, err := taskplan.Resolve(taskplan.Request{
		Brief:     taskplan.Select("brief", "change.md", []byte("---\ntype: change\ntitle: Change\ndone_when: published\n---\n")),
		Execution: taskplan.Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    taskplan.Launch{ProfileName: "credited", Profile: config.Profile{Kind: "claude", Attribution: true}},
		Delivery:  "pr", Autonomy: config.Autonomy{Review: "ask", Merge: "ask"},
		Paths: taskplan.Paths{Scratch: filepath.Join(root, "scratch"), Output: filepath.Join(root, "output")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if task.PlanJSON, err = plan.Encode(); err != nil {
		t.Fatal(err)
	}
	if err := refuseAgentAttribution(ctx, repo, "HEAD", task); err != nil {
		t.Fatalf("Profile with attribution = true was refused: %v", err)
	}
}
