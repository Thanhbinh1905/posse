package app

import (
	"context"
	"os"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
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
	return axi.Failure("legacy_adapter_forbidden", "legacy adapter routes are available only to the matching Project Lead agent", false)
}

func (s *Service) legacyAdapterWatch(ctx *axi.Context, args []string) error {
	if !ctx.JSON {
		return legacyAdapterForbidden()
	}
	parsed, err := parseArgs("legacy adapter watch", args, map[string]flagSpec{
		"destination": {}, "receipt": {}, "receipt-outcome": {}, "receipt-token": {},
		"continue-fresh": {boolean: true}, "handoff": {boolean: true}, "quiet-routine": {boolean: true}, "timeout": {},
	})
	if err != nil {
		return err
	}
	harness := legacyAgentHarness()
	if parsed.Bool("handoff") && parsed.Flags["receipt"] == "" {
		adapter, session, ok := strings.Cut(parsed.Flags["destination"], ":")
		if !ok || session == "" || adapter != harness || !oneOfString(adapter, "pi", "opencode") || len(parsed.Positionals) != 0 || !parsed.Bool("quiet-routine") || parsed.Flags["timeout"] != "" || parsed.Flags["receipt-outcome"] != "" || parsed.Flags["receipt-token"] != "" {
			return legacyAdapterForbidden()
		}
		db, _, err := s.requireLegacyAdapterLead(ctx.Context, harness, session)
		if err != nil {
			return err
		}
		_ = db.Close()
		return s.wait(ctx, args)
	}
	if parsed.Flags["receipt"] == "" || parsed.Bool("handoff") || parsed.Flags["destination"] != "" || parsed.Bool("quiet-routine") || parsed.Bool("continue-fresh") || parsed.Flags["timeout"] != "" || len(parsed.Positionals) != 0 || !oneOfString(parsed.Flags["receipt-outcome"], "accepted", "rejected", "uncertain") || !oneOfString(harness, "pi", "opencode") {
		return legacyAdapterForbidden()
	}
	db, project, err := s.requireLegacyAdapterLead(ctx.Context, harness, legacyAgentSession(harness))
	if err != nil {
		return err
	}
	delivery, deliveryErr := db.NoticeDelivery(ctx.Context, parsed.Flags["receipt"])
	_ = db.Close()
	if deliveryErr != nil {
		return legacyAdapterForbidden()
	}
	adapter, session, destinationOK := strings.Cut(delivery.Destination, ":")
	if delivery.ProjectID != project.ID || !destinationOK || adapter != harness || session != legacyAgentSession(harness) {
		return legacyAdapterForbidden()
	}
	return s.wait(ctx, args)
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
