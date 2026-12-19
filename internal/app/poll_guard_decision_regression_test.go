package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
)

func TestConcurrentWatchsClaimOnePRPollPerInterval(t *testing.T) {
	f := newPRMergeFixture(t, "pr", stateDone)
	defer f.db.Close()
	ctx := context.Background()
	if err := f.db.UpdateTaskMerge(ctx, f.task.ID, "https://github.com/acme/shop/pull/17", ""); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile(filepath.Join(f.bin, "gh"))
	if err != nil {
		t.Fatal(err)
	}
	slow := strings.Replace(string(script), "case \"$1 $2\" in", "sleep 1\ncase \"$1 $2\" in", 1)
	if err := os.WriteFile(filepath.Join(f.bin, "gh"), []byte(slow), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(f.home, f.project.Name)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.PRPoll != "2m" {
		t.Fatalf("unexpected default pr_poll: %s", cfg.Defaults.PRPoll)
	}
	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			results <- f.service.pollProjectPullRequests(ctx, f.db, f.project, cfg, false)
		}()
	}
	close(start)
	for range 2 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	log, err := os.ReadFile(f.ghLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(log), "api graphql"); got != 1 {
		t.Fatalf("two watches made %d GraphQL calls within default 2m interval", got)
	}
}
