package app

import (
	"errors"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

func schemaFailure(err error) error {
	if store.IsBusy(err) {
		return cli.Fail("store_busy", "the store was busy while opening or migrating the database", "Retry the command").WithRetry(true)
	}
	if legacy, ok := errors.AsType[*store.LegacySchemaError](err); ok {
		return cli.Fail("migration_failed", legacy.Error(),
			"Restore the archived database from <home>/archive/posse-<timestamp>.db and use the previous binary from posse.prev; see section 9 Rollback")
	}
	return err
}
