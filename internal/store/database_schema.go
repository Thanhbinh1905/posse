package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
)

func PreBaseline(version int64) bool {
	return version > 0 && version < baselineMigrationVersion
}

func SchemaVersionAt(ctx context.Context, path string) (int64, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	database, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String()+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return 0, err
	}
	defer database.Close()
	return (&DB{DB: database}).SchemaVersion(ctx)
}
