package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestLegacyWatchRejectsNonAdapterInvocations(t *testing.T) {
	service := testService(t.TempDir(), herdr.NewFake())
	for _, args := range [][]string{
		{}, {"--json"}, {"--json", "--ack", "all"}, {"--poll-only"}, {"--json", "--poll-only"}, {"--json", "--repair"},
		{"--handoff", "--destination", "pi:old"}, {"--json", "--handoff", "--destination", "claude:old"},
		{"--json", "--handoff", "--destination", "pi:old", "--repair"},
		{"--json", "--receipt", "old", "--receipt-outcome", "accepted", "--ack", "all"},
		{"--json", "--handoff", "--destination", "pi:old", "--help"},
	} {
		code, output := runCLI(t, service, append([]string{"lookout"}, args...)...)
		if code != 2 || !strings.Contains(output, "was removed; use posse inbox --wait") {
			t.Fatalf("legacy User invocation %v escaped tombstone: %d %s", args, code, output)
		}
	}
}

func TestHistoricalOrphanSnapshotReusesOrphanRef(t *testing.T) {
	for _, uncommitted := range []bool{false, true} {
		name := "committed"
		if uncommitted {
			name = "uncommitted"
		}
		t.Run(name, func(t *testing.T) {
			f := newPRMergeFixture(t, "pr", store.StateDone)
			defer f.db.Close()
			ctx := context.Background()
			if uncommitted {
				if err := os.WriteFile(filepath.Join(f.worktree, "follow-up.txt"), []byte("saved follow-up\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// Model 0.14 crashing after the snapshot ref write but before RaiseDecision.
			if err := persistOrphanSnapshot(ctx, f.db, f.project, f.task, ""); err != nil {
				t.Fatal(err)
			}
			legacy := f.task.Branch + "-leftover"
			gitTest(t, f.repo, "branch", "-m", f.task.Branch+"-orphan", legacy)
			if _, err := f.db.ExecContext(ctx, `DELETE FROM decisions WHERE task_id=?`, f.task.ID); err != nil {
				t.Fatal(err)
			}
			before := gitTest(t, f.repo, "rev-parse", "refs/heads/"+legacy)
			for i := 0; i < 2; i++ {
				var err error
				if uncommitted {
					err = persistOrphanSnapshot(ctx, f.db, f.project, f.task, "")
				} else {
					err = snapshotUnmergedMemberWork(ctx, f.db, f.project, f.task, "")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := gitOutput(ctx, f.repo, "rev-parse", "--verify", "refs/heads/"+f.task.Branch+"-orphan"); err == nil {
				t.Fatal("retry created a duplicate -orphan branch beside historical -leftover")
			}
			if after := gitTest(t, f.repo, "rev-parse", "refs/heads/"+legacy); after != before {
				t.Fatal("retry changed saved historical work")
			}
			decisions, err := f.db.Decisions(ctx, f.project.ID, true)
			if err != nil || len(decisions) != 1 || decisions[0].Origin != "orphan:"+legacy {
				t.Fatalf("retry did not reuse one historical Orphan: %#v %v", decisions, err)
			}
			if err := os.WriteFile(filepath.Join(f.worktree, "another.txt"), []byte("different work"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := persistOrphanSnapshot(ctx, f.db, f.project, f.task, ""); err == nil || !strings.Contains(err.Error(), "different content") {
				t.Fatalf("retry overwrote historical work instead of failing closed: %v", err)
			}
			if after := gitTest(t, f.repo, "rev-parse", "refs/heads/"+legacy); after != before {
				t.Fatal("conflicting retry changed the historical snapshot")
			}
		})
	}
}
