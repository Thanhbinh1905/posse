package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestRemoveTreesBestEffortContinuesAfterFailure(t *testing.T) {
	root := t.TempDir()
	remaining := filepath.Join(root, "remaining")
	if err := os.Mkdir(remaining, 0o700); err != nil {
		t.Fatal(err)
	}

	err := removeTreesBestEffort([]string{filepath.Join(root, "\x00"), remaining})
	if err == nil {
		t.Fatal("removeTreesBestEffort swallowed the removal error")
	}
	if _, err := os.Stat(remaining); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("later path was not removed after an earlier failure: %v", err)
	}
}
