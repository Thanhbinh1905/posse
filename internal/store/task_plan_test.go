package store

import (
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
)

func admittedStorePlan(t *testing.T, home string) Plan {
	t.Helper()
	plan, err := Resolve(Request{
		Brief:     Select("brief", "selected brief", []byte("---\ntype: change\ntitle: Frozen contract\ndone_when: checked\n---\nKeep the intent.\n")),
		Execution: Execution{Scope: "repo", Base: "main", Target: "main"},
		Launch:    Launch{ProfileName: "deep", Profile: config.Profile{Kind: "pi"}, Args: []string{}},
		Delivery:  "local", Autonomy: config.Autonomy{Review: "ask", Merge: "ask"},
		Paths: Paths{Scratch: filepath.Join(home, "scratch", "shop", "{task}"), Output: filepath.Join(home, "projects", "shop", "tasks", "{task}")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return plan
}
