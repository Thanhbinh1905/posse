package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// These are identity hints, not credentials. Same-user agents can erase them;
// consent records do not establish an authentication boundary.
var agentEnvironment = []string{"CLAUDECODE", "CLAUDE_AGENT_ID", "CODEX_CI", "CODEX_THREAD_ID", "PI_CODING_AGENT", "PI_SESSION_ID", "OPENCODE_SESSION_ID"}

func agentEnvironmentKey(key string) bool {
	for _, name := range agentEnvironment {
		if key == name {
			return true
		}
	}
	return false
}

type caller struct {
	role      string
	projectID int64
	paneID    string
}

// callerEvidence reads the panes and any agent this process descends from.
func callerEvidence() (panes []string, agent bool) {
	panes = []string{os.Getenv("HERDR_PANE_ID")}
	for _, key := range agentEnvironment {
		agent = agent || os.Getenv(key) != ""
	}
	for _, process := range processAncestors(procRoot, os.Getpid()) {
		// Do not import actor hints from a parent of an isolated home.
		if home := process.env["HOME"]; home != "" && home != os.Getenv("HOME") {
			break
		}
		panes = append(panes, process.env["HERDR_PANE_ID"])
		for _, key := range agentEnvironment {
			agent = agent || process.env[key] != ""
		}
		agent = agent || process.agent
	}
	return panes, agent
}

func plainShellPane(snapshot herdr.Snapshot, paneID string) bool {
	for _, pane := range snapshot.Panes {
		if pane.PaneID == paneID {
			return pane.Agent == "" && (pane.AgentStatus == "" || pane.AgentStatus == "unknown")
		}
	}
	return false
}

// typedInShell reports whether every sign says that a person typed this command
// in a shell pane. Missing evidence counts as an agent.
func typedInShell(snapshot herdr.Snapshot) bool {
	panes, agent := callerEvidence()
	for _, pane := range panes {
		agent = agent || pane != "" && !plainShellPane(snapshot, pane)
	}
	return !agent && panes[0] != ""
}

func (s *Service) configCaller(ctx context.Context, db *store.DB) caller {
	panes, agent := callerEvidence()
	var lead caller
	var unboundPane string
	for _, pane := range panes {
		if pane == "" {
			continue
		}
		if unboundPane == "" {
			unboundPane = pane
		}
		if task, err := db.TaskByPane(ctx, pane); err == nil {
			return caller{role: "worker", projectID: task.ProjectID}
		}
		if project, err := db.ProjectByLeadPane(ctx, pane); err == nil && lead.role == "" {
			lead = caller{role: "lead", projectID: project.ID, paneID: pane}
		}
	}
	if lead.role != "" {
		return lead
	}
	if dir, err := currentDir(); err == nil {
		if task, err := taskForPath(ctx, db, dir); err == nil {
			plan, planErr := task.AdmittedBrief()
			if planErr != nil {
				return caller{role: "agent", projectID: task.ProjectID}
			}
			if plan == nil || plan.Execution.Mode != "in-place" {
				return caller{role: "worker", projectID: task.ProjectID}
			}
		}
	}
	if agent {
		return caller{role: "agent"}
	}
	if unboundPane != "" {
		// A pane without a Posse binding is not proof of a User. A fresh
		// Herdr observation can distinguish its plain shell from an agent;
		// missing or unavailable evidence stays unbound.
		if s.Herdr != nil {
			probe, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			if snapshot, err := s.Herdr.Snapshot(probe); err == nil && plainShellPane(snapshot, unboundPane) {
				return caller{role: "user"}
			}
		}
		return caller{role: "agent"}
	}
	return caller{role: "user"}
}

// refuseReadOnlyAgent stops an agent that holds no Lead from changing Posse's
// files; requireLead does it for the Project's Tasks.
func (s *Service) refuseReadOnlyAgent(ctx context.Context, db *store.DB) error {
	switch s.configCaller(ctx, db).role {
	case "worker":
		return cli.Fail("lead_only", "this command is reserved for the Lead or User")
	case "agent":
		return cli.Fail("lead_only", "an agent that is not the Lead can only read", "Run `posse up --instructions` to set up the Lead, or ask the User to run this command in their shell")
	}
	return nil
}

// refuseProjectObserver is refuseReadOnlyAgent for machine setup, which agents
// outside every Project may run, such as one that installs Posse.
func (s *Service) refuseProjectObserver(ctx context.Context, home string) error {
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return nil
	}
	defer db.Close()
	dir, err := currentDir()
	if err != nil {
		return err
	}
	if _, registered, err := registeredProjectFor(ctx, db, dir); err != nil || !registered {
		return nil
	}
	return s.refuseReadOnlyAgent(ctx, db)
}

func knownAgentProcess(path string) bool {
	switch strings.TrimSuffix(filepath.Base(path), " (deleted)") {
	case "claude", "codex", "pi", "opencode":
		return true
	}
	return false
}
