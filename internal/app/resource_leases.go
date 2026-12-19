package app

import (
	"errors"
	"fmt"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

func resourceConflictReason(err error) (string, bool) {
	var conflict *store.ResourceLeaseConflict
	if !errors.As(err, &conflict) {
		return "", false
	}
	return fmt.Sprintf("%s lease held by %s at %s", conflict.Lease.ResourceType, conflict.Lease.Owner, conflict.Lease.Scope()), true
}

func resourceLeaseError(err error) error {
	var conflict *store.ResourceLeaseConflict
	if errors.As(err, &conflict) {
		return axi.Failure("resource_conflict", "resource scope is already leased by "+conflict.Lease.Owner, true,
			conflict.Lease.ResourceType+" scope: "+conflict.Lease.Scope(),
			"Wait for the recorded owner to finish or recover its custody before retrying")
	}
	return err
}
