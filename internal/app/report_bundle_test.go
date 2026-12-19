package app

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestReportBundleDigestCoversExactReportAndAttachmentBytes(t *testing.T) {
	home := t.TempDir()
	project := store.Project{Name: "shop"}
	task := store.Task{Seq: 1}
	root := filepath.Join(home, "projects", project.Name, "tasks", "t1")
	for path, contents := range map[string]string{
		"report.md":        "Final Report\n",
		"evidence/data.md": "Supporting evidence\n",
		"brief.md":         "not part of the Report bundle\n",
	} {
		fullPath := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest, encoded, err := buildReportBundleManifest(root, task)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Files) != 2 || manifest.Files[0].Path != "evidence/data.md" || manifest.Files[1].Path != "report.md" {
		t.Fatalf("manifest files = %#v", manifest.Files)
	}
	manifestPath := filepath.Join(root, reportBundleManifestName)
	if err := os.WriteFile(manifestPath, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	task.ReportDigest = reportDigest(encoded)
	task.ReportManifestJSON = string(encoded)
	if err := verifyReportBundle(home, project, task); err != nil {
		t.Fatalf("verify unchanged Report bundle: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "evidence", "data.md")); err != nil {
		t.Fatal(err)
	}
	if err := verifyReportBundle(home, project, task); err == nil || !strings.Contains(err.Error(), `report attachment "evidence/data.md" is missing`) {
		t.Fatalf("missing attachment verification = %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "evidence", "data.md"), []byte("changed evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyReportBundle(home, project, task); err == nil || !strings.Contains(err.Error(), "changed after Teardown") {
		t.Fatalf("changed attachment verification = %v", err)
	}
	if err := os.Remove(filepath.Join(root, "evidence", "data.md")); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.md")
	if err := os.WriteFile(outside, []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "evidence", "data.md")); err != nil {
		t.Fatal(err)
	}
	if err := verifyReportBundle(home, project, task); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("escaping symlink verification = %v", err)
	}
}

func TestExplicitReportAttachmentRejectsMissingAndEscapingPaths(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(t.TempDir(), "posse")
	project := store.Project{Name: "shop"}
	task := store.Task{Seq: 1, WorktreePath: root}
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, "missing.txt"); err == nil {
		t.Fatal("missing explicit attachment was accepted")
	}
	outside := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(outside, []byte("outside\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if err := saveExplicitAttachment(task, home, project, "escape.txt"); err == nil || !strings.Contains(err.Error(), "stay inside the Worker's worktree") {
		t.Fatalf("escaping explicit attachment error = %v", err)
	}
}

func TestReportBundleDigestIsSHA256OfManifest(t *testing.T) {
	value := []byte(`{"version":1}`)
	want := sha256.Sum256(value)
	if got := reportDigest(value); got != hex.EncodeToString(want[:]) {
		t.Fatalf("Report digest = %q, want %x", got, want)
	}
}
