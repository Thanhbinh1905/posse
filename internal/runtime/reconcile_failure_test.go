package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestReconcileErrorMapsTimeoutWithoutDiscardingOtherFailures(t *testing.T) {
	persistent := errors.New("reconcile Task t1: constraint failure")
	timeout := fmt.Errorf("reconcile Task t2: %w", context.DeadlineExceeded)

	got := reconcileError(errors.Join(persistent, timeout))
	if !store.IsBusy(got) || store.IsOnlyBusy(got) {
		t.Fatalf("reconcileError() = %v, want mixed retryable and persistent failures", got)
	}
	if errors.Is(got, context.DeadlineExceeded) {
		t.Fatalf("reconcileError() exposed a raw timeout: %v", got)
	}
	visible := store.WithoutBusy(got)
	if visible == nil || !strings.Contains(visible.Error(), "reconcile Task t1") || strings.Contains(visible.Error(), "t2") {
		t.Fatalf("non-contention failures = %v, want only the attributed t1 failure", visible)
	}

	deferred := reconcileError(timeout)
	if !store.IsOnlyBusy(deferred) || store.WithoutBusy(deferred) != nil {
		t.Fatalf("reconcileError() timeout = %v, want pure retryable deferral", deferred)
	}
}
