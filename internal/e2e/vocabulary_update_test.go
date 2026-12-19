//go:build e2e

package e2e

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/app"
)

func TestOfficial014HomeRefusesDirectUpgradeBeforeV033(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("official v0.14.0 release fixture is Linux amd64")
	}
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stableBinaryDir := newFixtureRootAt(t, "/var/tmp", fixturePrefix("official-update-installed-"))
	legacyBinary := downloadOfficialReleaseBinary(t, stableBinaryDir, "v0.14.0")
	home := filepath.Join(f.root, "legacy-release-home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	env := setEnv(f.env, "POSSE_HOME", home)
	if code, output := runReleaseCLI(t, legacyBinary, f.repo, env, "config", "set", "defaults.landing_mode", "pr"); code != 0 {
		t.Fatalf("v0.14.0 could not create its legacy delivery setting: %d %s", code, output)
	}
	command := exec.Command(f.binary, "config", "set", "defaults.delivery", "pr")
	command.Dir, command.Env = f.repo, env
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "update to posse v0.33.0 first") {
		t.Fatalf("current binary did not refuse the official v0.14.0 home: err=%v output=%s", err, output)
	}
}

// runReleaseCLI models a plain User shell. The binary is orphaned from the test
// process before it runs, so a Herdr server or agent above the test (as in a
// Worker pane) is not among its ancestors, as in CI.
func runReleaseCLI(t *testing.T, binary, cwd string, env []string, args ...string) (int, string) {
	t.Helper()
	cli := app.New("", nil).CLI()
	actualArgs, agentOnly, changed := normalizeE2ECLIArgs(cli.Root, args)
	args = actualArgs
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "output")
	command := exec.Command("sh", append([]string{"-c", `( "$@" >"$0" 2>&1 </dev/null; echo $? >"$0.status.tmp"; mv "$0.status.tmp" "$0.status" ) &`, outputPath, binary}, args...)...)
	command.Dir, command.Env = cwd, env
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("launch %s %s: %v\n%s", binary, strings.Join(args, " "), err, output)
	}
	statusPath := outputPath + ".status"
	if !waitForCondition(5*time.Minute, func() bool { _, err := os.Stat(statusPath); return err == nil }) {
		t.Fatalf("%s %s did not finish", binary, strings.Join(args, " "))
	}
	status, err := os.ReadFile(statusPath)
	if err != nil {
		t.Fatal(err)
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(status)))
	if err != nil {
		t.Fatalf("parse exit status %q: %v", status, err)
	}
	output, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if agentOnly && changed {
		output = decodeE2ECLIOutput(t, output)
	}
	return code, string(output)
}

func makeUpdateTestRelease(t *testing.T, binaryPath, tag string) testReleaseAsset {
	t.Helper()
	binary, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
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
	archiveBytes := archive.Bytes()
	checksum := sha256.Sum256(archiveBytes)
	return testReleaseAsset{tag: tag, archive: archiveBytes, archiveName: archiveName, checksum: hex.EncodeToString(checksum[:])}
}

func downloadOfficialReleaseBinary(t *testing.T, root, tag string) string {
	t.Helper()
	asset := downloadOfficialReleaseAsset(t, tag)
	gz, err := gzip.NewReader(bytes.NewReader(asset.archive))
	if err != nil {
		t.Fatalf("open official %s release archive: %v", tag, err)
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read official %s release archive: %v", tag, err)
		}
		if header.Name != "posse" || header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size < 1 || header.Size > 150<<20 {
			t.Fatalf("official %s release binary has invalid size %d", tag, header.Size)
		}
		binary, err := io.ReadAll(io.LimitReader(reader, header.Size))
		if err != nil {
			t.Fatalf("extract official %s release binary: %v", tag, err)
		}
		binaryPath := filepath.Join(root, "release-"+strings.TrimPrefix(tag, "v"), "posse")
		if err := os.MkdirAll(filepath.Dir(binaryPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binaryPath, binary, 0o700); err != nil {
			t.Fatal(err)
		}
		return binaryPath
	}
	t.Fatalf("official %s release archive does not contain posse", tag)
	return ""
}

func downloadOfficialReleaseAsset(t *testing.T, tag string) testReleaseAsset {
	t.Helper()
	assetName := fmt.Sprintf("posse_%s_linux_amd64.tar.gz", strings.TrimPrefix(tag, "v"))
	baseURL := "https://github.com/Thanhbinh1905/posse/releases/download/" + tag + "/"
	client := &http.Client{Timeout: 2 * time.Minute}
	fetch := func(name string, limit int64) []byte {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, baseURL+name, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("User-Agent", "posse-e2e")
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("download official %s release asset %s: %v", tag, name, err)
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("download official %s release asset %s: HTTP %d", tag, name, response.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
		if err != nil || int64(len(data)) > limit {
			t.Fatalf("read official %s release asset %s: %v", tag, name, err)
		}
		return data
	}
	archive := fetch(assetName, 200<<20)
	checksums := fetch("checksums.txt", 2<<20)
	actual := sha256.Sum256(archive)
	verified := false
	for _, line := range strings.Split(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == assetName && strings.EqualFold(fields[0], hex.EncodeToString(actual[:])) {
			verified = true
			break
		}
	}
	if !verified {
		t.Fatalf("official %s release checksum did not match %s", tag, assetName)
	}
	return testReleaseAsset{tag: tag, archive: archive, archiveName: assetName, checksum: hex.EncodeToString(actual[:])}
}
