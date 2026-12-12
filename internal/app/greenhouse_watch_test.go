package app

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGreenhouseBinaryIsFoundOutsideTheCallerPATH(t *testing.T) {
	root := t.TempDir()
	bin := filepath.Join(root, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(bin, "greenhouse")
	if err := os.WriteFile(binary, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("PATH", filepath.Join(root, "empty-path"))
	got, err := greenhouseBinary(filepath.Join(root, "posse"))
	if err != nil || got != binary {
		t.Fatalf("greenhouseBinary() = %q, %v; want %q", got, err, binary)
	}
}
