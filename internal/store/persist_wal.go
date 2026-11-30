package store

import (
	"context"
	"errors"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// Every connection keeps the WAL and shared-memory files when it closes. A
// confined Worker's Landlock rules bind those files by inode; deleting and
// recreating them would cut the Worker off from the database. The WAL is
// truncated instead, so stale frames are never read over a replaced posse.db.
func init() {
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		if _, err := conn.ExecContext(context.Background(), "PRAGMA journal_size_limit=0", nil); err != nil {
			return err
		}
		control, ok := conn.(sqlite.FileControl)
		if !ok {
			return nil
		}
		_, err := control.FileControlPersistWAL("main", 1)
		var sqliteErr *sqlite.Error
		if errors.As(err, &sqliteErr) && sqliteErr.Code() == sqlite3.SQLITE_NOTFOUND {
			// An in-memory database has no WAL file.
			return nil
		}
		return err
	})
}
