package store

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A confined Worker's Landlock rules bind posse.db-wal and posse.db-shm by
// inode, so closing the last connection must keep both files.
func TestClosingLastConnectionKeepsWALAndSharedMemoryFiles(t *testing.T) {
	home := t.TempDir()
	db, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	inodes := map[string]uint64{}
	for _, name := range []string{"posse.db-wal", "posse.db-shm"} {
		info, err := os.Stat(filepath.Join(home, name))
		if err != nil {
			t.Fatal(err)
		}
		inodes[name] = info.Sys().(*syscall.Stat_t).Ino
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for name, inode := range inodes {
		info, err := os.Stat(filepath.Join(home, name))
		if err != nil {
			t.Fatalf("%s after the last connection closed: %v", name, err)
		}
		if got := info.Sys().(*syscall.Stat_t).Ino; got != inode {
			t.Fatalf("%s inode = %d, want %d", name, got, inode)
		}
	}
}

// Stale WAL frames left after close would be read back over a replaced
// posse.db, hiding a corrupt or restored database.
func TestClosingLastConnectionEmptiesWAL(t *testing.T) {
	home := t.TempDir()
	db, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateProject(context.Background(), "shop", t.TempDir(), "main"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(home, "posse.db-wal"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("posse.db-wal holds %d bytes after the last connection closed, want 0", info.Size())
	}
}
