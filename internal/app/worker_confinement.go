package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/heavy"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

type workerGitRepository struct {
	sandbox string
	root    string
}

func workerGitRepositories(sandbox, root string, workspace bool, members []taskMember) []workerGitRepository {
	if !workspace {
		if root == "" {
			return nil
		}
		return []workerGitRepository{{sandbox: sandbox, root: root}}
	}
	repositories := make([]workerGitRepository, 0, len(members))
	for _, member := range members {
		repositories = append(repositories, workerGitRepository{sandbox: filepath.Join(sandbox, member.Path), root: member.Root})
	}
	return repositories
}

// workerConfinementRequired reports whether a Worker launch must stop because
// sandbox.confine = strict and the kernel cannot enforce the policy.
func workerConfinementRequired(mode string) error {
	if mode != "strict" {
		return nil
	}
	if _, err := confine.ABI(); err != nil {
		return confinementRefused(err.Error())
	}
	return nil
}

// workerLaunchEnvironment returns the environment a Worker harness starts
// with, confined when the kernel supports it. An empty value unsets its key.
// A resumed harness session moves into the config directory the launch uses.
func (s *Service) workerLaunchEnvironment(home, sandbox, scratch, taskHome, kind, session, mode string, projectID int64, plan *taskplan.Plan, gitRepositories []workerGitRepository) (map[string]string, error) {
	confined, err := s.workerConfinedEnvironment(home, sandbox, scratch, taskHome, kind, mode, projectID, plan, gitRepositories)
	if err != nil {
		return nil, err
	}
	if err := moveHarnessSession(taskHome, kind, session, confined != nil); err != nil {
		return nil, err
	}
	if confined == nil {
		confined = unconfinedWorkerEnvironment(home, taskHome)
	}
	env := map[string]string{workerHomeEnv: home, "GOTELEMETRY": "off"}
	if !planUsesPrivateCandidates(plan) {
		env["PATH"] = effectiveUserShellPath(home, os.Getenv("PATH"))
	}
	for key, value := range confined {
		env[key] = value
	}
	return env, nil
}

// workerConfinedEnvironment returns the environment of a confined launch, or
// nil when the Worker runs unconfined.
func (s *Service) workerConfinedEnvironment(home, sandbox, scratch, taskHome, kind, mode string, projectID int64, plan *taskplan.Plan, gitRepositories []workerGitRepository) (map[string]string, error) {
	if !s.ConfineWorkers {
		return nil, nil
	}
	// Only a binary built by the E2E suite runs its fake harnesses unconfined,
	// and only in auto mode; tests of confinement itself opt back in.
	if e2eHarnessBuild && mode != "strict" && os.Getenv("POSSE_TEST_HERDR") == "1" && os.Getenv("POSSE_TEST_CONFINE") != "1" {
		return nil, nil
	}
	if planUsesPrivateCandidates(plan) {
		if mode == "strict" {
			return nil, confinementRefused("built-in full-pipeline review publishes through private candidates outside the Task Sandbox")
		}
		return nil, nil
	}
	return workerConfinementEnvironment(home, sandbox, scratch, taskHome, kind, mode, projectID, gitRepositories)
}

// unconfinedWorkerEnvironment undoes what an earlier confined launch exported
// into the Worker pane shell: the confinement shim on PATH and the private
// harness directories. Each variable gets the Posse process value back, or is
// unset when Posse has none.
func unconfinedWorkerEnvironment(home, taskHome string) map[string]string {
	if _, err := os.Lstat(filepath.Join(taskHome, "harness-home", "bin")); err != nil {
		return nil
	}
	var path []string
	for _, directory := range filepath.SplitList(os.Getenv("PATH")) {
		if !strings.Contains(directory, string(filepath.Separator)+"harness-home") {
			path = append(path, directory)
		}
	}
	env := map[string]string{"PATH": effectiveUserShellPath(home, strings.Join(path, string(os.PathListSeparator)))}
	keys := []string{"XDG_CACHE_HOME", "npm_config_cache", "GOMODCACHE", heavy.LockDirEnv}
	for _, layout := range harnessLayouts {
		keys = append(keys, layout.envKey)
	}
	for key := range workerGitConfigEnvironment() {
		keys = append(keys, key)
	}
	for _, key := range keys {
		env[key] = userEnvironment(key)
	}
	return env
}

// planUsesPrivateCandidates reports whether the Worker's `posse publish`
// creates built-in full-pipeline candidate checkouts and refs, which live
// outside every confined write rule.
func planUsesPrivateCandidates(plan *taskplan.Plan) bool {
	if plan == nil || plan.FrozenReviewProvider() == store.GreenhouseReviewProvider {
		return false
	}
	if plan.Review == "full-pipeline" {
		return true
	}
	for _, member := range plan.Execution.Members {
		if member.Review == "full-pipeline" {
			return true
		}
	}
	return false
}

// harnessLayout describes the active config directory a harness reads.
type harnessLayout struct {
	envKey  string
	userDir func(userHome string) string
	// protected files are copied read-only into the config directory. The
	// directory has no write rule, so the Worker cannot replace them.
	protected []string
	// seeded files start as a copy of the User's file and stay writable.
	seeded map[string]func(userHome, userDir string) string
	// refreshed names top-level keys of a seeded JSON file that every launch
	// copies again from the User's file, such as the logged-in account.
	refreshed map[string][]string
	// shared entries link to the User's own read-only directory.
	shared []string
	// state entries are always linked into private writable state, in
	// addition to every other entry of the User's directory. The value is
	// true for a directory.
	state map[string]bool
	// lockDirectories lets the harness create mkdir locks beside protected
	// files, which pi takes even for reads.
	lockDirectories bool
	// sessions is the config subdirectory that holds resumable sessions.
	sessions string
}

var harnessLayouts = map[string]harnessLayout{
	"pi": {
		envKey: "PI_CODING_AGENT_DIR",
		userDir: func(userHome string) string {
			return envOr("PI_CODING_AGENT_DIR", filepath.Join(userHome, ".pi", "agent"))
		},
		protected: []string{"auth.json", "settings.json", "models.json", "AGENTS.md"},
		seeded: map[string]func(string, string) string{
			"models-store.json": inUserDir("models-store.json"),
			"trust.json":        inUserDir("trust.json"),
		},
		shared:          []string{"extensions", "skills", "prompts", "themes"},
		state:           map[string]bool{"sessions": true, "npm": true, "git": true, "bin": true},
		lockDirectories: true,
		sessions:        "sessions",
	},
	"codex": {
		envKey: "CODEX_HOME",
		userDir: func(userHome string) string {
			return envOr("CODEX_HOME", filepath.Join(userHome, ".codex"))
		},
		protected: []string{"auth.json", "config.toml", "hooks.json", "AGENTS.md"},
		seeded: map[string]func(string, string) string{
			"models_cache.json": inUserDir("models_cache.json"),
		},
		state: map[string]bool{
			"sessions": true, ".tmp": true, "tmp": true, "log": true, "cache": true, "skills": true, "plugins": true, "rules": true,
			"memories": true, "memories_v2": true, "shell_snapshots": true, "thread-writer-locks": true,
			"state_5.sqlite": false, "logs_2.sqlite": false, "goals_1.sqlite": false, "queue_1.sqlite": false,
			"thread_history_1.sqlite": false, "memories_1.sqlite": false, "memories_v2_1.sqlite": false,
			"history.jsonl": false, "session_index.jsonl": false, "version.json": false, "installation_id": false,
			".sqlite-maintenance.lock": false, "memories_v2.lock": false, "environments.toml": false,
		},
		sessions: "sessions",
	},
	"claude": {
		envKey: "CLAUDE_CONFIG_DIR",
		userDir: func(userHome string) string {
			return envOr("CLAUDE_CONFIG_DIR", filepath.Join(userHome, ".claude"))
		},
		protected: []string{".credentials.json", "settings.json", "settings.local.json", "CLAUDE.md"},
		seeded: map[string]func(string, string) string{
			".claude.json": func(userHome, userDir string) string {
				if userEnvironment("CLAUDE_CONFIG_DIR") != "" {
					return filepath.Join(userDir, ".claude.json")
				}
				return filepath.Join(userHome, ".claude.json")
			},
		},
		// Claude asks before resuming a session another account started, and
		// its default answer exits.
		refreshed: map[string][]string{".claude.json": {"oauthAccount", "approvedAccountMoves"}},
		shared:    []string{"skills", "commands", "agents"},
		state: map[string]bool{
			"projects": true, "sessions": true, "shell-snapshots": true, "todos": true, "plugins": true, "statsig": true,
			"session-env": true, "file-history": true, "paste-cache": true, "cache": true, "backups": true, "debug": true,
			"telemetry": true, "plans": true, "history.jsonl": false,
		},
		sessions: "projects",
	},
}

func envOr(key, fallback string) string {
	if value := userEnvironment(key); value != "" {
		return value
	}
	return fallback
}

// userEnvironment returns the User's value of key. A value inside a Task's
// harness-home comes from a confined launch exported into a reused pane, not
// from the User, so it counts as unset.
func userEnvironment(key string) string {
	value := os.Getenv(key)
	if strings.Contains(value, string(filepath.Separator)+"harness-home"+string(filepath.Separator)) || strings.HasSuffix(value, string(filepath.Separator)+"harness-home") {
		return ""
	}
	return value
}

func inUserDir(name string) func(string, string) string {
	return func(_, userDir string) string { return filepath.Join(userDir, name) }
}

// workerConfinementEnvironment prepares a confined launch of a Worker harness
// and returns the environment that runs it through `posse _confine`. It
// returns nil when Landlock cannot enforce the policy and mode is not strict.
func workerConfinementEnvironment(home, sandbox, scratch, taskHome, kind, mode string, projectID int64, gitRepositories []workerGitRepository) (map[string]string, error) {
	if _, err := confine.ABI(); err != nil {
		if mode == "strict" {
			return nil, confinementRefused(err.Error())
		}
		return nil, nil
	}
	layout, ok := harnessLayouts[kind]
	if !ok {
		if mode == "strict" {
			return nil, confinementRefused("Posse has no confinement layout for " + kind + " Workers")
		}
		return nil, nil
	}
	home, err := realDirectory(home)
	if err != nil {
		return nil, err
	}
	for _, directory := range []*string{&sandbox, &scratch, &taskHome} {
		resolved, err := realDirectoryWithoutSymlink(*directory)
		if err != nil {
			return nil, err
		}
		*directory = resolved
	}
	harnessHome := filepath.Join(taskHome, "harness-home")
	binDir := filepath.Join(harnessHome, "bin")
	configDir := filepath.Join(harnessHome, "config")
	stateDir := filepath.Join(harnessHome, "state")
	for _, dir := range []string{harnessHome, binDir, stateDir, filepath.Join(stateDir, "cache"), filepath.Join(taskHome, "scratch")} {
		if err := ensurePrivateDirectory(dir); err != nil {
			return nil, err
		}
	}
	cache, err := ensureWorkerGoBuildCache(home)
	if err != nil {
		return nil, err
	}
	modCache, err := ensureGoModuleCache()
	if err != nil {
		return nil, err
	}
	heavyDir := heavy.LockDirectory()
	if err := os.MkdirAll(heavyDir, 0o700); err != nil {
		return nil, fmt.Errorf("create heavy command lock directory: %w", err)
	}
	if heavyDir, err = realDirectoryWithoutSymlink(heavyDir); err != nil {
		return nil, err
	}
	writable := []string{sandbox, scratch, filepath.Join(taskHome, "scratch"), stateDir, cache, modCache, heavyDir}
	gitWritable, err := workerGitMetadataDirectories(gitRepositories)
	if err != nil {
		return nil, err
	}
	writable = append(writable, gitWritable...)
	databaseFiles, err := workerDatabaseFiles(home)
	if err != nil {
		return nil, err
	}
	signalFiles, err := workerSignalArtifactFiles(taskHome)
	if err != nil {
		return nil, err
	}
	databaseFiles = append(databaseFiles, signalFiles...)
	if err := ensureWorkerLockFiles(home, taskHome, projectID, gitRepositories); err != nil {
		return nil, err
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	protectedPaths, err := buildHarnessConfig(layout, layout.userDir(userHome), userHome, configDir, stateDir)
	if err != nil {
		return nil, err
	}
	if err := checkProtectedOutsideWritable(append(protectedPaths, configDir), writable); err != nil {
		return nil, err
	}
	policy := confine.Policy{Writable: writable, Files: databaseFiles, Devices: []string{os.DevNull, "/dev/tty", "/dev/ptmx"}, PTYDirectory: "/dev/pts", Home: home}
	if layout.lockDirectories {
		policy.LockDirectories = []string{configDir}
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		return nil, err
	}
	posse, err := os.Executable()
	if err != nil {
		return nil, err
	}
	command := agentCLIName(kind)
	target, err := lookPathOutsidePrivateHomes(command, home)
	if err != nil {
		return nil, fmt.Errorf("resolve %s for Worker confinement: %w", command, err)
	}
	executable, err := createWorkerExecutableAlias(taskHome, command, target)
	if err != nil {
		return nil, fmt.Errorf("prepare %s executable for Worker confinement: %w", command, err)
	}
	shim := "#!/bin/sh\nexec " + shellQuote(posse) + " _confine " + shellQuote(string(encoded)) + " " + shellQuote(executable) + " \"$@\"\n"
	if err := replaceFile(filepath.Join(binDir, command), []byte(shim), 0o700); err != nil {
		return nil, err
	}
	env := map[string]string{
		"PATH":           binDir + string(os.PathListSeparator) + effectiveUserShellPath(home, os.Getenv("PATH")),
		layout.envKey:    configDir,
		"XDG_CACHE_HOME": filepath.Join(stateDir, "cache"),
		// npm ignores XDG_CACHE_HOME; pi installs its extension packages with it.
		"npm_config_cache": filepath.Join(stateDir, "cache", "npm"),
		"GOTELEMETRY":      "off",
		"GOCACHE":          cache,
		"GOMODCACHE":       modCache,
		heavy.LockDirEnv:   heavyDir,
	}
	for key, value := range workerGitConfigEnvironment() {
		env[key] = value
	}
	return env, nil
}

// workerGitConfigEnvironment turns off Git auto maintenance and automatic GC,
// whose ref packing takes packed-refs.lock in the shared Git directory.
// It keeps any configuration the Posse environment already passes this way.
func workerGitConfigEnvironment() map[string]string {
	count, err := strconv.Atoi(os.Getenv("GIT_CONFIG_COUNT"))
	if err != nil || count < 0 {
		count = 0
	}
	env := make(map[string]string, 2*count+5)
	for index := 0; index < count; index++ {
		suffix := strconv.Itoa(index)
		env["GIT_CONFIG_KEY_"+suffix] = os.Getenv("GIT_CONFIG_KEY_" + suffix)
		env["GIT_CONFIG_VALUE_"+suffix] = os.Getenv("GIT_CONFIG_VALUE_" + suffix)
	}
	suffix := strconv.Itoa(count)
	env["GIT_CONFIG_KEY_"+suffix] = "maintenance.auto"
	env["GIT_CONFIG_VALUE_"+suffix] = "false"
	suffix = strconv.Itoa(count + 1)
	env["GIT_CONFIG_KEY_"+suffix] = "gc.auto"
	env["GIT_CONFIG_VALUE_"+suffix] = "0"
	env["GIT_CONFIG_COUNT"] = strconv.Itoa(count + 2)
	return env
}

// moveHarnessSession copies the files of a resumed harness session from the
// config directory of the other launch mode: the User's directory for a
// confined launch and the Task's private state for an unconfined one. A file
// is copied when the destination lacks it or holds an older copy.
func moveHarnessSession(taskHome, kind, session string, confined bool) error {
	layout, ok := harnessLayouts[kind]
	if !ok || session == "" || filepath.IsAbs(session) {
		return nil
	}
	userHome, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	private := filepath.Join(taskHome, "harness-home", "state", filepath.Base(layout.envKey), layout.sessions)
	user := filepath.Join(layout.userDir(userHome), layout.sessions)
	from, to := private, user
	if confined {
		from, to = user, private
	}
	err = filepath.WalkDir(from, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !strings.Contains(entry.Name(), session) {
			return err
		}
		relative, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		if err := copySessionTree(path, filepath.Join(to, relative)); err != nil {
			return fmt.Errorf("move %s session %s for relaunch: %w", kind, session, err)
		}
		if entry.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// copySessionTree copies regular files and directories beneath source to
// target, keeping a target file at least as new as its source.
func copySessionTree(source, target string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, relative)
		if entry.IsDir() {
			return os.MkdirAll(destination, 0o700)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if current, err := os.Lstat(destination); err == nil && !current.ModTime().Before(info.ModTime()) {
			return nil
		}
		data, err := readRegularFile(path, false)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
			return err
		}
		if err := replaceFile(destination, data, 0o600); err != nil {
			return err
		}
		return os.Chtimes(destination, info.ModTime(), info.ModTime())
	})
}

// confinementRefused reports a Worker launch that sandbox.confine = strict
// refuses because Posse cannot confine it.
func confinementRefused(reason string) error {
	return axi.Failure("worker_confinement_unavailable", reason+"; sandbox.confine = strict refuses an unconfined Worker", false, "Use a Linux kernel with Landlock ABI 3 or later, or set sandbox.confine = auto to fall back to the Git command-line guard")
}

// ensureGoModuleCache returns the shared Go module cache, creating it when Go
// reports a default location that does not exist yet.
func ensureGoModuleCache() (string, error) {
	modCache := os.Getenv("GOMODCACHE")
	if modCache == "" {
		output, err := exec.Command("go", "env", "GOMODCACHE").Output()
		if err != nil {
			return "", fmt.Errorf("resolve shared Go module cache: %w", err)
		}
		modCache = strings.TrimSpace(string(output))
	}
	if err := os.MkdirAll(modCache, 0o755); err != nil {
		return "", fmt.Errorf("create shared Go module cache: %w", err)
	}
	return realDirectory(modCache)
}

func workerSignalArtifactFiles(taskHome string) ([]string, error) {
	files := make([]string, 0, 2)
	for _, name := range []string{"report.md", "findings.toon", "findings.json"} {
		path := filepath.Join(taskHome, name)
		if err := ensureRegularFile(path, true); err != nil {
			return nil, fmt.Errorf("worker Signal artifact %s: %w", path, err)
		}
		files = append(files, path)
	}
	return files, nil
}

// workerDatabaseFiles returns posse.db and its WAL and shared-memory files,
// creating the latter two. A symlink or non-regular file is refused, so the
// write rule cannot reach a file outside the Posse home.
func workerDatabaseFiles(home string) ([]string, error) {
	var files []string
	for _, name := range []string{"posse.db", "posse.db-wal", "posse.db-shm"} {
		path := filepath.Join(home, name)
		if err := ensureRegularFile(path, name != "posse.db"); err != nil {
			return nil, fmt.Errorf("posse database file %s: %w", path, err)
		}
		files = append(files, path)
	}
	return files, nil
}

// ensureWorkerLockFiles creates every lock file a confined Worker command can
// take. The Worker cannot create files outside its writable rules, and flock
// needs only read access to an existing file.
func ensureWorkerLockFiles(home, taskHome string, projectID int64, gitRepositories []workerGitRepository) error {
	database := filepath.Join(home, "posse.db")
	paths := []string{
		sandboxStateLockPath(database),
		store.MigrationLockPath(database),
		store.ProjectSnapshotLockPath(database, projectID),
		store.TaskSnapshotLockPath(filepath.Join(taskHome, "task.toml")),
	}
	for _, repository := range gitRepositories {
		command := exec.Command("git", "-C", repository.root, "rev-parse", "--path-format=absolute", "--git-common-dir")
		command.Env = workerGitCommandEnvironment()
		output, err := command.Output()
		if err != nil {
			return fmt.Errorf("resolve Git common directory of %s for Worker lock files: %w", repository.root, err)
		}
		commonDir := strings.TrimSpace(string(output))
		paths = append(paths, repositoryFetchLockPath(commonDir), repositorySyncLockPath(commonDir))
	}
	for _, path := range paths {
		if err := ensureRegularFile(path, true); err != nil {
			return fmt.Errorf("posse lock file %s: %w", path, err)
		}
	}
	return nil
}

// readRegularFile reads path only when it is a regular file. O_NONBLOCK keeps
// a FIFO from blocking the open; follow allows a symlinked User config file.
func readRegularFile(path string, follow bool) ([]byte, error) {
	flags := unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC
	if !follow {
		flags |= unix.O_NOFOLLOW
	}
	fd, err := unix.Open(path, flags, 0)
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return io.ReadAll(file)
}

// ensureRegularFile refuses a symlink or non-regular file at path, creating an
// empty file when create is set and the path is missing. O_NONBLOCK keeps a
// FIFO from blocking the open before its type is checked.
func ensureRegularFile(path string, create bool) error {
	const inspect = unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOFOLLOW | unix.O_CLOEXEC
	fd, err := unix.Open(path, inspect, 0)
	if errors.Is(err, unix.ENOENT) && create {
		fd, err = unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
		if errors.Is(err, unix.EEXIST) {
			fd, err = unix.Open(path, inspect, 0)
		}
	}
	if err != nil {
		return err
	}
	var stat unix.Stat_t
	statErr := unix.Fstat(fd, &stat)
	_ = unix.Close(fd)
	if statErr != nil {
		return statErr
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return errors.New("not a regular file")
	}
	return nil
}

// buildHarnessConfig rebuilds the harness config directory from the User's
// directory and returns its protected paths. Protected files are read-only
// copies; every other entry links to private state or a shared directory.
func buildHarnessConfig(layout harnessLayout, userDir, userHome, configDir, stateDir string) ([]string, error) {
	if err := os.RemoveAll(configDir); err != nil {
		return nil, err
	}
	if err := ensurePrivateDirectory(configDir); err != nil {
		return nil, err
	}
	harnessState := filepath.Join(stateDir, filepath.Base(layout.envKey))
	if err := ensurePrivateDirectory(harnessState); err != nil {
		return nil, err
	}
	taken := make(map[string]bool)
	var protectedPaths []string
	for _, name := range layout.protected {
		taken[name], taken[name+".lock"] = true, true
		data, err := readRegularFile(filepath.Join(userDir, name), true)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		path := filepath.Join(configDir, name)
		if err := replaceFile(path, data, 0o400); err != nil {
			return nil, err
		}
		protectedPaths = append(protectedPaths, path)
	}
	link := func(name, target string) error {
		taken[name] = true
		return os.Symlink(target, filepath.Join(configDir, name))
	}
	for name, source := range layout.seeded {
		target := filepath.Join(harnessState, name)
		if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) {
			data, err := readRegularFile(source(userHome, userDir), true)
			if err == nil {
				err = replaceFile(target, data, 0o600)
			}
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
		} else if err := refreshJSONKeys(target, source(userHome, userDir), layout.refreshed[name]); err != nil {
			return nil, err
		}
		if err := link(name, target); err != nil {
			return nil, err
		}
	}
	for _, name := range layout.shared {
		source, err := filepath.EvalSymlinks(filepath.Join(userDir, name))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := link(name, source); err != nil {
			return nil, err
		}
	}
	entries := make(map[string]bool, len(layout.state))
	for name, dir := range layout.state {
		entries[name] = dir
	}
	if listing, err := os.ReadDir(userDir); err == nil {
		for _, entry := range listing {
			info, err := os.Stat(filepath.Join(userDir, entry.Name()))
			entries[entry.Name()] = entries[entry.Name()] || err == nil && info.IsDir()
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var sidecars []string
	for name := range entries {
		if strings.HasSuffix(name, ".sqlite") {
			sidecars = append(sidecars, name+"-wal", name+"-shm", name+"-journal")
		}
	}
	for _, name := range sidecars {
		if _, known := entries[name]; !known {
			entries[name] = false
		}
	}
	for name, dir := range entries {
		if taken[name] {
			continue
		}
		target := filepath.Join(harnessState, name)
		if dir {
			if err := ensurePrivateDirectory(target); err != nil {
				return nil, err
			}
		}
		if err := link(name, target); err != nil {
			return nil, err
		}
	}
	return protectedPaths, nil
}

// checkProtectedOutsideWritable refuses a policy whose write rules reach a
// protected harness path or its parent directory.
func checkProtectedOutsideWritable(protected, writable []string) error {
	for _, path := range protected {
		for _, candidate := range []string{path, filepath.Dir(path)} {
			for _, root := range writable {
				if pathWithin(root, candidate) {
					return fmt.Errorf("protected Worker harness path %s is inside writable directory %s", candidate, root)
				}
			}
		}
	}
	return nil
}

// refreshJSONKeys copies keys from the User's JSON file into the Task's copy.
// A missing or invalid file on either side keeps the copy as it is.
func refreshJSONKeys(target, source string, keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	var user, task map[string]json.RawMessage
	userData, err := readRegularFile(source, true)
	if err != nil || json.Unmarshal(userData, &user) != nil {
		return nil
	}
	taskData, err := readRegularFile(target, false)
	if err != nil || json.Unmarshal(taskData, &task) != nil || task == nil {
		return nil
	}
	for _, key := range keys {
		if value, ok := user[key]; ok {
			task[key] = value
		}
	}
	data, err := json.Marshal(task)
	if err != nil {
		return err
	}
	return replaceFile(target, data, 0o600)
}

// replaceFile writes a new file at path with mode, replacing any existing
// file or symlink without following it.
func replaceFile(path string, data []byte, mode os.FileMode) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func workerGitMetadataDirectories(repositories []workerGitRepository) ([]string, error) {
	seen := make(map[string]struct{})
	var writable []string
	add := func(path string) error {
		absolute, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		resolved, err := filepath.EvalSymlinks(absolute)
		if err != nil {
			return err
		}
		resolved = filepath.Clean(resolved)
		if _, ok := seen[resolved]; ok {
			return nil
		}
		seen[resolved] = struct{}{}
		writable = append(writable, resolved)
		return nil
	}
	gitOutput := func(root string, args ...string) (string, error) {
		command := exec.Command("git", append([]string{"-C", root, "rev-parse", "--path-format=absolute"}, args...)...)
		command.Env = workerGitCommandEnvironment()
		out, err := command.Output()
		if err != nil {
			return "", fmt.Errorf("resolve Worker Git metadata from %s: %w", root, err)
		}
		return strings.TrimSpace(string(out)), nil
	}
	for _, repository := range repositories {
		sandbox, err := realDirectoryWithoutSymlink(repository.sandbox)
		if err != nil {
			return nil, err
		}
		root, err := realDirectory(repository.root)
		if err != nil {
			return nil, err
		}
		commonDir, err := gitOutput(root, "--git-common-dir")
		if err != nil {
			return nil, err
		}
		commonDir, err = realDirectory(commonDir)
		if err != nil {
			return nil, err
		}
		sandboxCommonDir, err := gitOutput(sandbox, "--git-common-dir")
		if err != nil {
			return nil, err
		}
		sandboxCommonDir, err = realDirectory(sandboxCommonDir)
		if err != nil {
			return nil, err
		}
		if sandboxCommonDir != commonDir {
			return nil, fmt.Errorf("worker Git common directory changed for %s", sandbox)
		}
		gitDir, err := gitOutput(sandbox, "--absolute-git-dir")
		if err != nil {
			return nil, err
		}
		gitDir, err = realDirectory(gitDir)
		if err != nil {
			return nil, err
		}
		worktreesDir, err := realDirectory(filepath.Join(commonDir, "worktrees"))
		if err != nil {
			return nil, err
		}
		relativeGitDir, err := filepath.Rel(worktreesDir, gitDir)
		if err != nil || relativeGitDir == "." || relativeGitDir == ".." || strings.HasPrefix(relativeGitDir, ".."+string(filepath.Separator)) || filepath.IsAbs(relativeGitDir) || strings.Contains(relativeGitDir, string(filepath.Separator)) {
			return nil, fmt.Errorf("worker Git directory %s is not a Task worktree beneath %s", gitDir, worktreesDir)
		}
		gitPointer := filepath.Join(sandbox, ".git")
		info, err := os.Lstat(gitPointer)
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("worker worktree pointer %s is not a regular file", gitPointer)
		}
		pointer, err := readRegularFile(gitPointer, false)
		if err != nil {
			return nil, err
		}
		pointerText := strings.TrimSpace(string(pointer))
		if !strings.HasPrefix(pointerText, "gitdir: ") || strings.Contains(pointerText, "\n") {
			return nil, fmt.Errorf("worker worktree pointer %s is invalid", gitPointer)
		}
		pointerDir := strings.TrimPrefix(pointerText, "gitdir: ")
		if !filepath.IsAbs(pointerDir) {
			pointerDir = filepath.Join(sandbox, pointerDir)
		}
		pointerDir, err = realDirectory(pointerDir)
		if err != nil || pointerDir != gitDir {
			return nil, fmt.Errorf("worker worktree pointer %s does not match its Git directory", gitPointer)
		}
		backPointer, err := readRegularFile(filepath.Join(gitDir, "gitdir"), false)
		if err != nil {
			return nil, err
		}
		backPointerPath := strings.TrimSpace(string(backPointer))
		if !filepath.IsAbs(backPointerPath) {
			backPointerPath = filepath.Join(gitDir, backPointerPath)
		}
		backPointerPath, err = filepath.EvalSymlinks(backPointerPath)
		if err != nil {
			return nil, err
		}
		expectedPointer, err := filepath.EvalSymlinks(gitPointer)
		if err != nil || filepath.Clean(backPointerPath) != filepath.Clean(expectedPointer) {
			return nil, fmt.Errorf("worker Git directory %s does not point back to %s", gitDir, gitPointer)
		}
		objects, err := gitOutput(root, "--git-path", "objects")
		if err != nil {
			return nil, err
		}
		objects, err = realDirectory(objects)
		if err != nil {
			return nil, err
		}
		if objects != filepath.Join(commonDir, "objects") {
			return nil, fmt.Errorf("worker Git object directory %s is outside %s", objects, commonDir)
		}
		sandboxObjects, err := gitOutput(sandbox, "--git-path", "objects")
		if err != nil {
			return nil, err
		}
		sandboxObjects, err = realDirectory(sandboxObjects)
		if err != nil || sandboxObjects != objects {
			return nil, fmt.Errorf("worker Git object directory changed for %s", sandbox)
		}
		for _, path := range []string{gitDir, objects} {
			if err := add(path); err != nil {
				return nil, err
			}
		}
		for _, path := range []string{
			filepath.Join(commonDir, "refs", "heads", "posse"),
			filepath.Join(commonDir, "logs", "refs", "heads", "posse"),
			filepath.Join(commonDir, "refs", "remotes", "origin"),
			filepath.Join(commonDir, "logs", "refs", "remotes", "origin"),
		} {
			if err := os.MkdirAll(path, 0700); err != nil {
				return nil, err
			}
			resolved, err := realDirectoryWithoutSymlink(path)
			if err != nil || resolved != filepath.Clean(path) {
				return nil, fmt.Errorf("worker Git branch directory %s is not a real directory beneath %s", path, commonDir)
			}
			if err := add(resolved); err != nil {
				return nil, err
			}
		}
	}
	return writable, nil
}

func workerGitCommandEnvironment() []string {
	var env []string
	for _, value := range os.Environ() {
		key, _, _ := strings.Cut(value, "=")
		if !strings.HasPrefix(key, "GIT_") {
			env = append(env, value)
		}
	}
	return env
}

func realDirectory(path string) (string, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("directory %s is unavailable or not a directory", path)
	}
	return filepath.Clean(resolved), nil
}
func ensurePrivateDirectory(path string) error {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	current := string(filepath.Separator)
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Clean(absolute), current), current) {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if os.IsNotExist(err) {
			if err := os.Mkdir(current, 0700); err != nil && !os.IsExist(err) {
				return err
			}
			info, err = os.Lstat(current)
		}
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("private Worker directory is not a real directory: %s", current)
		}
	}
	return nil
}
func realDirectoryWithoutSymlink(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("directory %s is unavailable or is a symlink", path)
	}
	return realDirectory(path)
}
func createWorkerExecutableAlias(taskHome, command, target string) (string, error) {
	directory := filepath.Join(taskHome, "harness-home", "exec")
	if err := ensurePrivateDirectory(directory); err != nil {
		return "", err
	}
	alias := filepath.Join(directory, command)
	if err := os.Remove(alias); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Symlink(target, alias); err != nil {
		return "", err
	}
	return alias, nil
}

func lookPathOutsidePrivateHomes(command, home string) (string, error) {
	for _, directory := range filepath.SplitList(effectiveUserShellPath(home, os.Getenv("PATH"))) {
		if !filepath.IsAbs(directory) || strings.Contains(directory, string(filepath.Separator)+"harness-home") {
			continue
		}
		resolvedDirectory, err := filepath.EvalSymlinks(directory)
		if err != nil || workerControlledPath(home, resolvedDirectory) {
			continue
		}
		candidate := filepath.Join(resolvedDirectory, command)
		resolvedCandidate, err := filepath.EvalSymlinks(candidate)
		if err != nil || workerControlledPath(home, resolvedCandidate) {
			continue
		}
		info, err := os.Stat(resolvedCandidate)
		if err != nil || info.IsDir() || info.Mode()&0111 == 0 {
			continue
		}
		return filepath.Abs(resolvedCandidate)
	}
	return "", exec.ErrNotFound
}

func workerControlledPath(home, path string) bool {
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	home = filepath.Clean(home)
	path = filepath.Clean(path)
	for _, root := range []string{filepath.Join(home, "scratch"), filepath.Join(home, "projects")} {
		relative, err := filepath.Rel(root, path)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
