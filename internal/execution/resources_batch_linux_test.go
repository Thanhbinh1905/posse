//go:build linux

package execution

import (
	"context"
	"errors"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestAcquireAllIsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	db, project, other := resourceDB(t)
	repo := initResourceGitRepo(t)
	manager := NewManager(db)
	blocker, err := manager.AcquireGitRef(ctx, repo, "refs/heads/main", store.ResourceLeaseRequest{OwnerProjectID: other.ID, Owner: "blocker", SourceKey: "blocker"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = manager.AcquireAll(ctx, []LeaseRequest{
		{Path: repo, Request: store.ResourceLeaseRequest{OwnerProjectID: project.ID, Owner: "sync", SourceKey: "s:path"}},
		{Repository: repo, Ref: "refs/heads/main", Request: store.ResourceLeaseRequest{OwnerProjectID: project.ID, Owner: "sync", SourceKey: "s:local"}},
	})
	var conflict *store.ResourceLeaseConflict
	if !errors.As(err, &conflict) || conflict.Lease.Owner != "blocker" {
		t.Fatalf("AcquireAll error = %v, want conflict naming blocker", err)
	}
	if held, err := db.ResourceLeases(ctx, project.ID); err != nil || len(held) != 0 {
		t.Fatalf("partial leases after refused AcquireAll = %v, %v; want none", held, err)
	}
	if err := manager.Release(ctx, blocker); err != nil {
		t.Fatal(err)
	}
}
