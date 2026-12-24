package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

type doctorCheck struct {
	Name, Status, Detail, Action string
	GapCode, Key, Member         string
	UserOnly                     bool
}

type readinessGap struct {
	Code          string `json:"code"`
	Consequence   string `json:"consequence"`
	Key           string `json:"key"`
	UserOnly      bool   `json:"user_only"`
	Fix           string `json:"fix"`
	Informational bool   `json:"informational"`
	Member        string `json:"member"` // Always present to keep TOON rows tabular.
}

// Readiness is a projection, not a first-run flag. Keep its ordering stable so
// the same effective config and diagnostics produce the same conversation.
func projectReadiness(cfg config.Config, checks []doctorCheck) []readinessGap {
	gaps := []readinessGap{}
	for _, code := range []string{"autonomy_ask", "machine_setup"} {
		if code == "autonomy_ask" {
			if cfg.Defaults.Delivery == "" {
				continue // Machine-only diagnostics have no Project authority.
			}
			if cfg.Autonomy.Merge == "" || cfg.Autonomy.Merge == "ask" {
				gaps = append(gaps, readinessGap{Code: code, Consequence: "The Lead must ask before it may Merge.", Key: "autonomy.merge", UserOnly: true, Fix: "Keep ask unless this request needs more authority. Record one-off approvals separately; change standing Autonomy only with the User's explicit grant.", Informational: true})
			}
			continue
		}
		for _, check := range checks {
			if check.GapCode == code && check.Status != "ok" {
				gaps = append(gaps, readinessGap{Code: code, Consequence: check.Detail, Key: check.Key, UserOnly: check.UserOnly, Fix: check.Action, Member: check.Member})
			}
		}
	}
	return gaps
}

func withReadiness(result axi.Object, gaps []readinessGap) axi.Object {
	if len(gaps) != 0 {
		result = append(result, axi.Field{Key: "readiness", Value: gaps})
	}
	return result
}

func (s *Service) readiness(ctx context.Context, _ *store.DB, _ store.Project, cfg config.Config) ([]readinessGap, error) {
	return projectReadiness(cfg, s.machineSetupCheck(ctx)), nil
}

// Reuse setup's read-only plan so readiness notices missing or changed assets,
// not just whether setup happened at some point in the past.
func (s *Service) machineSetupCheck(ctx context.Context) []doctorCheck {
	check := doctorCheck{Name: "machine setup", Status: "ok", Detail: "current", GapCode: "machine_setup", Action: "Run `posse update --integrations --check` to inspect changes, then apply `posse update --integrations` with the User's go-ahead."}
	inspect := func() error {
		home, err := s.homePath()
		if err != nil {
			return err
		}
		manifest, found, err := readSetupManifest(filepath.Join(home, setupManifestName))
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("machine setup has not been applied")
		}
		if s.Herdr == nil {
			return fmt.Errorf("herdr setup could not be inspected")
		}
		state, err := s.inspectSetup(ctx, home)
		if err != nil {
			return err
		}
		dirs, err := setupDirectories()
		if err != nil {
			return err
		}
		binary := manifest.Binary
		if binary == "" {
			binary, err = os.Executable()
			if err != nil {
				return err
			}
		}
		plan := s.setupPlan(home, binary, s.currentVersion(), dirs, manifest, found, state)
		for _, row := range plan {
			action, _ := row["action"].(string)
			if action != "keep" && action != "offer" && action != "offer_global" && action != "offer_removal" && action != "preserve" && action != "manual" {
				return fmt.Errorf("machine setup has remaining changes (%s: %s)", row["step"], action)
			}
		}
		return nil
	}
	if err := inspect(); err != nil {
		check.Status = "warn"
		check.Detail = "Worker guards or Notice delivery may be missing: " + err.Error() + "."
	}
	return []doctorCheck{check}
}
