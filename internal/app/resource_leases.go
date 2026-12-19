package app

import (
	"errors"
	"fmt"

	"github.com/thanhbinh1905/posse/internal/store"
)

func resourceConflictReason(err error) (string, bool) {
	var conflict *store.ResourceLeaseConflict
	if !errors.As(err, &conflict) {
		return "", false
	}
	return fmt.Sprintf("%s lease held by %s at %s", conflict.Lease.ResourceType, conflict.Lease.Owner, conflict.Lease.Scope()), true
}
