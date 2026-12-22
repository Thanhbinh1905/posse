package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
	dbgen "github.com/thanhbinh1905/posse/internal/store/sqlc"
)

func OpenReadOnly(home string) (*DB, error) {
	if home == "" {
		return nil, fmt.Errorf("POSSE_HOME is empty")
	}
	path := filepath.Join(home, "posse.db")
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	fileURL := (&url.URL{Scheme: "file", Path: path}).String()
	database, err := sql.Open("sqlite", fileURL+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, err
	}
	database.SetMaxOpenConns(1)
	database.SetMaxIdleConns(1)
	if err := database.Ping(); err != nil {
		_ = database.Close()
		return nil, err
	}
	return &DB{DB: database, Path: path, queries: dbgen.New(database)}, nil
}

// ConfinedHome reports whether this process runs under a Worker confinement
// policy that keeps home read-only apart from its database files.
func ConfinedHome(home string) bool {
	marker := os.Getenv(confine.MarkerEnv)
	if marker == "" || home == "" {
		return false
	}
	return resolvedPath(marker) == resolvedPath(home)
}

func resolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// Compact returns free pages to the file system once they are more than 16 MB
// and a quarter of the file. A hook waits 1 s for the write lock, which VACUUM
// holds. So quick_check first reads the file into the page cache without that
// lock: VACUUM of a 340 MB database on a cold spinning disk then holds it for
// less than 0.5 s. VACUUM is one transaction, so an interrupted run changes
// nothing and can run again.
func (db *DB) Compact(ctx context.Context) error {
	var due bool
	if err := db.QueryRowContext(ctx, `SELECT freelist_count*page_size > 16<<20 AND freelist_count*4 > page_count
		FROM pragma_freelist_count, pragma_page_count, pragma_page_size`).Scan(&due); err != nil || !due {
		return err
	}
	var check string
	if err := db.QueryRowContext(ctx, "PRAGMA quick_check(1)").Scan(&check); err != nil || check != "ok" {
		return errors.Join(err, fmt.Errorf("database check: %s", check))
	}
	if _, err := db.ExecContext(ctx, "VACUUM"); err != nil {
		return err
	}
	// The file shrinks in the first checkpoint during which no other process
	// writes. A passive checkpoint does not block writers.
	for range 100 {
		var size int64
		if err := db.QueryRowContext(ctx, `SELECT page_count*page_size FROM pragma_page_count, pragma_page_size`).Scan(&size); err != nil {
			return err
		}
		if info, err := os.Stat(db.Path); err != nil || info.Size() <= size {
			return err
		}
		if _, err := db.ExecContext(ctx, "PRAGMA wal_checkpoint"); err != nil {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

func (db *DB) BackupDaily(now time.Time) error {
	directory := filepath.Join(filepath.Dir(db.Path), "backup")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return err
	}
	backup := filepath.Join(directory, "posse-"+now.Format("2006-01-02")+".db")
	if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
		lockPath := filepath.Join(directory, ".backup.lock")
		lock, lockErr := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if errors.Is(lockErr, os.ErrExist) {
			if info, statErr := os.Stat(lockPath); statErr == nil && now.Sub(info.ModTime()) > time.Hour {
				if removeErr := os.Remove(lockPath); removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
					lock, lockErr = os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				}
			}
			if errors.Is(lockErr, os.ErrExist) {
				return nil
			}
		}
		if lockErr != nil {
			return lockErr
		}
		_ = lock.Close()
		defer os.Remove(lockPath)
		if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
			quoted := strings.ReplaceAll(backup, "'", "''")
			if _, err := db.ExecContext(context.Background(), "VACUUM INTO '"+quoted+"'"); err != nil {
				_ = os.Remove(backup)
				return fmt.Errorf("create daily database backup: %w", err)
			}
			if err := os.Chmod(backup, 0o600); err != nil {
				return err
			}
		}
	} else if err != nil {
		return err
	}
	entries, err := filepath.Glob(filepath.Join(directory, "posse-[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9].db"))
	if err != nil {
		return err
	}
	sort.Sort(sort.Reverse(sort.StringSlice(entries)))
	if len(entries) > 7 {
		for _, stale := range entries[7:] {
			if err := os.Remove(stale); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}
