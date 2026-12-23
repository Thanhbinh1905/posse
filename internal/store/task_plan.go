package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/sessionref"
)

// The Brief keeps the resolved refs and input digests that cannot be recovered
// from branch names and file paths after admission.
type briefSelection struct {
	Base    string   `json:"base,omitempty"`
	Commit  string   `json:"commit,omitempty"`
	Target  string   `json:"target,omitempty"`
	Members []Member `json:"members,omitempty"`
	Inputs  []Input  `json:"inputs,omitempty"`
}

func (db *DB) PersistTaskPlan(ctx context.Context, taskID int64, plan *Plan) error {
	if plan == nil {
		return nil
	}
	encoded, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE tasks SET plan_json=? WHERE id=?`, string(encoded), taskID)
	return err
}

func (t Task) AdmittedPlan() (*Plan, error) {
	plan, err := t.AdmittedBrief()
	if err != nil || plan == nil || t.Admission != nil || t.PlanJSON != "" {
		return plan, err
	}
	for i := 1; i < len(plan.Inputs); i++ {
		input := &plan.Inputs[i]
		if input.Bytes != nil {
			continue
		}
		if digest, err := hex.DecodeString(input.SHA256); err != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("invalid input digest")
		}
		input.Bytes, err = os.ReadFile(filepath.Join(plan.Paths.Output, "inputs", input.SHA256+".data"))
		if err != nil {
			return nil, err
		}
		if fmt.Sprintf("%x", sha256.Sum256(input.Bytes)) != input.SHA256 {
			return nil, fmt.Errorf("admitted input changed: %s", input.Source)
		}
	}
	return plan, nil
}

// SanitizeSession also accepts sessions a confined Worker keeps in its Task's harness-home.
func (t Task) SanitizeSession(project, agent, raw string) string {
	if t.db == nil {
		return sessionref.Sanitize(agent, raw)
	}
	home, _ := filepath.EvalSymlinks(filepath.Dir(t.db.Path)) // an empty home matches no absolute path
	return sessionref.Sanitize(agent, raw, filepath.Join(home, "projects", project, "tasks", fmt.Sprintf("t%d", t.Seq), "harness-home", "config"))
}

// AdmittedBrief reads the Brief without opening the selected files and skill assets.
func (t Task) AdmittedBrief() (*Plan, error) {
	if t.Admission != nil {
		return t.Admission, nil
	}
	if t.PlanJSON != "" {
		if t.db != nil {
			return t.db.loadAdmittedPlan(t.PlanJSON)
		}
		p, err := Decode(t.PlanJSON)
		return &p, err
	}
	if t.db == nil || t.PlanRevision == 0 {
		return nil, nil
	}
	project := t.project
	if project == "" {
		if err := t.db.QueryRow(`SELECT name FROM projects WHERE id=?`, t.ProjectID).Scan(&project); err != nil {
			return nil, err
		}
	}
	home := filepath.Dir(t.db.Path)
	id := fmt.Sprintf("t%d", t.Seq)
	dir := filepath.Join(home, "projects", project, "tasks", id)
	path := filepath.Join(dir, "admitted.md")
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		var legacy string
		if err := t.db.QueryRow(`SELECT plan_json FROM tasks WHERE id=?`, t.ID).Scan(&legacy); err != nil {
			return nil, err
		}
		if legacy != "" {
			return t.db.loadAdmittedPlan(legacy)
		}
	}
	if err != nil {
		return nil, err
	}
	idx := bytes.LastIndex(data, []byte("\n<!-- "))
	if idx < 0 || len(data)-idx < len("\n<!--  -->\n") || !bytes.HasSuffix(data, []byte(" -->\n")) {
		return nil, fmt.Errorf("invalid admitted Brief: %s", path)
	}
	raw, header := data[:idx], data[idx+len("\n<!-- "):len(data)-len(" -->\n")]
	var selection briefSelection
	if err := json.Unmarshal(header, &selection); err != nil {
		return nil, err
	}
	brief, err := dispatch.ParseHistoricalBriefText(string(raw))
	if err != nil {
		return nil, err
	}
	execution := Execution{Scope: "repo", Mode: "sandbox", Base: selection.Base, BaseCommit: selection.Commit, Target: selection.Target, Members: selection.Members, RootContext: brief.RootContext}
	for _, member := range selection.Members {
		if member.Path != "." {
			execution.Scope = "workspace"
			break
		}
	}
	if execution.Scope == "workspace" || brief.RootContext != "" {
		execution.Scope = "workspace"
		if execution.RootContext == "" {
			execution.RootContext = RootContextNone
		}
	}
	inputs := append([]Input{Select("brief", path, raw)}, selection.Inputs...)
	outcome := "report"
	if t.Type == "change" {
		outcome = "change"
	}
	return &Plan{
		Version: Version, Revision: 1, Outcome: outcome, Executor: "worker",
		Type: brief.Type, Review: "none", ReviewOf: t.ReviewsTaskID, Dependencies: brief.After,
		Execution: execution, Delivery: t.MergeMode, Inputs: inputs, ProseLanguage: "English",
		Launch: Launch{ProfileName: t.Profile, Profile: config.Profile{Kind: t.Harness}, ConfiguredModel: t.Model, ModelKnown: t.Model != ""},
		Paths:  Paths{Output: dir, Scratch: filepath.Join(home, "scratch", project, id)},
	}, nil
}
