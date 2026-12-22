package app

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

const maxAppTestShards = 8

var appTestSingleProcessFlags = []string{
	"test.run", "test.list", "test.bench", "test.fuzz", "test.skip",
	"test.coverprofile", "test.gocoverdir", "test.cpuprofile", "test.memprofile", "test.blockprofile", "test.mutexprofile", "test.trace",
	"test.failfast", "test.shuffle",
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-test.") {
		fmt.Fprintf(os.Stderr, "app.test refuses to run CLI command %q\n", os.Args[1])
		os.Exit(2)
	}
	if code, sharded := runAppTestShards(); sharded {
		os.Exit(code)
	}
	for _, entry := range os.Environ() {
		key, _, ok := strings.Cut(entry, "=")
		if ok && (strings.HasPrefix(key, "HERDR_") || agentEnvironmentKey(key)) {
			_ = os.Unsetenv(key)
		}
	}
	_ = os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	_ = os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	_ = os.Unsetenv(workerHomeEnv)
	persistUserShellPath = false
	tmpRoot := os.TempDir()
	reapAbandonedAppTestRuns(tmpRoot)
	runRoot, err := os.MkdirTemp(tmpRoot, "posse-app-test-run-")
	if err != nil {
		panic(err)
	}
	var lock *os.File
	cleanupSetupFailure := func(cause error) {
		if lock != nil {
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
			_ = lock.Close()
		}
		_ = removeAppTestRun(runRoot)
		panic(cause)
	}
	lock, err = os.OpenFile(filepath.Join(runRoot, ".lock"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		cleanupSetupFailure(err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		cleanupSetupFailure(err)
	}
	if os.Getenv("GOCACHE") == "" || os.Getenv("GOMODCACHE") == "" {
		output, err := exec.Command("go", "env", "-json", "GOCACHE", "GOMODCACHE").Output()
		if err != nil {
			cleanupSetupFailure(err)
		}
		var caches map[string]string
		if err := json.Unmarshal(output, &caches); err != nil {
			cleanupSetupFailure(err)
		}
		for name, value := range caches {
			_ = os.Setenv(name, value)
		}
	}
	for name, directory := range map[string]string{
		"HOME": "home", "POSSE_HOME": "posse", "XDG_CONFIG_HOME": "xdg",
		"CLAUDE_CONFIG_DIR": "claude", "CODEX_HOME": "codex", "PI_CODING_AGENT_DIR": "pi",
	} {
		path := filepath.Join(runRoot, directory)
		if err := os.MkdirAll(path, 0o700); err != nil {
			cleanupSetupFailure(err)
		}
		_ = os.Setenv(name, path)
	}
	bin := filepath.Join(runRoot, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		cleanupSetupFailure(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "greenhouse"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		cleanupSetupFailure(err)
	}
	_ = os.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	code := m.Run()
	reapAbandonedAppTestRuns(tmpRoot)
	_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	_ = lock.Close()
	if err := removeAppTestRun(runRoot); err != nil {
		fmt.Fprintln(os.Stderr, "remove app test run:", err)
		code = 1
	}
	os.Exit(code)
}

func reapAbandonedAppTestRuns(parent string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "posse-app-test-run-") {
			continue
		}
		root := filepath.Join(parent, entry.Name())
		lockPath := filepath.Join(root, ".lock")
		info, err := os.Lstat(lockPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		lock, err := os.OpenFile(lockPath, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
			if err := removeAppTestRun(root); err != nil {
				fmt.Fprintln(os.Stderr, "reap stale app test run:", err)
			}
			_ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
		}
		_ = lock.Close()
	}
}

func removeAppTestRun(root string) error {
	if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode().Perm()&0o700 != 0o700 {
			return os.Chmod(path, info.Mode().Perm()|0o700)
		}
		return nil
	}); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.RemoveAll(root)
}

func initRepo(t *testing.T, root string) {
	t.Helper()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, root, "init", "-b", "main")
	gitTest(t, root, "config", "user.name", "Posse Test")
	gitTest(t, root, "config", "user.email", "posse@example.test")
	if err := os.WriteFile(filepath.Join(root, "README.md"), []byte("test\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, root, "add", "README.md")
	gitTest(t, root, "commit", "-m", "initial")
}

func openStore(t *testing.T, home string) *store.DB {
	t.Helper()
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestRepo(t *testing.T) (repo, home string) {
	t.Helper()
	root := t.TempDir()
	repo = filepath.Join(root, "repo")
	initRepo(t, repo)
	return repo, filepath.Join(root, "posse")
}

func newShopProject(t *testing.T) (repo, home string, db *store.DB, project store.Project) {
	t.Helper()
	repo, home = newTestRepo(t)
	db = openStore(t, home)
	project, err := db.CreateProject(t.Context(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	return repo, home, db, project
}

func gitTest(t *testing.T, cwd string, args ...string) string {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", cwd}, args...)...)
	command.Env = []string{}
	for _, entry := range os.Environ() {
		key, _, found := strings.Cut(entry, "=")
		if found && (key == "GIT_CONFIG_GLOBAL" || key == "GIT_CONFIG_NOSYSTEM") {
			continue
		}
		command.Env = append(command.Env, entry)
	}
	command.Env = append(command.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

func installTestHarness(t *testing.T, root, command string) {
	t.Helper()
	bin := filepath.Join(root, "harness-bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, command), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func testService(home string, adapter herdr.Adapter) *Service {
	service := New(home, adapter)
	service.herdrContext = hasHerdrEnvironment
	service.taskContainmentSetup = func(context.Context, store.Task, string) error { return nil }
	return service
}

func guardGitProcesses(t *testing.T, root string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		return
	}
	t.Cleanup(func() {
		for _, process := range repositoryGitProcesses(root) {
			t.Errorf("git process outlived repository %s: %s", root, process)
		}
	})
}

func repositoryGitProcesses(root string) []string {
	root, _ = filepath.Abs(root)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	entries, _ := os.ReadDir("/proc")
	var found []string
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err != nil || pid < 2 {
			continue
		}
		proc := filepath.Join("/proc", entry.Name())
		comm, _ := os.ReadFile(filepath.Join(proc, "comm"))
		if !strings.HasPrefix(strings.TrimSpace(string(comm)), "git") {
			continue
		}
		args, _ := os.ReadFile(filepath.Join(proc, "cmdline"))
		cwd, _ := os.Readlink(filepath.Join(proc, "cwd"))
		paths := append(strings.Split(string(args), "\x00"), cwd)
		for _, path := range paths {
			if path == root || strings.HasPrefix(path, root+string(os.PathSeparator)) {
				found = append(found, entry.Name()+" "+strings.ReplaceAll(string(args), "\x00", " "))
				break
			}
		}
	}
	return found
}

func appTestRunsInOneProcess(flags *flag.FlagSet) bool {
	for _, name := range appTestSingleProcessFlags {
		if selected := flags.Lookup(name); selected.Value.String() != selected.DefValue {
			return true
		}
	}
	return false
}

func runAppTestShards() (int, bool) {
	flag.Parse()
	if appTestRunsInOneProcess(flag.CommandLine) {
		return 0, false
	}
	shardCount := min(runtime.GOMAXPROCS(0), maxAppTestShards)
	if shardCount < 2 {
		return 0, false
	}
	listed, err := exec.Command(os.Args[0], "-test.list=.").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "list app tests:", err)
		return 1, true
	}
	var mu sync.Mutex
	var wait sync.WaitGroup
	code := 0
	for _, shard := range appTestShards(strings.Fields(string(listed)), shardCount) {
		wait.Go(func() {
			command := exec.Command(os.Args[0], appTestShardArgs(os.Args[1:], shard)...)
			var output bytes.Buffer
			command.Stdout, command.Stderr = &output, &output
			err := command.Run()
			mu.Lock()
			defer mu.Unlock()
			_, _ = os.Stdout.WriteString(withoutFinalTestStatus(output.String()))
			if err != nil {
				code = 1
			}
		})
	}
	wait.Wait()
	status := "PASS"
	if code != 0 {
		status = "FAIL"
	}
	if flag.Lookup("test.v").Value.String() == "test2json" {
		status = "\x16" + status
	}
	fmt.Println(status)
	return code, true
}

func appTestShards(tests []string, count int) [][]string {
	shards := make([][]string, min(count, len(tests)))
	for i, test := range tests {
		shards[i%len(shards)] = append(shards[i%len(shards)], test)
	}
	return shards
}

func appTestShardArgs(args, tests []string) []string {
	var shardArgs []string
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-test.testlogfile") {
			shardArgs = append(shardArgs, arg)
		}
	}
	return append(shardArgs, "-test.run=^("+strings.Join(tests, "|")+")$")
}

func withoutFinalTestStatus(output string) string {
	body := strings.TrimSuffix(output, "\n")
	cut := strings.LastIndex(body, "\n") + 1
	switch strings.TrimPrefix(body[cut:], "\x16") {
	case "PASS", "FAIL":
		return body[:cut]
	}
	return output
}
