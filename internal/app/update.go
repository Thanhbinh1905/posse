package app

import (
	"archive/tar"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/atomicfile"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/store"
)

const releaseAPI = "https://api.github.com/repos/Thanhbinh1905/posse/releases"
const updateInstallHelp = "Run `posse update` from a live User shell pane or a terminal outside Herdr"

var releaseVersion = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

type githubRelease struct {
	Tag    string `json:"tag_name"`
	Body   string `json:"body"`
	Assets []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
	} `json:"assets"`
}

type githubCommitComparison struct {
	Status string `json:"status"`
}

type updateCache struct {
	Checked  time.Time     `json:"checked"`
	Release  githubRelease `json:"release"`
	Declined string        `json:"declined,omitempty"`
}

type updateConfigRepair struct {
	Key     string   `json:"key"`
	Message string   `json:"message"`
	Help    []string `json:"help"`
}

func (s *Service) releaseClient() *http.Client {
	if s.updateClient != nil {
		return s.updateClient
	}
	return &http.Client{Timeout: 8 * time.Second}
}
func (s *Service) releaseEndpoint() string {
	return cmp.Or(s.updateURL, releaseAPI)
}
func (s *Service) getGitHub(ctx context.Context, endpoint, what string, target any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "posse-update")
	resp, err := s.releaseClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", what, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(target)
}
func (s *Service) fetchRelease(ctx context.Context, tag string) (githubRelease, error) {
	endpoint := s.releaseEndpoint() + "/latest"
	if tag != "" {
		endpoint = s.releaseEndpoint() + "/tags/" + tag
	}
	var release githubRelease
	if err := s.getGitHub(ctx, endpoint, "GitHub release", &release); err != nil {
		return release, err
	}
	if !releaseVersion.MatchString(release.Tag) || tag != "" && tag != release.Tag {
		return release, fmt.Errorf("invalid release tag %q", release.Tag)
	}
	return release, nil
}
func (s *Service) currentVersion() string {
	if s.Version != "" {
		return s.Version
	}
	return "dev"
}

func (s *Service) compareReleaseToBuild(ctx context.Context, tag string) (string, error) {
	if s.BuildRevision == "" {
		return "", fmt.Errorf("dev build commit is unavailable")
	}
	endpoint := strings.TrimSuffix(s.releaseEndpoint(), "/releases") + "/compare/" + s.BuildRevision + "..." + tag +
		// Page 2 omits the file patches, which can exceed getGitHub's limit.
		"?per_page=1&page=2"
	var comparison githubCommitComparison
	if err := s.getGitHub(ctx, endpoint, "GitHub commit comparison", &comparison); err != nil {
		return "", err
	}
	return comparison.Status, nil
}
func (s *Service) readUpdateCache() (updateCache, bool) {
	home, err := s.homePath()
	if err != nil {
		return updateCache{}, false
	}
	data, _ := os.ReadFile(filepath.Join(home, "update-check.json"))
	var cache updateCache
	if json.Unmarshal(data, &cache) != nil {
		return updateCache{}, false
	}
	return cache, cache.Release.Tag != "" && time.Since(cache.Checked) >= 0
}

func (s *Service) readCachedRelease() (githubRelease, bool) {
	cache, ok := s.readUpdateCache()
	return cache.Release, ok && time.Since(cache.Checked) >= 0 && time.Since(cache.Checked) < 24*time.Hour
}

func (s *Service) refreshUpdateCache(ctx context.Context) error {
	home, err := s.homePath()
	if err != nil {
		return err
	}
	cache, ok := s.readUpdateCache()
	if ok && time.Since(cache.Checked) >= 0 && time.Since(cache.Checked) < 24*time.Hour {
		return nil
	}
	if time.Since(s.updateCheckAttempt) < 24*time.Hour {
		return nil
	}
	s.updateCheckAttempt = time.Now()
	release, err := s.fetchRelease(ctx, "")
	if err != nil {
		return err
	}
	cache, _ = s.readUpdateCache()
	cache.Checked, cache.Release = time.Now(), release
	return writeUpdateCache(home, cache)
}

func writeUpdateCache(home string, cache updateCache) error {
	data, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(home, "update-check.json"), data, 0o600)
}
func newerVersion(current, latest string) bool {
	if current == "dev" || !releaseVersion.MatchString(latest) {
		return false
	}
	if !releaseVersion.MatchString(current) {
		current = "v" + current
	}
	if !releaseVersion.MatchString(current) {
		return false
	}
	var a, b, c, x, y, z int
	fmt.Sscanf(current, "v%d.%d.%d", &a, &b, &c)
	fmt.Sscanf(latest, "v%d.%d.%d", &x, &y, &z)
	return x > a || x == a && (y > b || y == b && z > c)
}
func (s *Service) update(ctx *axi.Context, args []string) error {
	if len(args) > 0 && args[0] == "--integrations" {
		return s.setup(ctx, args[1:])
	}
	parsed, err := parseArgs("update", args, map[string]flagSpec{"check": {boolean: true}, "version": {}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) > 0 {
		return axi.Usage("update takes no positional arguments")
	}
	tag := parsed.Flags["version"]
	if tag != "" && !releaseVersion.MatchString(tag) {
		return axi.Usage("--version must be vX.Y.Z")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	if !parsed.Bool("check") {
		if err := s.requireUserUpdateCaller(ctx.Context, home); err != nil {
			return err
		}
	}
	release, err := s.fetchRelease(ctx.Context, tag)
	if err != nil {
		return cli.Fail("update_failed", err.Error(), "Retry when GitHub is reachable").WithRetry(true)
	}
	if parsed.Bool("check") {
		if tag == "" {
			cache, _ := s.readUpdateCache()
			cache.Checked, cache.Release = time.Now(), release
			if err := writeUpdateCache(home, cache); err != nil {
				return cli.Fail("update_failed", "could not save the release check: "+err.Error(), "Retry `posse update --check`").WithRetry(true)
			}
		}
		if ctx.Human {
			return renderUpdateCheckHuman(ctx, s.currentVersion(), release.Tag)
		}
		return ctx.Print(axi.Object{{Key: "update", Value: axi.Row{{Key: "current", Value: s.currentVersion()}, {Key: "latest", Value: release.Tag}}}, {Key: "changelog", Value: release.Body}, {Key: "help", Value: []any{updateInstallHelp}}})
	}
	devBuild := s.currentVersion() == "dev"
	if devBuild {
		status, err := s.compareReleaseToBuild(ctx.Context, release.Tag)
		if err != nil {
			return cli.Fail("update_failed", "could not verify the release commit: "+err.Error(), "Retry `posse update` when GitHub is reachable").WithRetry(true)
		}
		// "behind" means the build descends from the release.
		if status == "behind" && tag == "" {
			message := fmt.Sprintf("dev build %.12s is newer than the latest release %s; nothing to install", s.BuildRevision, release.Tag)
			if ctx.Human {
				_, err = fmt.Fprintln(ctx.Out, message)
				return err
			}
			return ctx.PrintWithoutHelp(axi.Object{{Key: "update", Value: message}})
		}
		if status != "identical" && status != "ahead" {
			message := fmt.Sprintf("release %s does not include dev build commit %s", release.Tag, s.BuildRevision)
			if status == "behind" {
				message += "; this build is newer than the release"
			}
			return cli.Fail("update_failed", message, "Choose a release built from this commit or a later commit")
		}
	}
	if tag == "" && !devBuild && !newerVersion(s.currentVersion(), release.Tag) {
		return cli.Fail("update_failed", "no newer release is available", "Run `posse update --integrations` to finish or repair integration setup", "Use `posse update --version vX.Y.Z` to select a release")
	}
	var installed updateInstallResult
	if err := s.installRelease(ctx.Context, release, &installed); err != nil {
		return err
	}
	result := axi.Object{{Key: "installed", Value: release.Tag}, {Key: "binary", Value: installed.binary}, {Key: "backup", Value: installed.backup}, {Key: "help", Value: []any{"Installation and setup completed; restart agent sessions to load updated integrations", "Run `posse update --integrations --check` to verify the installed setup"}}}
	if installed.backupWarning != "" {
		result = append(result, axi.Field{Key: "binary_backup_warning", Value: installed.backupWarning})
	}
	if ctx.Human {
		return renderUpdateInstalledHuman(ctx, s.currentVersion(), release.Tag, installed.binary, installed.backupWarning)
	}
	return ctx.Print(result)
}

func (s *Service) requireUserUpdateCaller(ctx context.Context, home string) error {
	if os.Getenv(workerHomeEnv) != "" || s.workerCaller(ctx, home) {
		return cli.Fail("lead_only", "a Worker cannot update its own posse home")
	}
	if err := refusePreBaseline(ctx, home); err != nil || s.herdrContext == nil || !s.herdrContext() {
		return err
	}
	inheritedPane := os.Getenv("HERDR_PANE_ID")
	if inheritedPane == "" {
		return cli.Fail("update_failed", "posse cannot identify this Herdr pane", updateInstallHelp)
	}
	for _, ancestor := range processAncestors(procRoot, os.Getpid()) {
		if inherited := ancestor.env["HERDR_PANE_ID"]; inherited != "" && inherited != inheritedPane {
			return cli.Fail("update_failed", "this process inherited a different Herdr pane", updateInstallHelp)
		}
	}
	paneID := s.callerPane(ctx)
	db, err := store.OpenReadOnly(home)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cli.Fail("update_failed", "posse cannot verify the pane's role", updateInstallHelp)
	}
	if db != nil {
		defer db.Close()
		if _, err := s.taskByPane(ctx, db, paneID); err == nil {
			return cli.Fail("update_failed", "a Worker pane cannot install a Posse update", updateInstallHelp)
		} else if !store.IsNotFound(err) {
			return cli.Fail("update_failed", "posse cannot verify the pane's role", updateInstallHelp)
		}
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return cli.Fail("update_failed", "posse cannot inspect this Herdr pane", updateInstallHelp)
	}
	for _, pane := range snapshot.Panes {
		if pane.PaneID != paneID {
			continue
		}
		// Herdr sets agent_status to "unknown" on plain shell panes, so only
		// a detected agent marks an agent pane.
		if hasLiveAgent(pane) {
			return cli.Fail("update_failed", "an agent pane cannot install a Posse update", updateInstallHelp)
		}
		return nil
	}
	return cli.Fail("update_failed", "this Herdr pane no longer exists", updateInstallHelp)
}

// installRelease is called only after explicit consent, either by `update` or
// by an interactive shell's `up` prompt.
type updateInstallResult struct {
	binary, backup string
	backupWarning  string
}

func (s *Service) installRelease(ctx context.Context, release githubRelease, installed *updateInstallResult) error {
	home, err := s.homePath()
	if err != nil {
		return err
	}
	if err := s.requireUserUpdateCaller(ctx, home); err != nil {
		return err
	}
	manifest, found, err := readSetupManifest(filepath.Join(home, setupManifestName))
	if err != nil {
		return err
	}
	destination := ""
	if found {
		destination = manifest.Binary
	}
	if destination == "" {
		destination, err = os.Executable()
		if err != nil {
			return err
		}
	}
	destination, err = filepath.EvalSymlinks(destination)
	if err != nil {
		return err
	}
	archiveName := fmt.Sprintf("posse_%s_%s_%s.tar.gz", strings.TrimPrefix(release.Tag, "v"), runtime.GOOS, runtime.GOARCH)
	archiveURL, checksumsURL := "", ""
	for _, asset := range release.Assets {
		if asset.Name == archiveName {
			archiveURL = asset.URL
		}
		if asset.Name == "checksums.txt" {
			checksumsURL = asset.URL
		}
	}
	if archiveURL == "" || checksumsURL == "" {
		return cli.Fail("update_failed", "release lacks archive or checksums.txt for this platform")
	}
	archive, err := s.downloadAsset(ctx, archiveURL, 200<<20)
	if err != nil {
		return err
	}
	checksums, err := s.downloadAsset(ctx, checksumsURL, 2<<20)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(archive)
	verified := false
	for _, line := range strings.Split(string(checksums), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == archiveName {
			verified = strings.EqualFold(fields[0], hex.EncodeToString(sum[:]))
			break
		}
	}
	if !verified {
		return cli.Fail("update_failed", "release archive SHA-256 does not match checksums.txt", "Do not install this archive")
	}
	binary, err := extractPosse(archive)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(destination), ".posse-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	if err := temp.Chmod(0o755); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(binary); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	// The downloaded binary checks the configuration it will read.
	preflight := exec.CommandContext(ctx, temp.Name(), "_update-preflight")
	preflight.Env = append(os.Environ(), "POSSE_HOME="+home)
	preflightOutput, err := preflight.CombinedOutput()
	if err != nil {
		var failure cli.Error
		if decodeCLIOutputInto(preflightOutput, &failure) == nil && failure.Code != "" {
			return cli.Fail("migration_failed", failure.Message, failure.Help...).WithRetry(failure.Retryable)
		}
		return cli.Fail("migration_failed", strings.TrimSpace(string(preflightOutput)), "Fix the reported problem and retry `posse update`")
	}
	var preflightResult struct {
		ConfigRepair *updateConfigRepair `json:"config_repair"`
	}
	if len(bytes.TrimSpace(preflightOutput)) > 0 {
		if err := decodeCLIOutputInto(preflightOutput, &preflightResult); err != nil {
			return cli.Fail("update_failed", "target binary returned an invalid preflight result: "+strings.TrimSpace(string(preflightOutput)))
		}
	}
	backup := ""
	schemaVersion := int64(0)
	db, dbErr := store.OpenReadOnly(home)
	if dbErr == nil {
		schemaVersion, err = db.SchemaVersion(ctx)
		if err != nil {
			db.Close()
			return err
		}
		backup = filepath.Join(home, "backup", "posse-pre-"+release.Tag+".db")
		if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
			db.Close()
			return err
		}
		// Never overwrite an earlier pre-update backup for the same version.
		if _, err := os.Stat(backup); errors.Is(err, os.ErrNotExist) {
			quoted := strings.ReplaceAll(backup, "'", "''")
			if _, err := db.ExecContext(ctx, "VACUUM INTO '"+quoted+"'"); err != nil {
				db.Close()
				_ = os.Remove(backup)
				return fmt.Errorf("backup database: %w", err)
			}
			if err := os.Chmod(backup, 0o600); err != nil {
				db.Close()
				return err
			}
		} else if err != nil {
			db.Close()
			return err
		}
		if err := db.Close(); err != nil {
			return err
		}
	} else if !errors.Is(dbErr, os.ErrNotExist) {
		return dbErr
	}
	binaryBackup := ""
	if preflightResult.ConfigRepair == nil {
		binaryBackup, err = backupExecutable(destination)
		if err != nil {
			return fmt.Errorf("backup installed binary: %w", err)
		}
	}
	// Setup, run below with the new binary, starts the daemon again.
	if err := daemon.Stop(ctx, home); err != nil {
		_ = os.Remove(binaryBackup)
		return cli.Fail("update_failed", err.Error(), "Retry the update").WithRetry(true)
	}
	if err := os.Rename(temp.Name(), destination); err != nil {
		if binaryBackup != "" {
			_ = os.Remove(binaryBackup)
		}
		return fmt.Errorf("install binary: %w", err)
	}
	installed.binary, installed.backup = destination, backup
	if preflightResult.ConfigRepair != nil {
		repair := preflightResult.ConfigRepair
		return cli.Fail("config_invalid", fmt.Sprintf("installed %s; setup was skipped until configuration is repaired: %s", release.Tag, repair.Message), repair.Help...)
	}
	output, err := s.runUpdateSetup(ctx, destination, home)
	if err != nil {
		var failure cli.Error
		if decodeCLIOutputInto(output, &failure) == nil && failure.Code == "config_invalid" {
			if _, repairable := configRepairForError(config.ValidateAll(home)); repairable {
				help := append([]string(nil), failure.Help...)
				if err := os.Remove(binaryBackup); err != nil && !errors.Is(err, os.ErrNotExist) {
					help = append(help, "Previous binary backup remains at "+binaryBackup+": "+err.Error())
				}
				return cli.Fail("config_invalid", fmt.Sprintf("installed %s; setup could not complete until configuration is repaired: %s", release.Tag, failure.Message), help...)
			}
		}
		afterSchemaVersion, stateErr := store.SchemaVersionAt(ctx, filepath.Join(home, "posse.db"))
		if stateErr != nil || afterSchemaVersion != schemaVersion {
			help := []string{"Resolve the setup failure and run `posse update --integrations` to retry with the installed binary"}
			if removeErr := os.Remove(binaryBackup); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
				help = append(help, "Previous binary backup remains at "+binaryBackup+": "+removeErr.Error())
			}
			message := "setup failed; database migration state changed, so the new binary remains installed"
			if stateErr != nil {
				message = "setup failed; database migration state could not be verified, so the new binary remains installed: " + stateErr.Error()
			}
			return cli.Fail("setup_failed", fmt.Sprintf("%s: %s", message, strings.TrimSpace(string(output))), help...)
		}
		if rollbackErr := os.Rename(binaryBackup, destination); rollbackErr != nil {
			return cli.Fail("setup_failed", fmt.Sprintf("setup failed and the previous binary could not be restored: %s", strings.TrimSpace(string(output))), "Restore the previous binary from "+binaryBackup, rollbackErr.Error())
		}
		installed.binary, installed.backup = "", ""
		return cli.Fail("setup_failed", fmt.Sprintf("setup failed before any database migrations were written; the previous binary was restored: %s", strings.TrimSpace(string(output))), "Resolve the setup failure and retry `posse update`")
	}
	if err := os.Remove(binaryBackup); err != nil && !errors.Is(err, os.ErrNotExist) {
		installed.backupWarning = "could not remove previous binary backup " + binaryBackup + ": " + err.Error()
	}
	return nil
}
func decodeCLIOutputInto(output []byte, target any) error {
	value, err := axi.DecodeCLIOutput(string(output))
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(encoded, target)
}

func (s *Service) runUpdateSetup(ctx context.Context, destination, home string) ([]byte, error) {
	if s.updateSetup != nil {
		return s.updateSetup(ctx, destination, home)
	}
	setup := exec.CommandContext(ctx, destination, "update", "--integrations", "--binary", destination)
	setup.Env = append(os.Environ(), "POSSE_HOME="+home)
	return setup.CombinedOutput()
}

func (s *Service) downloadAsset(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.releaseClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("download %s exceeds size limit", url)
	}
	return data, nil
}
func extractPosse(data []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	archive := tar.NewReader(gz)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Name != "posse" || header.Typeflag != tar.TypeReg {
			continue
		}
		if header.Size < 1 || header.Size > 150<<20 {
			return nil, fmt.Errorf("invalid release binary size")
		}
		return io.ReadAll(io.LimitReader(archive, header.Size))
	}
	return nil, fmt.Errorf("archive does not contain posse")
}
func configRepairForError(err error) (*updateConfigRepair, bool) {
	var invalid *config.InvalidError
	if !errors.As(err, &invalid) {
		return nil, false
	}
	if _, ok := config.Lookup(invalid.Key); !ok {
		return nil, false
	}
	return &updateConfigRepair{Key: invalid.Key, Message: invalid.Error(), Help: configRepairHelp(invalid)}, true
}

func backupExecutable(path string) (string, error) {
	source, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return "", err
	}
	backup, err := os.CreateTemp(filepath.Dir(path), ".posse-update-rollback-*")
	if err != nil {
		return "", err
	}
	backupPath := backup.Name()
	complete := false
	defer func() {
		if !complete {
			_ = backup.Close()
			_ = os.Remove(backupPath)
		}
	}()
	if err := backup.Chmod(info.Mode().Perm()); err != nil {
		return "", err
	}
	if _, err := io.Copy(backup, source); err != nil {
		return "", err
	}
	if err := backup.Sync(); err != nil {
		return "", err
	}
	if err := backup.Close(); err != nil {
		return "", err
	}
	complete = true
	return backupPath, nil
}

func (s *Service) updatePreflight(ctx *axi.Context, args []string) error {
	if len(args) > 0 {
		return axi.Usage("_update-preflight takes no arguments")
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	if s.workerCaller(ctx.Context, home) {
		return cli.Fail("lead_only", "a Worker cannot update its home")
	}
	if err := refusePreBaseline(ctx.Context, home); err != nil {
		return err
	}
	err = config.ValidateAll(home)
	if err == nil {
		return nil
	}
	repair, ok := configRepairForError(err)
	if !ok {
		return configError(err)
	}
	return ctx.Print(axi.Object{{Key: "config_repair", Value: repair}, {Key: "help", Value: repair.Help}})
}
