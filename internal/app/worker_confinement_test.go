package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/heavy"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
	"golang.org/x/sys/unix"
)

func TestWorkerGitMetadataScopeIncludesOnlyWorkspaceMemberBranches(t *testing.T) {
	root := t.TempDir()
	sandbox := filepath.Join(root, "sandbox")
	if err := os.MkdirAll(sandbox, 0o700); err != nil {
		t.Fatal(err)
	}
	var want []string
	var repositories []workerGitRepository
	for _, member := range []string{"api", "web"} {
		repository := filepath.Join(root, "repositories", member)
		worktree := filepath.Join(sandbox, member)
		if err := os.MkdirAll(filepath.Dir(repository), 0o700); err != nil {
			t.Fatal(err)
		}
		runConfinementGit(t, root, "init", "--quiet", "--initial-branch=main", repository)
		runConfinementGit(t, repository, "config", "user.name", "Worker Test")
		runConfinementGit(t, repository, "config", "user.email", "worker@example.test")
		if err := os.WriteFile(filepath.Join(repository, "README.md"), []byte(member+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		runConfinementGit(t, repository, "add", "README.md")
		runConfinementGit(t, repository, "commit", "--quiet", "-m", "initial")
		runConfinementGit(t, repository, "worktree", "add", "--quiet", "-b", "posse/t1", worktree)
		repositories = append(repositories, workerGitRepository{sandbox: worktree, root: repository})
		for _, args := range [][]string{{"--absolute-git-dir"}, {"--git-path", "objects"}} {
			want = append(want, confinementGitOutput(t, worktree, append([]string{"rev-parse", "--path-format=absolute"}, args...)...))
		}
		commonDir := confinementGitOutput(t, worktree, "rev-parse", "--path-format=absolute", "--git-common-dir")
		want = append(want,
			filepath.Join(commonDir, "refs", "heads", "posse"),
			filepath.Join(commonDir, "logs", "refs", "heads", "posse"),
			filepath.Join(commonDir, "refs", "remotes", "origin"),
			filepath.Join(commonDir, "logs", "refs", "remotes", "origin"),
		)
	}
	got, err := workerGitMetadataDirectories(repositories)
	if err != nil {
		t.Fatal(err)
	}
	wantSet := make(map[string]bool, len(want))
	for _, path := range want {
		wantSet[filepath.Clean(path)] = true
	}
	if len(got) != len(wantSet) {
		t.Fatalf("workspace Git metadata paths = %v, want exactly %v", got, wantSet)
	}
	for _, path := range got {
		if !wantSet[filepath.Clean(path)] {
			t.Fatalf("workspace Git metadata scope includes unexpected path %q; wanted %v", path, wantSet)
		}
	}
}

func TestWorkerGitMetadataRejectsModifiedWorktreePointer(t *testing.T) {
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	sandbox := filepath.Join(root, "sandbox")
	if err := os.MkdirAll(filepath.Dir(repository), 0700); err != nil {
		t.Fatal(err)
	}
	runConfinementGit(t, root, "init", "--quiet", "--initial-branch=main", repository)
	runConfinementGit(t, repository, "config", "user.name", "Worker Test")
	runConfinementGit(t, repository, "config", "user.email", "worker@example.test")
	if err := os.WriteFile(filepath.Join(repository, "README.md"), []byte("test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	runConfinementGit(t, repository, "add", "README.md")
	runConfinementGit(t, repository, "commit", "--quiet", "-m", "initial")
	runConfinementGit(t, repository, "worktree", "add", "--quiet", "-b", "posse/t1", sandbox)
	if err := os.WriteFile(filepath.Join(sandbox, ".git"), []byte("gitdir: "+filepath.Join(repository, ".git")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if paths, err := workerGitMetadataDirectories([]workerGitRepository{{sandbox: sandbox, root: repository}}); err == nil {
		t.Fatalf("modified worktree pointer granted Git metadata paths %v", paths)
	}
}

func runConfinementGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
}

func confinementGitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", dir}, args...)...)
	output, err := command.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(output))
}

type confinementFixture struct {
	root, home, sandbox, scratch, taskHome, bin, moduleCache, userHome string
}

// newConfinementFixture prepares a Posse home with a database, a Task
// Sandbox, scratch and Task directory, and fake harness executables.
func newConfinementFixture(t *testing.T) confinementFixture {
	t.Helper()
	if _, err := confine.ABI(); err != nil {
		t.Skip(err)
	}
	root := t.TempDir()
	f := confinementFixture{
		root:        root,
		home:        filepath.Join(root, "posse"),
		sandbox:     filepath.Join(root, "sandbox"),
		bin:         filepath.Join(root, "bin"),
		moduleCache: filepath.Join(root, "modules"),
		userHome:    filepath.Join(root, "user"),
	}
	f.scratch = filepath.Join(f.home, "scratch", "shop", "t1")
	f.taskHome = filepath.Join(f.home, "projects", "shop", "tasks", "t1")
	for _, dir := range []string{f.home, f.sandbox, f.scratch, f.taskHome, f.bin, f.moduleCache, f.userHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.home, "posse.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"pi", "codex", "claude"} {
		if err := os.WriteFile(filepath.Join(f.bin, command), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+"/bin")
	t.Setenv("GOMODCACHE", f.moduleCache)
	t.Setenv(heavy.LockDirEnv, filepath.Join(root, "heavy"))
	t.Setenv("HOME", f.userHome)
	for _, key := range []string{"PI_CODING_AGENT_DIR", "CODEX_HOME", "CLAUDE_CONFIG_DIR"} {
		t.Setenv(key, "")
	}
	return f
}

func (f confinementFixture) environment(t *testing.T, kind string) map[string]string {
	t.Helper()
	env, err := workerConfinementEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, kind, "auto", 1, nil)
	if err != nil {
		t.Fatalf("%s confinement environment: %v", kind, err)
	}
	if env == nil {
		t.Fatalf("%s confinement environment is nil on a Landlock kernel", kind)
	}
	return env
}

func shimPolicy(t *testing.T, env map[string]string, command string) confine.Policy {
	t.Helper()
	shim, err := os.ReadFile(filepath.Join(strings.Split(env["PATH"], string(os.PathListSeparator))[0], command))
	if err != nil {
		t.Fatal(err)
	}
	start := strings.Index(string(shim), "_confine '")
	if start < 0 {
		t.Fatalf("harness shim does not call the confinement wrapper: %s", shim)
	}
	start += len("_confine '")
	end := strings.Index(string(shim)[start:], "' ")
	if end < 0 {
		t.Fatalf("harness shim has an unterminated confinement policy: %s", shim)
	}
	var policy confine.Policy
	if err := json.Unmarshal(shim[start:start+end], &policy); err != nil {
		t.Fatal(err)
	}
	return policy
}

func TestWorkerGitConfigEnvironmentDisablesAutomaticRefPacking(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "Worker")
	env := workerGitConfigEnvironment()
	if env["GIT_CONFIG_COUNT"] != "3" || env["GIT_CONFIG_KEY_0"] != "user.name" || env["GIT_CONFIG_VALUE_0"] != "Worker" || env["GIT_CONFIG_KEY_1"] != "maintenance.auto" || env["GIT_CONFIG_VALUE_1"] != "false" || env["GIT_CONFIG_KEY_2"] != "gc.auto" || env["GIT_CONFIG_VALUE_2"] != "0" {
		t.Fatalf("worker Git config = %#v", env)
	}
}

func TestConfinedClaudeLaunchKeepsAgentProcessName(t *testing.T) {
	f := newConfinementFixture(t)
	versioned := filepath.Join(f.root, "versions", "2.1.345")
	if err := os.MkdirAll(filepath.Dir(versioned), 0o700); err != nil {
		t.Fatal(err)
	}
	testExecutable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	executableBytes, err := os.ReadFile(testExecutable)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(versioned, executableBytes, 0o700); err != nil {
		t.Fatal(err)
	}
	claude := filepath.Join(f.bin, "claude")
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(versioned, claude); err != nil {
		t.Fatal(err)
	}

	env := f.environment(t, "claude")
	shim := filepath.Join(strings.Split(env["PATH"], string(os.PathListSeparator))[0], "claude")
	data, err := os.ReadFile(shim)
	if err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(f.taskHome, "harness-home", "exec", "claude")
	if !strings.Contains(string(data), "_confine '") || !strings.Contains(string(data), shellQuote(executable)+" \"$@\"") {
		t.Fatalf("Claude shim does not confine and exec the protected alias %q: %s", executable, data)
	}
	resolvedExecutable, err := filepath.EvalSymlinks(executable)
	if err != nil || resolvedExecutable != versioned {
		t.Fatalf("protected Claude alias resolves to %q, %v; want validated target %q", resolvedExecutable, err, versioned)
	}
	policy := shimPolicy(t, env, "claude")
	if len(policy.Writable) == 0 {
		t.Fatal("Claude shim has no confinement policy")
	}
	for _, writable := range policy.Writable {
		relative, err := filepath.Rel(writable, executable)
		if err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			t.Fatalf("Claude executable alias %q is inside writable root %q", executable, writable)
		}
	}
	encoded, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	taskBin := filepath.Join(f.taskHome, "bin")
	if err := os.MkdirAll(taskBin, 0o700); err != nil {
		t.Fatal(err)
	}
	controlled := filepath.Join(taskBin, "claude")
	if err := os.Symlink("/bin/true", controlled); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(claude); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(controlled, claude); err != nil {
		t.Fatal(err)
	}
	command := exec.Command(os.Args[0], "-test.run=^TestConfinedClaudeLaunchChild$")
	command.Env = append(os.Environ(), "CONFINE_CLAUDE_POLICY="+string(encoded), "CONFINE_CLAUDE_TARGET="+executable, "CONFINE_CLAUDE_HARNESS=1")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		comm, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(command.Process.Pid), "comm"))
		if err == nil {
			if got := strings.TrimSpace(string(comm)); got == "claude" {
				if !knownAgentProcess(got) {
					t.Fatalf("Herdr process name %q is not recognized as an agent", got)
				}
				return
			} else if got != filepath.Base(os.Args[0]) {
				t.Fatalf("confined Claude process name = %q, want claude", got)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("confined Claude launch did not become a running process")
}

func TestConfinedClaudeHarnessProcess(t *testing.T) {
	if os.Getenv("CONFINE_CLAUDE_HARNESS") == "1" {
		time.Sleep(10 * time.Second)
	}
}

func TestConfinedClaudeLaunchChild(t *testing.T) {
	encoded := os.Getenv("CONFINE_CLAUDE_POLICY")
	if encoded == "" {
		return
	}
	var policy confine.Policy
	if err := json.Unmarshal([]byte(encoded), &policy); err != nil {
		t.Fatal(err)
	}
	target := os.Getenv("CONFINE_CLAUDE_TARGET")
	args := []string{target, "-test.run=^TestConfinedClaudeHarnessProcess$"}
	if err := confine.Exec(policy, target, args, os.Environ()); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerConfinementResolvesHarnessFromRecordedUserPath(t *testing.T) {
	f := newConfinementFixture(t)
	userPath := f.bin
	if err := os.WriteFile(filepath.Join(f.home, userShellPathFile), []byte(userPath), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "/usr/bin:/bin")
	taskBin := filepath.Join(f.home, "projects", "shop", "tasks", "t1", "bin")
	if err := os.MkdirAll(taskBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskBin, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, userShellPathFile), []byte(taskBin), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lookPathOutsidePrivateHomes("claude", f.home); err == nil {
		t.Fatal("resolved a Task-controlled harness path")
	}
	original := filepath.Join(f.bin, "claude")
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(taskBin, "claude"), original); err != nil {
		t.Fatal(err)
	}
	if _, err := lookPathOutsidePrivateHomes("claude", f.home); err == nil {
		t.Fatal("resolved a harness symlink into a Task-controlled path")
	}
	if err := os.Remove(original); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(original, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.home, userShellPathFile), []byte(userPath), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, kind := range []string{"pi", "claude"} {
		env := f.environment(t, kind)
		if !strings.Contains(env["PATH"], userPath) {
			t.Fatalf("%s confined Worker PATH = %q, want installed harness directory %q", kind, env["PATH"], userPath)
		}
		shim, err := os.ReadFile(filepath.Join(f.taskHome, "harness-home", "bin", kind))
		if err != nil || !strings.Contains(string(shim), filepath.Join(f.taskHome, "harness-home", "exec", kind)) {
			t.Fatalf("%s shim = %q, %v; want protected alias for recorded installed executable %q", kind, shim, err, filepath.Join(userPath, kind))
		}
	}
}

func TestWorkerConfinementCreatesShimForEachWorkerHarness(t *testing.T) {
	f := newConfinementFixture(t)
	for kind, envKey := range map[string]string{"pi": "PI_CODING_AGENT_DIR", "codex": "CODEX_HOME", "claude": "CLAUDE_CONFIG_DIR"} {
		env := f.environment(t, kind)
		if env["GOTELEMETRY"] != "off" || env[envKey] != filepath.Join(f.taskHome, "harness-home", "config") || env["HOME"] != "" {
			t.Fatalf("%s environment = %#v", kind, env)
		}
		policy := shimPolicy(t, env, kind)
		if policy.PTYDirectory != "/dev/pts" {
			t.Fatalf("%s policy PTY directory = %q, want /dev/pts", kind, policy.PTYDirectory)
		}
		if strings.Join(policy.Devices, ",") != "/dev/null,/dev/tty,/dev/ptmx" {
			t.Fatalf("%s policy devices = %v, want only /dev/null, /dev/tty, and /dev/ptmx", kind, policy.Devices)
		}
		for _, path := range append(append([]string(nil), policy.Writable...), policy.Files...) {
			if strings.HasPrefix(path, "/dev/") {
				t.Fatalf("%s policy grants broader /dev access through %q", kind, path)
			}
		}
		if len(policy.Writable) == 0 {
			t.Fatalf("%s policy grants no writable directory", kind)
		}
		shim, err := os.ReadFile(filepath.Join(f.taskHome, "harness-home", "bin", kind))
		if err != nil || !strings.Contains(string(shim), filepath.Join(f.taskHome, "harness-home", "exec", kind)) {
			t.Fatalf("%s shim = %q, %v; want it to exec the protected harness alias", kind, shim, err)
		}
	}
}

func TestWorkerConfinementCreatesMissingDefaultGoModuleCache(t *testing.T) {
	f := newConfinementFixture(t)
	t.Setenv("GOENV", "off")
	t.Setenv("GOPATH", "")
	t.Setenv("GOMODCACHE", "")
	t.Setenv("PATH", f.bin+string(os.PathListSeparator)+os.Getenv("PATH")+string(os.PathListSeparator)+filepath.Dir(goExecutable(t)))
	defaultCache := filepath.Join(f.userHome, "go", "pkg", "mod")
	env := f.environment(t, "codex")
	info, err := os.Stat(defaultCache)
	if err != nil || !info.IsDir() {
		t.Fatalf("default module cache was not created: %v", err)
	}
	if env["GOMODCACHE"] != defaultCache {
		t.Fatalf("GOMODCACHE = %q, want %q", env["GOMODCACHE"], defaultCache)
	}
}

func goExecutable(t *testing.T) string {
	t.Helper()
	path, err := exec.LookPath("go")
	if err != nil {
		t.Skip(err)
	}
	return path
}

func TestWorkerConfinementSupportsSymlinkedPosseHome(t *testing.T) {
	f := newConfinementFixture(t)
	realHome := filepath.Join(f.root, "posse-data")
	if err := os.Rename(f.home, realHome); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realHome, f.home); err != nil {
		t.Fatal(err)
	}
	env := f.environment(t, "codex")
	if !strings.HasPrefix(env["CODEX_HOME"], realHome+string(filepath.Separator)) {
		t.Fatalf("CODEX_HOME = %q, want a directory under %q", env["CODEX_HOME"], realHome)
	}
	for _, path := range shimPolicy(t, env, "codex").Files {
		if !strings.HasPrefix(path, realHome+string(filepath.Separator)) {
			t.Fatalf("database file rule %q is not under the resolved Posse home %q", path, realHome)
		}
	}
}

func TestWorkerConfinementWritesOnlyTaskStateCachesAndDatabaseFiles(t *testing.T) {
	f := newConfinementFixture(t)
	env := f.environment(t, "codex")
	policy := shimPolicy(t, env, "codex")
	harnessHome := filepath.Join(f.taskHome, "harness-home")
	want := map[string]bool{f.sandbox: true, f.scratch: true, filepath.Join(f.taskHome, "scratch"): true, filepath.Join(harnessHome, "state"): true, env["GOCACHE"]: true, f.moduleCache: true, filepath.Join(f.root, "heavy"): true}
	if len(policy.Writable) != len(want) {
		t.Fatalf("writable directories = %v, want exactly %v", policy.Writable, want)
	}
	if env[heavy.LockDirEnv] != filepath.Join(f.root, "heavy") {
		t.Fatalf("Worker heavy lock directory = %q, want the granted %q", env[heavy.LockDirEnv], filepath.Join(f.root, "heavy"))
	}
	for _, path := range policy.Writable {
		if !want[path] {
			t.Fatalf("unexpected writable directory %q in %v", path, policy.Writable)
		}
	}
	wantFiles := []string{filepath.Join(f.home, "posse.db"), filepath.Join(f.home, "posse.db-wal"), filepath.Join(f.home, "posse.db-shm"), filepath.Join(f.taskHome, "report.md"), filepath.Join(f.taskHome, "findings.toon"), filepath.Join(f.taskHome, "findings.json")}
	if strings.Join(policy.Files, "\n") != strings.Join(wantFiles, "\n") {
		t.Fatalf("writable files = %v, want exactly %v", policy.Files, wantFiles)
	}
	if len(policy.LockDirectories) != 0 {
		t.Fatalf("codex policy grants lock directories %v", policy.LockDirectories)
	}
	if env["XDG_CACHE_HOME"] != filepath.Join(harnessHome, "state", "cache") {
		t.Fatalf("XDG_CACHE_HOME = %q, want private state", env["XDG_CACHE_HOME"])
	}
}

func TestWorkerConfinementKeepsCredentialsAndConfigOutsideWritableRules(t *testing.T) {
	f := newConfinementFixture(t)
	codexHome := filepath.Join(f.userHome, ".codex")
	if err := os.MkdirAll(filepath.Join(codexHome, "sessions"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{"auth.json": "secret", "config.toml": "model = \"m\"\n", "models_cache.json": "{}", "state_9.sqlite": ""} {
		if err := os.WriteFile(filepath.Join(codexHome, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := f.environment(t, "codex")
	config := env["CODEX_HOME"]
	state := filepath.Join(f.taskHome, "harness-home", "state", "CODEX_HOME")
	for name, contents := range map[string]string{"auth.json": "secret", "config.toml": "model = \"m\"\n"} {
		path := filepath.Join(config, name)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 != 0 {
			t.Fatalf("%s = %v, %v; want a read-only regular file", name, info, err)
		}
		if got, _ := os.ReadFile(path); string(got) != contents {
			t.Fatalf("%s = %q, want %q", name, got, contents)
		}
	}
	for name, target := range map[string]string{
		"sessions":                 filepath.Join(state, "sessions"),
		"state_9.sqlite":           filepath.Join(state, "state_9.sqlite"),
		"state_9.sqlite-wal":       filepath.Join(state, "state_9.sqlite-wal"),
		"state_5.sqlite":           filepath.Join(state, "state_5.sqlite"),
		"models_cache.json":        filepath.Join(state, "models_cache.json"),
		"thread-writer-locks":      filepath.Join(state, "thread-writer-locks"),
		"session_index.jsonl":      filepath.Join(state, "session_index.jsonl"),
		".sqlite-maintenance.lock": filepath.Join(state, ".sqlite-maintenance.lock"),
	} {
		if got, err := os.Readlink(filepath.Join(config, name)); err != nil || got != target {
			t.Fatalf("%s links to %q, %v; want %q", name, got, err, target)
		}
	}
	if got, _ := os.ReadFile(filepath.Join(state, "models_cache.json")); string(got) != "{}" {
		t.Fatalf("seeded models cache = %q", got)
	}
	if _, err := os.Lstat(filepath.Join(config, "auth.json.lock")); !os.IsNotExist(err) {
		t.Fatalf("a writable entry shadows the credential lock path: %v", err)
	}
	policy := shimPolicy(t, env, "codex")
	for _, protected := range []string{filepath.Join(config, "auth.json"), filepath.Join(config, "config.toml"), config} {
		for _, root := range policy.Writable {
			if pathWithin(root, protected) {
				t.Fatalf("protected path %s is inside writable rule %s", protected, root)
			}
		}
	}
}

func TestWorkerConfinementAllowsOnlyPrecreatedSignalArtifactFiles(t *testing.T) {
	f := newConfinementFixture(t)
	env := f.environment(t, "codex")
	policy := shimPolicy(t, env, "codex")
	want := []string{filepath.Join(f.taskHome, "report.md"), filepath.Join(f.taskHome, "findings.toon"), filepath.Join(f.taskHome, "findings.json")}
	attachmentScratch := filepath.Join(f.taskHome, "scratch")
	if !slices.Contains(policy.Writable, attachmentScratch) {
		t.Errorf("Task attachment scratch %s missing from writable rules: %v", attachmentScratch, policy.Writable)
	}
	for _, path := range want {
		if !slices.Contains(policy.Files, path) {
			t.Errorf("Signal artifact %s missing from exact-file rules: %v", path, policy.Files)
		}
		if _, err := os.Stat(path); err != nil {
			t.Errorf("Signal artifact %s not precreated: %v", path, err)
		}
	}
	for _, path := range policy.Writable {
		if path == f.taskHome || pathWithin(path, f.taskHome) && path != attachmentScratch && path != filepath.Join(f.taskHome, "harness-home", "state") {
			t.Errorf("unexpected Task directory write rule: %s", path)
		}
	}
}

func TestConfinedSignalArtifactChild(t *testing.T) {
	encoded := os.Getenv("POSSE_TEST_SIGNAL_POLICY")
	if encoded == "" {
		t.Skip("run by TestWorkerConfinementAllowsSignalArtifactWrites")
	}
	if os.Getenv(confine.MarkerEnv) == "" {
		var policy confine.Policy
		if err := json.Unmarshal([]byte(encoded), &policy); err != nil {
			t.Fatal(err)
		}
		t.Fatal(confine.Exec(policy, os.Args[0], []string{os.Args[0], "-test.run=^TestConfinedSignalArtifactChild$"}, os.Environ()))
	}
	taskHome := os.Getenv("POSSE_TEST_TASK_HOME")
	report := filepath.Join(taskHome, "report.md")
	if err := writeSignalFile(report, []byte("report")); err != nil {
		t.Fatalf("write precreated signal artifact: %v", err)
	}
	if err := writeFile(filepath.Join(taskHome, "scratch", "evidence.txt"), []byte("attachment")); err != nil {
		t.Fatalf("write Signal attachment: %v", err)
	}
	if err := writeReviewFindingsArtifact(store.Project{Name: "shop"}, store.Task{Seq: 1}, os.Getenv("POSSE_TEST_HOME"), []byte("{}")); err != nil {
		t.Fatalf("write Review findings artifact: %v", err)
	}
}

func TestWorkerConfinementAllowsSignalArtifactWrites(t *testing.T) {
	f := newConfinementFixture(t)
	env := f.environment(t, "codex")
	policy, err := json.Marshal(shimPolicy(t, env, "codex"))
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(os.Args[0], "-test.run=^TestConfinedSignalArtifactChild$")
	child.Env = append(os.Environ(), "TMPDIR="+f.scratch, "POSSE_TEST_SIGNAL_POLICY="+string(policy), "POSSE_TEST_TASK_HOME="+f.taskHome, "POSSE_TEST_HOME="+f.home)
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("confined Signal artifact write failed: %v\n%s", err, output)
	}
}

func TestConfinedSignalCLIChild(t *testing.T) {
	encoded := os.Getenv("POSSE_TEST_SIGNAL_POLICY")
	if encoded == "" {
		t.Skip("run by TestWorkerConfinementAllowsSignalCLIArtifacts")
	}
	if os.Getenv(confine.MarkerEnv) == "" {
		var policy confine.Policy
		if err := json.Unmarshal([]byte(encoded), &policy); err != nil {
			t.Fatal(err)
		}
		t.Fatal(confine.Exec(policy, os.Args[0], []string{os.Args[0], "-test.run=^TestConfinedSignalCLIChild$"}, os.Environ()))
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("POSSE_TEST_SIGNAL_ARGS")), &args); err != nil {
		t.Fatal(err)
	}
	_ = os.Setenv(workerHomeEnv, os.Getenv("POSSE_TEST_HOME"))
	_ = os.Setenv("HERDR_PANE_ID", "w2:p1")
	_ = os.Setenv("HERDR_WORKSPACE_ID", "w2")
	cli := New(os.Getenv("POSSE_TEST_HOME"), herdr.NewFake()).CLI()
	cli.Out = os.Stdout
	cli.ErrOut = os.Stderr
	if code := cli.Run(args); code != 0 {
		t.Fatalf("Signal CLI exited %d", code)
	}
	metadata := filepath.Join(os.Getenv("POSSE_TEST_TASK_HOME"), "worker-metadata.json")
	if err := os.WriteFile(metadata, []byte("unauthorized"), 0o600); err == nil {
		t.Errorf("confined Worker unexpectedly created arbitrary Task metadata: %s", metadata)
	} else if _, statErr := os.Lstat(metadata); !os.IsNotExist(statErr) {
		t.Errorf("arbitrary Task metadata exists after rejected write: %v", statErr)
	}
	for _, target := range []struct{ path, want string }{
		{filepath.Join(os.Getenv("POSSE_TEST_HOME"), "projects", "shop", "tasks", "t2", "report.md"), "other task"},
		{os.Getenv("POSSE_TEST_PROTECTED"), "secret"},
	} {
		if err := os.WriteFile(target.path, []byte("unauthorized"), 0o600); err == nil {
			t.Errorf("confined Worker unexpectedly wrote outside the Signal artifact boundary: %s", target.path)
		}
		if contents, err := os.ReadFile(target.path); err != nil || string(contents) != target.want {
			t.Errorf("protected file %s = %q, %v; want unchanged %q", target.path, contents, err, target.want)
		}
	}
}

func TestWorkerConfinementAllowsSignalCLIArtifacts(t *testing.T) {
	for _, variant := range []struct {
		name string
		args []string
	}{
		{name: "needs-decision findings", args: []string{"signal", "needs-decision", "Need review", "--findings", "findings.md"}},
		{name: "research report", args: []string{"signal", "done", "Research complete", "--report", "report.md", "--turn", "launch:1"}},
		{name: "research report attachment", args: []string{"signal", "done", "Research complete", "--report", "report.md", "--attach", "evidence.txt", "--turn", "launch:1"}},
	} {
		t.Run(variant.name, func(t *testing.T) {
			f := newConfinementFixture(t)
			db, err := store.Open(f.home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			ctx := context.Background()
			project, err := db.CreateProject(ctx, "shop", f.sandbox, "main")
			if err != nil {
				t.Fatal(err)
			}
			if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
				t.Fatal(err)
			}
			taskType := "research"
			if variant.name == "needs-decision findings" {
				taskType = "change"
			}
			taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: taskType, Title: "Signal confinement", State: store.StateSpawning, MergeMode: "local", Branch: "posse/t1", BaseRef: "main", WorktreePath: f.sandbox, HerdrWorkspaceID: "w2", PaneID: "w2:p1", PaneLabel: "posse:shop:t1"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.NextTaskLaunchWithIdentity(ctx, taskID, "worker", "test", true); err != nil {
				t.Fatal(err)
			}
			if err := db.Transition(ctx, taskID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
				t.Fatal(err)
			}
			for _, input := range []struct{ name, contents string }{{"findings.md", "task findings\n"}, {"report.md", "Task report\n"}, {"evidence.txt", "attachment\n"}} {
				if err := os.WriteFile(filepath.Join(f.scratch, input.name), []byte(input.contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			otherTask := filepath.Join(f.home, "projects", "shop", "tasks", "t2")
			if err := os.MkdirAll(otherTask, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(otherTask, "report.md"), []byte("other task"), 0o600); err != nil {
				t.Fatal(err)
			}
			protected := filepath.Join(f.userHome, ".pi", "agent", "auth.json")
			if err := os.MkdirAll(filepath.Dir(protected), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(protected, []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			env := f.environment(t, "pi")
			policy, err := json.Marshal(shimPolicy(t, env, "pi"))
			if err != nil {
				t.Fatal(err)
			}
			cliArgs := append([]string(nil), variant.args...)
			for i, arg := range cliArgs {
				if arg == "findings.md" || arg == "report.md" || arg == "evidence.txt" {
					cliArgs[i] = filepath.Join(f.scratch, arg)
				}
			}
			args, err := json.Marshal(cliArgs)
			if err != nil {
				t.Fatal(err)
			}
			child := exec.Command(os.Args[0], "-test.run=^TestConfinedSignalCLIChild$")
			child.Dir = f.sandbox
			for _, entry := range os.Environ() {
				if !strings.HasPrefix(entry, confine.MarkerEnv+"=") {
					child.Env = append(child.Env, entry)
				}
			}
			child.Env = append(child.Env, "TMPDIR="+f.scratch, "POSSE_TEST_SIGNAL_POLICY="+string(policy), "POSSE_TEST_TASK_HOME="+f.taskHome, "POSSE_TEST_HOME="+f.home, "POSSE_TEST_PROTECTED="+protected, "POSSE_TEST_SIGNAL_ARGS="+string(args), workerHomeEnv+"="+f.home, "HERDR_PANE_ID=w2:p1", "HERDR_WORKSPACE_ID=w2")
			if output, err := child.CombinedOutput(); err != nil {
				t.Fatalf("confined Signal CLI failed: %v\n%s", err, output)
			}
			taskArtifacts := filepath.Join(f.home, "projects", "shop", "tasks", "t1")
			switch variant.name {
			case "needs-decision findings":
				if contents, err := os.ReadFile(filepath.Join(taskArtifacts, "findings.toon")); err != nil || string(contents) != "task findings\n" {
					t.Fatalf("findings artifact = %q, %v", contents, err)
				}
			case "research report", "research report attachment":
				if contents, err := os.ReadFile(filepath.Join(taskArtifacts, "report.md")); err != nil || string(contents) != "Task report\n" {
					t.Fatalf("report artifact = %q, %v", contents, err)
				}
				if variant.name == "research report attachment" {
					if contents, err := os.ReadFile(filepath.Join(taskArtifacts, "scratch", "evidence.txt")); err != nil || string(contents) != "attachment\n" {
						t.Fatalf("attachment artifact = %q, %v", contents, err)
					}
				}
			}
		})
	}
}

func TestWorkerConfinementGivesPiLockDirectoriesOnly(t *testing.T) {
	f := newConfinementFixture(t)
	agent := filepath.Join(f.userHome, ".pi", "agent")
	if err := os.MkdirAll(filepath.Join(agent, "extensions"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agent, "auth.json"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := f.environment(t, "pi")
	policy := shimPolicy(t, env, "pi")
	if len(policy.LockDirectories) != 1 || policy.LockDirectories[0] != env["PI_CODING_AGENT_DIR"] {
		t.Fatalf("pi lock directories = %v, want only %s", policy.LockDirectories, env["PI_CODING_AGENT_DIR"])
	}
	if got, err := os.Readlink(filepath.Join(env["PI_CODING_AGENT_DIR"], "extensions")); err != nil || got != filepath.Join(agent, "extensions") {
		t.Fatalf("pi extensions link to %q, %v; want the User's read-only extensions", got, err)
	}
}

func TestWorkerConfinementRefusesSymlinkedDatabaseFile(t *testing.T) {
	f := newConfinementFixture(t)
	outside := filepath.Join(f.root, "outside-wal")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(f.home, "posse.db-wal")); err != nil {
		t.Fatal(err)
	}
	env, err := workerConfinementEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "codex", "auto", 1, nil)
	if err == nil || !strings.Contains(err.Error(), "posse.db-wal") {
		t.Fatalf("symlinked database file = %v, %v; want a refusal naming posse.db-wal", env, err)
	}
	if _, err := os.Stat(filepath.Join(f.taskHome, "harness-home", "bin", "codex")); !os.IsNotExist(err) {
		t.Fatalf("shim was written despite the refused policy: %v", err)
	}
}

func TestProtectedHarnessPathsMustStayOutsideWritableRules(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, "task", "harness-home", "config")
	credential := filepath.Join(config, "auth.json")
	if err := checkProtectedOutsideWritable([]string{credential, config}, []string{filepath.Join(root, "sandbox"), filepath.Join(root, "task", "harness-home", "state")}); err != nil {
		t.Fatalf("separate writable state = %v", err)
	}
	for _, writable := range []string{config, filepath.Join(root, "task"), filepath.Join(root, "task", "harness-home")} {
		if err := checkProtectedOutsideWritable([]string{credential, config}, []string{writable}); err == nil {
			t.Fatalf("writable rule %s covering the credential was accepted", writable)
		}
	}
}

func TestBuiltinFullPipelineWorkersFallBackOrRefuseInStrictMode(t *testing.T) {
	f := newConfinementFixture(t)
	service := &Service{Herdr: herdr.New(), ConfineWorkers: true}
	builtin := &taskplan.Plan{Review: "full-pipeline", ReviewProvider: "builtin"}
	env, err := service.workerLaunchEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "codex", "", "auto", 1, builtin, nil)
	if err != nil || env["PATH"] != "" || env["GOTELEMETRY"] != "off" {
		t.Fatalf("auto built-in full-pipeline environment = %#v, %v; want the unconfined guard fallback", env, err)
	}
	if _, err := service.workerLaunchEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "codex", "", "strict", 1, builtin, nil); err == nil || !strings.Contains(err.Error(), "private candidates") {
		t.Fatalf("strict built-in full-pipeline launch = %v; want a refusal", err)
	}
	greenhouse := &taskplan.Plan{Review: "full-pipeline", ReviewProvider: "greenhouse"}
	env, err = service.workerLaunchEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "codex", "", "strict", 1, greenhouse, nil)
	if err != nil || !strings.Contains(env["PATH"], "harness-home") {
		t.Fatalf("Greenhouse full-pipeline environment = %#v, %v; want confinement", env, err)
	}
}

func TestConfinedWorkerAcquiresEveryLockFile(t *testing.T) {
	f := newConfinementFixture(t)
	repository := filepath.Join(f.root, "repository")
	worktree := filepath.Join(f.root, "worktree")
	runConfinementGit(t, f.root, "init", "--quiet", "--initial-branch=main", repository)
	runConfinementGit(t, repository, "config", "user.name", "Worker Test")
	runConfinementGit(t, repository, "config", "user.email", "worker@example.test")
	runConfinementGit(t, repository, "commit", "--quiet", "--allow-empty", "-m", "initial")
	runConfinementGit(t, repository, "worktree", "add", "--quiet", "-b", "posse/t1", worktree)
	env, err := workerConfinementEnvironment(f.home, worktree, f.scratch, f.taskHome, "codex", "auto", 7, []workerGitRepository{{sandbox: worktree, root: repository}})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := json.Marshal(shimPolicy(t, env, "codex"))
	if err != nil {
		t.Fatal(err)
	}
	commonDir := confinementGitOutput(t, repository, "rev-parse", "--path-format=absolute", "--git-common-dir")
	locks := []string{
		filepath.Join(f.home, "posse.db.mount-lock"),
		filepath.Join(f.home, "posse.db.migrate.lock"),
		filepath.Join(f.home, "posse.db.project-7.snapshot.lock"),
		filepath.Join(f.taskHome, "task.toml.lock"),
		filepath.Join(commonDir, "posse-fetch.lock"),
		filepath.Join(commonDir, "posse-sync.lock"),
	}
	child := exec.Command(os.Args[0], "-test.run=^TestConfinedLockChild$")
	child.Env = append(os.Environ(), "TMPDIR="+f.scratch, "POSSE_TEST_LOCK_POLICY="+string(policy), "POSSE_TEST_LOCK_PATHS="+strings.Join(locks, "\n"))
	if output, err := child.CombinedOutput(); err != nil {
		t.Fatalf("confined Worker could not take every Posse lock: %v\n%s", err, output)
	}
}

// TestConfinedLockChild applies the Worker policy, then re-executes itself to
// take each lock the way a confined `posse` command does.
func TestConfinedLockChild(t *testing.T) {
	encoded := os.Getenv("POSSE_TEST_LOCK_POLICY")
	if encoded == "" {
		t.Skip("run by TestConfinedWorkerAcquiresEveryLockFile")
	}
	if os.Getenv(confine.MarkerEnv) == "" {
		var policy confine.Policy
		if err := json.Unmarshal([]byte(encoded), &policy); err != nil {
			t.Fatal(err)
		}
		t.Fatal(confine.Exec(policy, os.Args[0], []string{os.Args[0], "-test.run=^TestConfinedLockChild$"}, os.Environ()))
	}
	for _, path := range strings.Split(os.Getenv("POSSE_TEST_LOCK_PATHS"), "\n") {
		file, err := store.OpenLockFile(path)
		if err != nil {
			t.Errorf("open %s: %v", path, err)
			continue
		}
		flags, err := unix.FcntlInt(file.Fd(), unix.F_GETFL, 0)
		if err != nil || flags&unix.O_ACCMODE != unix.O_RDONLY {
			t.Errorf("confined lock file %s access mode = %#x, %v; want read-only", path, flags&unix.O_ACCMODE, err)
		}
		if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Errorf("exclusive lock %s: %v", path, err)
		}
		if second, err := store.OpenLockFile(path); err != nil {
			t.Errorf("open %s again: %v", path, err)
		} else {
			if err := unix.Flock(int(second.Fd()), unix.LOCK_EX|unix.LOCK_NB); !errors.Is(err, unix.EWOULDBLOCK) {
				t.Errorf("second exclusive lock %s = %v, want EWOULDBLOCK", path, err)
			}
			_ = second.Close()
		}
		_ = file.Close()
	}
}

func TestTestHerdrEnvironmentDoesNotSkipConfinement(t *testing.T) {
	f := newConfinementFixture(t)
	t.Setenv("POSSE_TEST_HERDR", "1")
	t.Setenv("POSSE_TEST_CONFINE", "")
	service := &Service{Herdr: herdr.New(), ConfineWorkers: true}
	for _, mode := range []string{"auto", "strict"} {
		env, err := service.workerLaunchEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "codex", "", mode, 1, &taskplan.Plan{}, nil)
		if err != nil {
			t.Fatalf("%s launch environment: %v", mode, err)
		}
		if env["CODEX_HOME"] == "" || !strings.Contains(env["PATH"], filepath.Join("harness-home", "bin")) {
			t.Fatalf("%s mode with POSSE_TEST_HERDR=1 launched unconfined: %v", mode, env)
		}
	}
}

// refusesFIFOWithoutBlocking runs launch, which must refuse the FIFO at fifo
// naming want, instead of blocking until a writer opens it.
func refusesFIFOWithoutBlocking(t *testing.T, fifo, want string, launch func() error) {
	t.Helper()
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- launch() }()
	select {
	case err := <-result:
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("FIFO at %s = %v; want a refusal naming %s", fifo, err, want)
		}
	case <-time.After(2 * time.Second):
		if writer, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			_ = writer.Close()
		}
		t.Fatalf("Worker launch blocked opening the FIFO at %s instead of refusing it", fifo)
	}
}

func TestWorkerConfinementRefusesFIFODatabaseFileWithoutBlocking(t *testing.T) {
	f := newConfinementFixture(t)
	refusesFIFOWithoutBlocking(t, filepath.Join(f.home, "posse.db-wal"), "posse.db-wal", func() error {
		_, err := workerConfinementEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "codex", "auto", 1, nil)
		return err
	})
}

func TestWorkerConfinementRefusesFIFOUserCredentialWithoutBlocking(t *testing.T) {
	f := newConfinementFixture(t)
	userDir := filepath.Join(f.userHome, ".codex")
	if err := os.MkdirAll(userDir, 0o700); err != nil {
		t.Fatal(err)
	}
	refusesFIFOWithoutBlocking(t, filepath.Join(userDir, "auth.json"), "auth.json", func() error {
		_, err := workerConfinementEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "codex", "auto", 1, nil)
		return err
	})
}

func TestWorkerGitMetadataRefusesFIFOBackPointerWithoutBlocking(t *testing.T) {
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	worktree := filepath.Join(root, "worktree")
	runConfinementGit(t, root, "init", "--quiet", "--initial-branch=main", repository)
	runConfinementGit(t, repository, "config", "user.name", "Worker Test")
	runConfinementGit(t, repository, "config", "user.email", "worker@example.test")
	runConfinementGit(t, repository, "commit", "--quiet", "--allow-empty", "-m", "initial")
	runConfinementGit(t, repository, "worktree", "add", "--quiet", "-b", "posse/t1", worktree)
	backPointer := filepath.Join(confinementGitOutput(t, worktree, "rev-parse", "--path-format=absolute", "--absolute-git-dir"), "gitdir")
	if err := os.Remove(backPointer); err != nil {
		t.Fatal(err)
	}
	refusesFIFOWithoutBlocking(t, backPointer, "gitdir", func() error {
		_, err := workerGitMetadataDirectories([]workerGitRepository{{sandbox: worktree, root: repository}})
		return err
	})
}

// A relaunch can switch a Task between confined and unconfined launches
// (rollback, sandbox.confine = auto on a kernel without Landlock). Claude then
// resumes from whichever config directory the launch uses.
func TestRelaunchMovesClaudeSessionBetweenConfinedAndUnconfinedLaunches(t *testing.T) {
	f := newConfinementFixture(t)
	const session = "9030f712-cdfe-4ed4-bccd-e1a54472a9cd"
	project := filepath.Join(".claude", "projects", "-sandbox")
	userTranscript := filepath.Join(f.userHome, project, session+".jsonl")
	userToolResult := filepath.Join(f.userHome, project, session, "tool-results", "r1.txt")
	for path, contents := range map[string]string{userTranscript: "unconfined turn\n", userToolResult: "result\n"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(userTranscript, old, old); err != nil {
		t.Fatal(err)
	}
	launch := func(confined bool) map[string]string {
		t.Helper()
		service := &Service{Herdr: herdr.New(), ConfineWorkers: confined}
		env, err := service.workerLaunchEnvironment(f.home, f.sandbox, f.scratch, f.taskHome, "claude", session, "auto", 1, &taskplan.Plan{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return env
	}

	env := launch(true)
	privateProject := filepath.Join(env["CLAUDE_CONFIG_DIR"], "projects", "-sandbox")
	privateTranscript := filepath.Join(privateProject, session+".jsonl")
	if got, err := os.ReadFile(privateTranscript); err != nil || string(got) != "unconfined turn\n" {
		t.Fatalf("confined relaunch transcript = %q, %v; want the unconfined session", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(privateProject, session, "tool-results", "r1.txt")); err != nil || string(got) != "result\n" {
		t.Fatalf("confined relaunch tool result = %q, %v; want the unconfined session's", got, err)
	}

	if err := os.WriteFile(privateTranscript, []byte("unconfined turn\nconfined turn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A relaunch from a pane that a confined launch configured still exports
	// the private config directory.
	t.Setenv("CLAUDE_CONFIG_DIR", env["CLAUDE_CONFIG_DIR"])
	env = launch(false)
	if value, ok := env["CLAUDE_CONFIG_DIR"]; !ok || value != "" || strings.Contains(env["PATH"], "harness-home") || env["PATH"] == "" {
		t.Fatalf("unconfined relaunch keeps the private Claude config directory or confinement shim: %v", env)
	}
	if got, err := os.ReadFile(userTranscript); err != nil || string(got) != "unconfined turn\nconfined turn\n" {
		t.Fatalf("unconfined relaunch transcript = %q, %v; want the confined session", got, err)
	}
}
