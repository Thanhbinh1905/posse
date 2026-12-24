package app

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

func schemaFailure(err error, home string) error {
	if store.IsBusy(err) {
		return cli.Fail("store_busy", "the store was busy while opening or migrating the database", "Retry the command").WithRetry(true)
	}
	if legacy, ok := errors.AsType[*store.LegacySchemaError](err); ok {
		return cli.Fail("migration_failed", legacy.Error(),
			"Run `posse down` in each running Project; if posse is already replaced, close their panes and end any `posse _daemon` or `posse watch` process",
			"Keep the old folder: rename "+home+" to "+home+".old",
			"Start with an empty one: create "+home+" and copy "+home+".old/preferences/ into it, if present",
			"Install with `curl -fsSL https://raw.githubusercontent.com/Thanhbinh1905/posse/main/install.sh | sh`; `posse update` from v0.34.0 or older cannot finish",
			"Run `posse up` in each Project")
	}
	return err
}

func refusePreBaseline(ctx context.Context, home string) error {
	version, err := store.SchemaVersionAt(ctx, filepath.Join(home, "posse.db"))
	if err == nil && store.PreBaseline(version) {
		err = &store.LegacySchemaError{Version: version}
	}
	return schemaFailure(err, home)
}
