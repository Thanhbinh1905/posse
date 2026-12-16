package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/dispatch"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"golang.org/x/sys/unix"
)

type workerFixture struct {
	root, repo, home, sandbox string
	project                   store.Project
}

func newWorkerFixture(t *testing.T) workerFixture {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	sandbox := filepath.Join(home, "pool", "shop", "sandbox-1")
	gitTest(t, repo, "worktree", "add", "--detach", sandbox)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	project, err := db.CreateProject(ctx, "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(ctx, project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "change", Title: "Work", State: store.StateActive, MergeMode: "local", PaneID: "w2:p1", WorktreePath: sandbox})
	if err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, db, taskID, "working"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO mounts(project_id,n,path,state,task_id,acquired_at,released_at) VALUES(?,?,?,?,?,0,0)`, project.ID, 1, sandbox, "held", taskID); err != nil {
		t.Fatal(err)
	}
	return workerFixture{root: root, repo: repo, home: home, sandbox: sandbox, project: project}
}

func decodeCLIJSON(t *testing.T, output string) []byte {
	t.Helper()
	value, err := axi.DecodeCLIOutput(output)
	if err != nil {
		t.Fatalf("decode CLI output: %v: %s", err, output)
	}
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		t.Fatalf("encode decoded CLI output: %v", err)
	}
	return bytes.TrimSpace(encoded.Bytes())
}

func normalizeAgentCLIArgs(root *axi.Command, args []string) ([]string, bool, bool) {
	command := root
	for _, arg := range args {
		if strings.HasPrefix(arg, "-") {
			continue
		}
		for _, child := range command.Subcommands {
			if child.Name == arg {
				command = child
				break
			}
		}
	}
	if command.HumanOutput || command.MachineJSON {
		return args, false, false
	}
	actualArgs := make([]string, 0, len(args))
	changed := false
	for i := 0; i < len(args); i++ {
		if args[i] == "--json" || strings.HasPrefix(args[i], "--format=") {
			changed = true
			continue
		}
		if args[i] == "--format" {
			changed = true
			i++
			continue
		}
		actualArgs = append(actualArgs, args[i])
	}
	return actualArgs, true, changed
}

func runCLI(t *testing.T, service *Service, args ...string) (int, string) {
	t.Helper()
	var output bytes.Buffer
	cli := service.CLI()
	cli.Out, cli.ErrOut = &output, &output
	actualArgs, agentOnly, changed := normalizeAgentCLIArgs(cli.Root, args)
	code := cli.Run(actualArgs)
	text := output.String()
	if agentOnly && changed {
		text = string(decodeCLIJSON(t, text))
	}
	return code, text
}

func TestWorkerShowFullWorksWithReadOnlyStore(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Setenv(workerHomeEnv, fixture.home)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.sandbox)
	previousProcRoot := procRoot
	procRoot = fakeProc(t, fixture.sandbox, []string{"PI_CODING_AGENT=1", workerHomeEnv + "=" + fixture.home, "HERDR_PANE_ID=w2:p1"})
	t.Cleanup(func() { procRoot = previousProcRoot })

	code, output := runCLI(t, testService(fixture.home, herdr.NewFake()), "show", "t1", "--full")
	if code != 0 || !strings.Contains(output, "launch_identity_history_known:") || !strings.Contains(output, "signals:") {
		t.Fatalf("Worker show --full failed or omitted full Task details: code=%d output=%s", code, output)
	}
}

func TestWorkerCanReadOwnTaskWithoutWorkerHomeMarker(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Setenv(workerHomeEnv, "")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w2:p1")
	t.Chdir(fixture.sandbox)
	previousProcRoot := procRoot
	procRoot = fakeProc(t, fixture.sandbox, []string{"PI_CODING_AGENT=1", "HERDR_PANE_ID=w2:p1"})
	t.Cleanup(func() { procRoot = previousProcRoot })

	service := testService(fixture.home, herdr.NewFake())
	if code, output := runCLI(t, service, "show", "t1"); code != 0 {
		t.Fatalf("Worker without POSSE_WORKER_HOME could not inspect its Task: code=%d output=%s", code, output)
	}
}

func TestStatusReportsHeavyWaitAndSurvivingHolderPID(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Setenv("POSSE_HEAVY_LOCK_DIR", "")
	t.Chdir(fixture.sandbox)
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("POSSE_TASK_ID", "")
	lockDir := filepath.Join(runtimeDir, "posse", "heavy")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	wait := fmt.Sprintf(`{"pid":%d,"home":%q,"project":"shop","task":"t1"}`, os.Getpid(), fixture.home)
	if err := os.WriteFile(filepath.Join(lockDir, "wait-424242.json"), []byte(wait), 0o600); err != nil {
		t.Fatal(err)
	}
	lock, err := os.OpenFile(filepath.Join(lockDir, "cpu-0.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	holder := fmt.Sprintf(`{"pid":%d,"project":"other","task":"t8","command":"go test"}`, os.Getpid())
	if err := os.WriteFile(filepath.Join(lockDir, "cpu-0.json"), []byte(holder), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output := runCLI(t, testService(fixture.home, nil), "status", "--json")
	if code != 0 || !strings.Contains(output, `"waiting":"heavy slot"`) || !strings.Contains(output, fmt.Sprintf("pid %d", os.Getpid())) {
		t.Fatalf("status exit=%d output=%s", code, output)
	}
}

func TestWorkerProtocolRequiresIsolatedExperiments(t *testing.T) {
	protocol := workerProtocol("/tmp/posse", store.Project{Name: "shop"}, store.Task{Seq: 3, Type: "change", MergeMode: "local"}, dispatch.Brief{DoneWhen: "done"}, "/tmp/launch.md", "/tmp/posse/scratch/shop/t3", "none")
	for _, want := range []string{"# Worker protocol", "isolated Herdr server", "POSSE_HOME under a temp dir", "never touch panes, tabs or workspaces you did not create", "Wrap heavy commands, including multi-package `go test`, every `-race` run, `scripts/preflight.sh` and E2E shard runs, with `posse heavy -- <command>`", "Wrap Greenhouse `cmd/eval run`, `judge` and `fix-run` with `posse heavy --class reviewer -- <command>`", "Files passed to `--findings`, `--report` and `--attach` may be in this Worker's worktree or this Task's scratch directory (`/tmp/posse/scratch/shop/t3`); relative paths resolve against the shell's current directory, and paths outside those locations are refused. Scratch attachments are saved under the Task Report's `scratch/` directory"} {
		if !strings.Contains(protocol, want) {
			t.Fatalf("Worker protocol lacks %q:\n%s", want, protocol)
		}
	}
}

func TestProjectRemoveUnregistersOnlyEmptyProjects(t *testing.T) {
	fixture := newWorkerFixture(t)
	stray := filepath.Join(fixture.root, "stray")
	initRepo(t, stray)
	db, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	strayProject, err := db.CreateProject(context.Background(), "stray", stray, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), strayProject.ID, "w9", "w9:p1", "posse:stray:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	strayHome := filepath.Join(fixture.home, "projects", "stray")
	if err := os.MkdirAll(strayHome, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(strayHome, "lead.md"), []byte("lead\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(fixture.root)
	fake := herdr.NewFake()
	service := testService(fixture.home, fake)

	if code, output := runCLI(t, service, "project", "remove", "shop", "--yes"); code == 0 || !strings.Contains(output, "project_not_empty") {
		t.Fatalf("removed a Project with Tasks: code=%d output=%s", code, output)
	}
	fake.SnapshotValue = herdr.Snapshot{Panes: []herdr.Pane{{PaneID: "w9:p1", Label: "posse:stray:lead", Agent: "claude"}}}
	if code, output := runCLI(t, service, "project", "remove", "stray", "--yes"); code == 0 || !strings.Contains(output, "lead_running") {
		t.Fatalf("removed a Project with a live Lead: code=%d output=%s", code, output)
	}
	fake.SnapshotValue = herdr.Snapshot{}
	if code, output := runCLI(t, service, "project", "remove", "stray"); code != 0 || !strings.Contains(output, "removed: false") {
		t.Fatalf("dry run failed: code=%d output=%s", code, output)
	}
	if _, err := os.Stat(strayHome); err != nil {
		t.Fatalf("dry run deleted the Project home: %v", err)
	}
	if code, output := runCLI(t, service, "project", "remove", "stray", "--yes"); code != 0 || !strings.Contains(output, "removed: true") {
		t.Fatalf("remove failed: code=%d output=%s", code, output)
	}
	if _, err := os.Stat(strayHome); !os.IsNotExist(err) {
		t.Fatalf("Project home survived removal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stray, "README.md")); err != nil {
		t.Fatalf("removal touched the repository: %v", err)
	}
	observer, err := store.Open(fixture.home)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	if _, err := observer.ProjectByName(context.Background(), "stray"); !store.IsNotFound(err) {
		t.Fatalf("stray Project is still registered: %v", err)
	}
	if _, err := observer.ProjectByName(context.Background(), "shop"); err != nil {
		t.Fatalf("removal touched another Project: %v", err)
	}
}

// fakeProc builds a /proc tree where this process descends from a shell
// (pid 50) that descends from an agent (pid 20).
func fakeProc(t *testing.T, agentCWD string, agentEnv []string) string {
	t.Helper()
	root := t.TempDir()
	write := func(pid, parent int, cwd string, env []string) {
		directory := filepath.Join(root, strconv.Itoa(pid))
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "stat"), []byte(fmt.Sprintf("%d (proc name) S %d 0 0", pid, parent)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "environ"), []byte(strings.Join(env, "\x00")+"\x00"), 0o600); err != nil {
			t.Fatal(err)
		}
		if cwd != "" {
			if err := os.Symlink(cwd, filepath.Join(directory, "cwd")); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(os.Getpid(), 50, "/", nil)
	write(50, 20, "/", []string{"PATH=/usr/bin"})
	write(20, 1, agentCWD, agentEnv)
	return root
}

func TestWorkerIdentitySurvivesRemovedEnvironmentAndCwd(t *testing.T) {
	fixture := newWorkerFixture(t)
	t.Chdir(fixture.root)
	t.Setenv(workerHomeEnv, "")
	for _, testCase := range []struct {
		name string
		cwd  string
		env  []string
	}{
		{"marker", "/", []string{workerHomeEnv + "=" + fixture.home}},
		{"sandbox", filepath.Join(fixture.sandbox, "internal"), nil},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			if err := os.MkdirAll(filepath.Join(fixture.sandbox, "internal"), 0o700); err != nil {
				t.Fatal(err)
			}
			previous := procRoot
			procRoot = fakeProc(t, testCase.cwd, testCase.env)
			t.Cleanup(func() { procRoot = previous })
			service := testService(fixture.home, herdr.NewFake())
			if !service.workerCaller(context.Background(), fixture.home) {
				t.Fatal("workerCaller missed the Worker ancestor")
			}
			if service.workerCaller(context.Background(), filepath.Join(fixture.root, "other-home")) {
				t.Fatal("a Worker ancestor made this process a Worker of another home")
			}
		})
	}
	previous := procRoot
	procRoot = fakeProc(t, "/", []string{"PATH=/usr/bin"})
	t.Cleanup(func() { procRoot = previous })
	if testService(fixture.home, herdr.NewFake()).workerCaller(context.Background(), fixture.home) {
		t.Fatal("a process with no Worker ancestor was taken for a Worker")
	}
}

func TestMigrationGateAllowsOnlyTheInstalledBuildOutsideWorkers(t *testing.T) {
	fixture := newWorkerFixture(t)
	path := filepath.Join(fixture.home, "posse.db")
	t.Chdir(fixture.root)
	service := testService(fixture.home, herdr.NewFake())
	if err := service.MigrationGate(path, []int64{13}, false); err != nil {
		t.Fatalf("a home without setup.json refused migration: %v", err)
	}
	if err := writeSetupManifest(filepath.Join(fixture.home, setupManifestName), setupManifest{Version: "1", Binary: "/opt/posse/bin/posse"}); err != nil {
		t.Fatal(err)
	}
	if err := service.MigrationGate(path, []int64{13}, false); err == nil || !strings.Contains(err.Error(), "only the installed posse") {
		t.Fatalf("a foreign build may migrate the home: %v", err)
	}
	if err := service.MigrationGate(path, []int64{13}, true); err != nil {
		t.Fatalf("the User could not force a migration: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSetupManifest(filepath.Join(fixture.home, setupManifestName), setupManifest{Version: "1", Binary: self}); err != nil {
		t.Fatal(err)
	}
	if err := service.MigrationGate(path, []int64{13}, false); err != nil {
		t.Fatalf("the installed build could not migrate: %v", err)
	}
	t.Setenv(workerHomeEnv, fixture.home)
	for _, forced := range []bool{false, true} {
		var schema *store.SchemaError
		if err := service.MigrationGate(path, []int64{13}, forced); !errors.As(err, &schema) || schema.Code != "migration_refused" {
			t.Fatalf("a Worker may migrate its home (forced=%v): %v", forced, err)
		}
	}
}
