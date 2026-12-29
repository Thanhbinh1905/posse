package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/store"
)

// RunEvent must never turn an observation failure into a harness refusal.
func (s *Service) RunEvent(input io.Reader, args []string) int {
	if len(args) < 2 {
		return 0
	}
	source, name := args[0], args[1]
	var raw []byte
	if len(args) > 2 {
		raw = []byte(args[2])
	} else if source == "herdr" {
		raw = []byte(os.Getenv("HERDR_PLUGIN_EVENT_JSON"))
	} else {
		raw, _ = io.ReadAll(io.LimitReader(input, 4<<20))
	}
	kind, skills := harness.Map(source, name, raw)
	pane := os.Getenv("HERDR_PANE_ID")
	if source == "herdr" {
		var event struct {
			Data struct {
				PaneID string `json:"pane_id"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &event) == nil && event.Data.PaneID != "" {
			pane = event.Data.PaneID
		}
	} else {
		// A slow Herdr must not use up the time to record the event.
		probe, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		pane = s.callerPane(probe)
		cancel()
	}
	home, err := s.homePath()
	if err != nil {
		return 0
	}
	db, err := store.OpenEventStore(home)
	if err != nil {
		return 0
	}
	defer db.Close()
	if source == "herdr" && name == "startup" {
		if err := s.startDaemonForHerdr(context.Background(), db); err != nil {
			fmt.Fprintln(os.Stderr, "The Posse daemon did not start: "+err.Error())
			return 1
		}
		return 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	project, task := os.Getenv("POSSE_PROJECT"), os.Getenv("POSSE_TASK")
	payload := string(raw)
	if kind == "provider_error" {
		failure := map[string]string{"error": harness.ProviderError(raw)}
		if url := os.Getenv("ANTHROPIC_BASE_URL"); source == "claude" && url != "" {
			failure["url"] = url
		}
		payload = marshalJSON(failure)
	}
	if kind == "approval_wait" && name == "StopFailure" {
		payload = `{"screen":"claude_login"}`
	}
	if nudge := harness.Nudge(source, name, raw); kind == "turn_end" && task != "" && nudge != "" {
		if claimed, _ := db.ClaimNudge(ctx, source, project, task, pane); claimed {
			fmt.Print(nudge)
			return 0
		}
	}
	for _, skill := range append(skills, "")[:max(1, len(skills))] {
		_ = db.RecordHarnessEvent(ctx, source, kind, skill, project, task, pane, payload)
	}
	return 0
}
