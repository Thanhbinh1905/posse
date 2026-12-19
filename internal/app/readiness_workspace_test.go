package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestFirstOutcomeWorkspaceReadinessUsesEffectiveMemberPolicies(t *testing.T) {
	f := newFirstOutcomeFixture(t)
	workspace := filepath.Join(f.root, "stack")
	for _, member := range []string{"backend", "worker"} {
		initRepo(t, filepath.Join(workspace, member))
	}
	project, err := f.db.CreateWorkspaceProject(context.Background(), "stack", workspace, []store.ProjectRepo{
		{Name: "backend", Path: "backend", DefaultBranch: "main", Status: store.RepoActive, OriginHost: noOriginHost},
		{Name: "worker", Path: "worker", DefaultBranch: "main", Status: store.RepoActive, OriginHost: noOriginHost},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(workspace)
	// Members without an origin Merge locally, not through the Project's default pr mode.
	check := func(wantForge bool) {
		t.Helper()
		for _, args := range [][]string{{"--json"}} {
			output := outcomeCLI(t, f.service, 0, args...)
			var result struct {
				Readiness []readinessGap `json:"readiness"`
			}
			if err := json.Unmarshal([]byte(output), &result); err != nil {
				t.Fatal(err)
			}
			forges := 0
			for _, gap := range result.Readiness {
				switch gap.Code {
				case "forge_auth":
					forges++
					if gap.Member != "backend" || gap.Key != "repositories.backend.forge" {
						t.Fatalf("wrong Member forge: %#v", gap)
					}
				}
			}
			if (forges == 1) != wantForge || forges > 1 {
				t.Fatalf("%v incorrect Member readiness: %s", args, output)
			}
		}
	}
	check(false)
	gitTest(t, filepath.Join(workspace, "backend"), "remote", "add", "origin", "https://github.com/example/backend.git")
	if _, err := f.db.ExecContext(context.Background(), `UPDATE project_repos SET origin_host='github.com' WHERE project_id=? AND name='backend'`, project.ID); err != nil {
		t.Fatal(err)
	}
	check(true)
	check(true)
	// Removed/missing Members do not produce a stale gap.
	if _, err := f.db.ExecContext(context.Background(), `UPDATE project_repos SET status='missing' WHERE project_id=? AND name='backend'`, project.ID); err != nil {
		t.Fatal(err)
	}
	check(false)
}
