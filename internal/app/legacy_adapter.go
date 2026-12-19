package app

import (
	"context"
	"os"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

// Deprecated compatibility routes remain for resident adapters until #1442 removes them.
func legacyAgentHarness() string {
	piSession := os.Getenv("PI_SESSION_ID")
	opencodeSession := os.Getenv("OPENCODE_SESSION_ID")
	if piSession != "" && opencodeSession == "" {
		return "pi"
	}
	if opencodeSession != "" && piSession == "" {
		return "opencode"
	}
	return ""
}

func (s *Service) requireLegacyAdapterLead(ctx context.Context, expectedHarness, session string) (*store.DB, store.Project, error) {
	if legacyAgentHarness() != expectedHarness {
		return nil, store.Project{}, legacyAdapterForbidden()
	}
	current := legacyAgentSession(expectedHarness)
	if current == "" || session != "" && current != session {
		return nil, store.Project{}, legacyAdapterForbidden()
	}
	db, _, err := s.openDB()
	if err != nil {
		return nil, store.Project{}, err
	}
	project, err := s.projectForCWD(ctx, db)
	if err != nil {
		db.Close()
		return nil, store.Project{}, err
	}
	actor := s.configCaller(ctx, db)
	lead, leadErr := db.ProjectLeadAgent(ctx, project.ID)
	if actor.role != "lead" || actor.projectID != project.ID || leadErr != nil || lead.Kind != expectedHarness || lead.Session != "" && lead.Session != session {
		db.Close()
		return nil, store.Project{}, legacyAdapterForbidden()
	}
	return db, project, nil
}

func legacyAgentSession(harness string) string {
	if harness == "pi" {
		return os.Getenv("PI_SESSION_ID")
	}
	if harness == "opencode" {
		return os.Getenv("OPENCODE_SESSION_ID")
	}
	return ""
}

func legacyAdapterForbidden() error {
	return cli.Fail("usage", "legacy adapter routes are available only to the matching Project Lead agent")
}

func (s *Service) legacyAdapterResearch(handler func(*axi.Context, []string) error) func(*axi.Context, []string) error {
	return func(ctx *axi.Context, args []string) error {
		if !ctx.JSON {
			return legacyAdapterForbidden()
		}
		db, _, err := s.requireLegacyAdapterLead(ctx.Context, "pi", legacyAgentSession("pi"))
		if err != nil {
			return err
		}
		_ = db.Close()
		return handler(ctx, args)
	}
}
