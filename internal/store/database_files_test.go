package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestOpenSurvivesDailyBackupFailure(t *testing.T) {
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "backup"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := Open(home)
	if err != nil {
		t.Fatalf("Open failed because the optional daily backup failed: %v", err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM projects").Scan(&count); err != nil {
		t.Fatalf("opened database is not usable: %v", err)
	}
}

func TestBackupDailyReclaimsStaleLock(t *testing.T) {
	home := t.TempDir()
	db, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	backupDir := filepath.Join(home, "backup")
	lockPath := filepath.Join(backupDir, ".backup.lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-time.Hour)
	if err := os.Chtimes(lockPath, stale, stale); err != nil {
		t.Fatal(err)
	}
	nextDay := time.Now().Add(24 * time.Hour)
	if err := db.BackupDaily(nextDay); err != nil {
		t.Fatal(err)
	}
	backupPath := filepath.Join(backupDir, "posse-"+nextDay.Format("2006-01-02")+".db")
	if info, err := os.Stat(backupPath); err != nil || info.Size() == 0 {
		t.Fatalf("stale lock prevented backup creation: %#v, %v", info, err)
	}
}
