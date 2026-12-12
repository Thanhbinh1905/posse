package app

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestPublishAdoptsOnlyThisTasksOpenPullRequest(t *testing.T) {
	const prURL = "https://github.com/acme/shop/pull/17"
	for _, scenario := range []string{"discarded Task owner", "unknown owner", "own token"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newPRMergeFixture(t, "pr", store.StateWorking)
			ctx := context.Background()
			var token string
			switch scenario {
			case "discarded Task owner":
				otherID, err := fixture.db.CreateTask(ctx, fixture.project.ID, store.Task{Seq: 2, Type: "change", Title: "E2E PR title", State: store.StateSpawning, MergeMode: "pr", Branch: "posse/t2"})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := fixture.db.ExecContext(ctx, `UPDATE tasks SET state=? WHERE id=?`, store.StateTornDown, otherID); err != nil {
					t.Fatal(err)
				}
				if token, err = fixture.db.EnsurePRBodyMarker(ctx, otherID, "", prURL); err != nil {
					t.Fatal(err)
				}
			case "unknown owner":
				if _, err := fixture.db.EnsurePRBodyMarker(ctx, fixture.task.ID, "", "https://github.com/acme/shop/pull/9"); err != nil {
					t.Fatal(err)
				}
				token = strings.Repeat("ab", 32)
			case "own token":
				var err error
				if token, err = fixture.db.EnsurePRBodyMarker(ctx, fixture.task.ID, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("POSSE_TEST_GH_BODY", managedPublishBody("## Summary\n\nEarlier attempt", token))
			openPR, err := json.Marshal([]map[string]string{{"url": prURL, "headRefName": "posse/t1", "headRefOid": fixture.headSHA}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(fixture.ghOpenPRs, openPR, 0o600); err != nil {
				t.Fatal(err)
			}

			code, output, stderr := fixture.run("publish", "Second attempt", "--verify", "go test ./... -> passed")
			calls := readFileForPublishTest(t, fixture.ghLog)
			if scenario == "own token" {
				if code != 0 || !strings.Contains(calls, "pr edit "+prURL) {
					t.Fatalf("own PR was not adopted: code=%d output=%s stderr=%s calls=%s", code, output, stderr, calls)
				}
				return
			}
			if code == 0 || !strings.Contains(output+stderr, "pr_owner_mismatch") {
				t.Fatalf("publish adopted a PR of another Task: code=%d output=%s stderr=%s", code, output, stderr)
			}
			if scenario == "discarded Task owner" && !strings.Contains(output+stderr, "shop t2 (torn-down)") {
				t.Fatalf("refusal does not name the owning Task: %s %s", output, stderr)
			}
			if strings.Contains(calls, "pr edit") || strings.Contains(calls, "pr create") {
				t.Fatalf("refused publish edited or created a PR: %s", calls)
			}
		})
	}
}
