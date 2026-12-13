package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCurrentWatchExecutableUsesItsSpawnedPathInsteadOfSetupManifest(t *testing.T) {
	home := t.TempDir()
	installed := filepath.Join(t.TempDir(), "manifest-posse")
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(installed, contents, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeSetupManifest(filepath.Join(home, setupManifestName), setupManifest{Binary: installed}); err != nil {
		t.Fatal(err)
	}
	previousVerifier := watchExecutableVerifier
	watchExecutableVerifier = func(string) bool { return true }
	t.Cleanup(func() { watchExecutableVerifier = previousVerifier })

	got, ok := currentWatchExecutable()
	want, wantOK := watchExecutableAt(binary)
	if !ok || !wantOK || got.Device != want.Device || got.Inode != want.Inode || got.Path != want.Path {
		t.Fatalf("current Watch executable = %#v, %t; want spawned binary %#v", got, ok, want)
	}
}

func TestWatchExecutableVersionReadsInjectedVersion(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "posse")
	workingDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-ldflags=-X main.version=watch-version-test", "-o", binary, "./cmd/posse")
	build.Dir = filepath.Clean(filepath.Join(workingDir, "../.."))
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build Posse CLI: %v\n%s", err, output)
	}
	if got := watchExecutableVersion(binary); got != "watch-version-test" {
		t.Fatalf("Watch executable version = %q, want watch-version-test", got)
	}
}
