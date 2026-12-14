package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func fakeRelease(t *testing.T, checksum string) (*httptest.Server, string) {
	t.Helper()
	var url string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest", "/tags/v0.2.0":
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.2.0", "body": "### Bug Fixes\n* repair", "assets": []any{map[string]string{"name": "posse_0.2.0_linux_amd64.tar.gz", "browser_download_url": url + "/archive"}, map[string]string{"name": "checksums.txt", "browser_download_url": url + "/checksums"}}})
		case "/archive":
			fmt.Fprint(w, "not an archive")
		case "/checksums":
			fmt.Fprintf(w, "%s  posse_0.2.0_linux_amd64.tar.gz\n", checksum)
		default:
			http.NotFound(w, r)
		}
	}))
	url = server.URL
	return server, url
}

func buildReleaseArchive(t *testing.T, tag string) ([]byte, string, []byte, string) {
	t.Helper()
	root := filepath.Clean(filepath.Join("..", ".."))
	binaryPath := filepath.Join(t.TempDir(), "posse-current")
	build := exec.Command("go", "build", "-o", binaryPath, "./cmd/posse")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build current release binary: %v\n%s", err, output)
	}
	binary, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	var archiveBody bytes.Buffer
	gz := gzip.NewWriter(&archiveBody)
	tarball := tar.NewWriter(gz)
	archiveName := fmt.Sprintf("posse_%s_%s_%s.tar.gz", strings.TrimPrefix(tag, "v"), runtime.GOOS, runtime.GOARCH)
	if err := tarball.WriteHeader(&tar.Header{Name: "posse", Mode: 0o755, Size: int64(len(binary)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarball.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tarball.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := archiveBody.Bytes()
	digest := sha256.Sum256(archive)
	return binary, archiveName, archive, fmt.Sprintf("%x", digest)
}

func TestUpdatePreflightAllowsKnownConfigRepair(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	if err := os.WriteFile(path, []byte("[defaults]\nreview = 'on_risk'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	code, output := runCLI(t, service, "_update-preflight")
	if code != 0 {
		t.Fatalf("update preflight blocked the release that can repair config: %d %s", code, output)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "[defaults]\nreview = 'on_risk'\n" {
		t.Fatalf("read-only preflight changed config: %q %v", data, err)
	}
}

func TestUpdatePreflightRefusesLiveNoMistakesPlans(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(*testing.T, *reviewVerdictFixture)
		refused bool
	}{
		{"live no-mistakes delivery", func(t *testing.T, f *reviewVerdictFixture) {
			if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET landing_mode='no-mistakes' WHERE id=?`, f.task.ID); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"live no-mistakes review", func(t *testing.T, f *reviewVerdictFixture) { freezeReviewPolicy(t, f, "no-mistakes", 5) }, true},
		{"merged no-mistakes history", func(t *testing.T, f *reviewVerdictFixture) {
			if _, err := f.db.ExecContext(context.Background(), `UPDATE tasks SET landing_mode='no-mistakes', state='merged' WHERE id=?`, f.task.ID); err != nil {
				t.Fatal(err)
			}
		}, false},
		{"no no-mistakes plan", func(*testing.T, *reviewVerdictFixture) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReviewVerdictFixture(t)
			tc.prepare(t, f)
			// Force overrides idle migrations, never this refusal.
			t.Setenv(store.ForceMigrationEnv, "1")
			code, output := runCLI(t, testService(f.home, nil), "_update-preflight")
			if refused := code != 0; refused != tc.refused {
				t.Fatalf("preflight refused=%v, want %v: %s", refused, tc.refused, output)
			}
			if tc.refused && (!strings.Contains(output, "no_mistakes_tasks_live") || !strings.Contains(output, "shop t1") || !strings.Contains(output, "posse teardown <task> --discard")) {
				t.Fatalf("refusal does not name the live Task and its remedy: %s", output)
			}
		})
	}
}

func TestUpdateRollsBackBinaryWhenSetupFails(t *testing.T) {
	_, archiveName, archive, digest := buildReleaseArchive(t, "v0.15.1")
	var url string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.15.1", "assets": []any{map[string]string{"name": archiveName, "browser_download_url": url + "/archive"}, map[string]string{"name": "checksums.txt", "browser_download_url": url + "/checksums"}}})
		case "/archive":
			_, _ = w.Write(archive)
		case "/checksums":
			fmt.Fprintf(w, "%s  %s\n", digest, archiveName)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	url = server.URL

	root := t.TempDir()
	home := filepath.Join(root, "posse")
	binaryPath := filepath.Join(root, "bin", "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	oldBinary := []byte("installed binary before setup failure")
	if err := os.WriteFile(binaryPath, oldBinary, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSetupManifest(filepath.Join(home, setupManifestName), setupManifest{Binary: binaryPath, Version: "0.15.0"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[defaults]\nreview = 'none'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	service.Version = "0.15.0"
	service.updateURL = url
	path := filepath.Join(root, "empty-path")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path)
	code, output := runCLI(t, service, "update")
	if code != 1 || !strings.Contains(output, "setup_failed") || !strings.Contains(output, "previous binary was restored") {
		t.Fatalf("failed setup did not report rollback: code=%d output=%s", code, output)
	}
	if data, err := os.ReadFile(binaryPath); err != nil || !bytes.Equal(data, oldBinary) {
		t.Fatalf("setup failure did not restore the installed binary: %q %v", data, err)
	}
	leftovers, err := filepath.Glob(filepath.Join(filepath.Dir(binaryPath), ".posse-update-rollback-*"))
	if err != nil || len(leftovers) != 0 {
		t.Fatalf("setup rollback left binary backups %v err=%v", leftovers, err)
	}
}

func TestUpdateAlreadyCurrentPointsToSetup(t *testing.T) {
	server, url := fakeRelease(t, "bad")
	defer server.Close()
	service := testService(t.TempDir(), nil)
	service.Version = "0.2.0"
	service.updateURL = url
	code, output := runCLI(t, service, "update")
	if code != 1 || !strings.Contains(output, "already_current") || !strings.Contains(output, "posse setup") {
		t.Fatalf("already-current update omitted setup recovery: code=%d output=%s", code, output)
	}
}

func waitForFile(timeout time.Duration, path string) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func TestUpdateCheckReadsReleaseWithoutInstalling(t *testing.T) {
	server, url := fakeRelease(t, "bad")
	defer server.Close()
	home := t.TempDir()
	service := testService(home, nil)
	service.Version = "0.1.0"
	service.updateURL = url
	code, output := runCLI(t, service, "update", "--check")
	if code != 0 || !strings.Contains(output, "v0.2.0") || !strings.Contains(output, "0.1.0") || !strings.Contains(output, "repair") {
		t.Fatalf("update --check: %d %s", code, output)
	}
	if _, err := os.Stat(filepath.Join(home, "posse.db")); !os.IsNotExist(err) {
		t.Fatalf("check created database: %v", err)
	}
}

func TestUpdateNeverInstallsInsideLeadTurn(t *testing.T) {
	server, url := fakeRelease(t, strings.Repeat("0", 64))
	defer server.Close()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "demo", home, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p2", "posse:demo:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	userShellUpdatePane(t, service)
	service.Version = "0.1.0"
	service.updateURL = url
	code, output := runCLI(t, service, "update")
	if code != 1 || !strings.Contains(output, "update_from_turn") {
		t.Fatalf("update in Lead turn: %d %s", code, output)
	}
}

func TestUpdateFromUserShellPaneReachesReleaseVerification(t *testing.T) {
	server, url := fakeRelease(t, strings.Repeat("0", 64))
	defer server.Close()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	userShellUpdatePane(t, service)
	service.Version = "0.1.0"
	service.updateURL = url
	code, output := runCLI(t, service, "update")
	if code != 1 || !strings.Contains(output, "checksum_mismatch") {
		t.Fatalf("User shell pane update: %d %s", code, output)
	}
}

func TestUpdateRejectsAgentAndUnverifiedHerdrPanes(t *testing.T) {
	server, url := fakeRelease(t, strings.Repeat("0", 64))
	defer server.Close()
	for _, testCase := range []struct {
		name string
		code string
		set  func(*testing.T, *Service)
	}{
		{"agent pane", "update_from_turn", func(_ *testing.T, service *Service) {
			service.Herdr.(*herdr.Fake).SnapshotValue.Panes[0].Agent = "codex"
		}},
		{"stale pane", "update_pane_unknown", func(_ *testing.T, service *Service) {
			service.Herdr.(*herdr.Fake).SnapshotValue.Panes = nil
		}},
		{"missing pane ID", "update_pane_unknown", func(t *testing.T, _ *Service) {
			t.Setenv("HERDR_PANE_ID", "")
		}},
		{"Herdr unavailable", "update_pane_unknown", func(_ *testing.T, service *Service) {
			service.Herdr.(*herdr.Fake).Errors["session.snapshot"] = fmt.Errorf("server unavailable")
		}},
		{"inherited another pane", "update_pane_unknown", func(t *testing.T, _ *Service) {
			procRoot = fakeProc(t, "/", []string{"HERDR_PANE_ID=w1:p1"})
		}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			service := testService(t.TempDir(), nil)
			userShellUpdatePane(t, service)
			service.Version = "0.1.0"
			service.updateURL = url
			testCase.set(t, service)
			code, output := runCLI(t, service, "update")
			if code != 1 || !strings.Contains(output, testCase.code) {
				t.Fatalf("update from %s: %d %s", testCase.name, code, output)
			}
		})
	}
}

func TestUpdateNeverInstallsInsideWorkerTurn(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "demo", home, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "research", Title: "Check update", State: store.StateSpawning, MergeMode: "local", PaneID: "w1:p2"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	userShellUpdatePane(t, service)
	code, output := runCLI(t, service, "update")
	if code != 1 || !strings.Contains(output, "worker_forbidden") {
		t.Fatalf("update from Worker pane: %d %s", code, output)
	}
}

func TestUpdateCheckWorksInAgentPane(t *testing.T) {
	server, url := fakeRelease(t, "bad")
	defer server.Close()
	service := testService(t.TempDir(), nil)
	userShellUpdatePane(t, service)
	service.Herdr.(*herdr.Fake).SnapshotValue.Panes[0].Agent = "codex"
	service.Version = "0.1.0"
	service.updateURL = url
	code, output := runCLI(t, service, "update", "--check")
	if code != 0 || !strings.Contains(output, "v0.2.0") {
		t.Fatalf("update --check from agent pane: %d %s", code, output)
	}
}

func userShellUpdatePane(t *testing.T, service *Service) {
	t.Helper()
	previousProcRoot := procRoot
	procRoot = t.TempDir()
	t.Cleanup(func() { procRoot = previousProcRoot })
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	fake := herdr.NewFake()
	// Herdr reports agent_status "unknown" for a plain shell pane.
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w1:p2", WorkspaceID: "w1", AgentStatus: "unknown"}}}
	service.Herdr = fake
}

func TestUpdateNoticeOncePerReleaseAndDailyCache(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "v0.2.0"})
	}))
	defer server.Close()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "demo", home, "main")
	if err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	service.Version = "0.1.0"
	service.updateURL = server.URL
	if err := writeUpdateCache(home, updateCache{Checked: time.Now(), Release: githubRelease{Tag: "v0.2.0"}}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, ok := service.availableUpdate(context.Background(), db, &project); !ok {
			t.Fatal("missing update")
		}
	}
	notices, err := db.Notices(context.Background(), project.ID, false)
	if err != nil || len(notices) != 1 || notices[0].Kind != "update_available" || calls != 0 {
		t.Fatalf("notices=%v calls=%d err=%v", notices, calls, err)
	}
}

func TestAvailableUpdateDoesNotFetchWithColdCache(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "v0.2.0"})
	}))
	defer server.Close()
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "demo", home, "main")
	if err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	service.Version = "0.1.0"
	service.updateURL = server.URL
	if _, ok := service.availableUpdate(context.Background(), db, &project); ok {
		t.Fatal("cold cache advertised an update")
	}
	if calls != 0 {
		t.Fatalf("cold cache fetched a release: %d request(s)", calls)
	}
}

func TestUpdateCheckPersistsLatestReleaseForFutureUp(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": "v0.2.0"})
	}))
	defer server.Close()
	service := testService(t.TempDir(), nil)
	service.Version = "0.1.0"
	service.updateURL = server.URL
	if code, output := runCLI(t, service, "update", "--check"); code != 0 {
		t.Fatalf("update --check: %d %s", code, output)
	}
	if release, ok := service.readCachedRelease(); !ok || release.Tag != "v0.2.0" {
		t.Fatalf("latest release was not cached: %#v %t", release, ok)
	}
	ctx := &axi.Context{Context: context.Background(), Out: &bytes.Buffer{}, ErrOut: &bytes.Buffer{}, JSON: true}
	known, err := service.offerUpUpdate(ctx, nil)
	if err != nil || !known || calls != 1 {
		t.Fatalf("future up cache lookup: known=%t calls=%d err=%v", known, calls, err)
	}
}

func TestUpdateRefusesChecksumMismatchBeforeBackupOrInstall(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("fixture archive is linux/amd64")
	}
	server, url := fakeRelease(t, strings.Repeat("0", 64))
	defer server.Close()
	home := t.TempDir()
	service := testService(home, nil)
	service.Version = "0.1.0"
	service.updateURL = url
	code, output := runCLI(t, service, "update")
	if code != 1 || !strings.Contains(output, "checksum_mismatch") {
		t.Fatalf("update mismatch: %d %s", code, output)
	}
	if _, err := os.Stat(filepath.Join(home, "backup")); !os.IsNotExist(err) {
		t.Fatalf("mismatch created backup: %v", err)
	}
}

func TestUpdateFromUserShellPaneBacksUpAndAtomicallyInstallsVerifiedArchive(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("fixture uses a shell executable")
	}
	home := t.TempDir()
	binaryPath := filepath.Join(home, "bin", "posse")
	if err := os.MkdirAll(filepath.Dir(binaryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binaryPath, []byte("old executable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSetupManifest(filepath.Join(home, setupManifestName), setupManifest{Binary: binaryPath, Version: "0.1.0"}); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "demo", home, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:demo:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	script := []byte("#!/bin/sh\ncase \"$1\" in _update-preflight) exit 0;; setup) printf installed > \"$POSSE_HOME/setup-called\";; *) exit 1;; esac\n")
	var contents bytes.Buffer
	gz := gzip.NewWriter(&contents)
	tarball := tar.NewWriter(gz)
	if err := tarball.WriteHeader(&tar.Header{Name: "posse", Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tarball.Write(script); err != nil {
		t.Fatal(err)
	}
	if err := tarball.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := contents.Bytes()
	digest := sha256.Sum256(archive)
	name := fmt.Sprintf("posse_0.2.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	var url string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{"tag_name": "v0.2.0", "assets": []any{map[string]string{"name": name, "browser_download_url": url + "/archive"}, map[string]string{"name": "checksums.txt", "browser_download_url": url + "/checksums"}}})
		case "/archive":
			_, _ = w.Write(archive)
		case "/checksums":
			fmt.Fprintf(w, "%x  %s\n", digest, name)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	url = server.URL
	service := testService(home, nil)
	userShellUpdatePane(t, service)
	service.Version = "0.1.0"
	service.updateURL = url
	code, output := runCLI(t, service, "update")
	if code != 0 {
		t.Fatalf("update: %d %s", code, output)
	}
	if !strings.Contains(output, "Installation and setup completed") || !strings.Contains(output, "restart agent sessions to load updated integrations") || !strings.Contains(output, "posse doctor") {
		t.Fatalf("update omitted integration guidance: %s", output)
	}
	got, err := os.ReadFile(binaryPath)
	if err != nil || !bytes.Equal(got, script) {
		t.Fatalf("installed binary: %v %s", err, got)
	}
	if _, err := os.Stat(filepath.Join(home, "backup", "posse-pre-v0.2.0.db")); err != nil {
		t.Fatalf("missing backup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "setup-called")); err != nil {
		t.Fatalf("setup did not run: %v", err)
	}
}

func TestReadOnlyDatabaseCanVacuumIntoPreUpdateBackup(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = store.OpenReadOnly(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	backup := filepath.Join(home, "pre.db")
	if _, err := db.ExecContext(context.Background(), "VACUUM INTO '"+backup+"'"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Fatal(err)
	}
}

func TestIdleMigrationRefusesLiveTasksUnlessForced(t *testing.T) {
	home := t.TempDir()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "test", home, "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "active", MergeMode: "pr"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	err = db.RefuseLiveMigration(ctx, []int64{42}, false)
	if err == nil || !strings.Contains(err.Error(), "live Tasks") {
		t.Fatalf("migration was not refused: %v", err)
	}
	if err := db.RefuseLiveMigration(ctx, []int64{42}, true); err != nil {
		t.Fatalf("force refused: %v", err)
	}
}
