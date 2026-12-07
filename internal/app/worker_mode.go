package app

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/store"
)

// workerHomeEnv is set in every Worker pane to the posse home that owns it.
const workerHomeEnv = "POSSE_WORKER_HOME"

// workerCommands are the only commands a Worker may run against its own posse
// home.
const workerAllowedCommands = "`posse brief`, `posse status`, `posse signal`, `posse publish`, `posse validate`, `posse heavy`, `posse show <own-task>` or the assigned Change for Review Workers, `posse review <own-task>`, `posse review followups` for assigned findings, `posse candidate abandon`, `posse _context`, `posse research <list|show|cancel|start|wait|follow-up>` for own children, `posse knowledge show` and `posse config <show|schema>`"

var workerCommands = map[string]bool{
	"show":               true,
	"review":             true,
	"review followups":   true,
	"brief":              true,
	"status":             true,
	"signal":             true,
	"publish":            true,
	"heavy":              true,
	"validate":           true,
	"candidate abandon":  true,
	"_context":           true,
	"config schema":      true,
	"research list":      true,
	"research show":      true,
	"research cancel":    true,
	"research start":     true,
	"research wait":      true,
	"research follow-up": true,
	"config show":        true,
	"knowledge show":     true,
}

// guardWorkers wraps every handler in the tree so a Worker cannot run
// state-changing commands against the posse home it belongs to.
func (s *Service) guardWorkers(command *axi.Command, path []string) {
	if command.Handler != nil {
		name := strings.Join(path, " ")
		next := command.Handler
		command.Handler = func(ctx *axi.Context, args []string) error {
			if err := s.refuseWorker(ctx.Context, name); err != nil {
				return err
			}
			return next(ctx, args)
		}
	}
	for _, sub := range command.Subcommands {
		s.guardWorkers(sub, append(append([]string(nil), path...), sub.Name))
	}
}

func (s *Service) refuseWorker(ctx context.Context, command string) error {
	if workerCommands[command] {
		return nil
	}
	home, err := s.homePath()
	if err != nil {
		return nil
	}
	if !s.workerCaller(ctx, home) {
		return nil
	}
	name := "posse"
	if command != "" {
		name += " " + command
	}
	return axi.Failure("worker_forbidden",
		"`"+name+"` did not run against the posse home "+home+". Allowed Posse commands: "+workerAllowedCommands+".",
		false,
		"Experiment with posse under a temporary POSSE_HOME and an isolated Herdr server",
		"Report what the Lead should do with `posse signal needs-decision`")
}

func (s *Service) openInspectionDB(ctx context.Context) (*store.DB, string, bool, error) {
	home, err := s.homePath()
	if err != nil {
		return nil, "", false, err
	}
	if s.workerCaller(ctx, home) {
		db, err := store.OpenReadOnly(home)
		return db, home, true, schemaFailure(err)
	}
	db, _, err := s.openDB()
	return db, home, false, err
}

func (s *Service) requireWorkerOwnTask(ctx context.Context, db *store.DB, project store.Project, task store.Task) error {
	home, err := s.homePath()
	if err != nil {
		return workerOwnTaskRefusal()
	}
	current, err := workerIdentityTask(ctx, db, home)
	if err != nil || current.ID != task.ID || current.ProjectID != project.ID {
		return workerOwnTaskRefusal()
	}
	return nil
}

func workerIdentityTask(ctx context.Context, db *store.DB, home string) (store.Task, error) {
	ancestorTask, hasAncestor, err := workerAncestorTask(ctx, db, home)
	if err != nil {
		return store.Task{}, err
	}
	if hasAncestor {
		return ancestorTask, nil
	}
	return store.Task{}, store.ErrNotFound
}

func workerAncestorTask(ctx context.Context, db *store.DB, home string) (store.Task, bool, error) {
	var identity store.Task
	found := false
	for _, process := range processAncestors(procRoot, os.Getpid()) {
		processHome := process.env[workerHomeEnv]
		if processHome != "" && !samePath(processHome, home) {
			continue
		}
		agent := process.agent
		for key, value := range process.env {
			agent = agent || value != "" && agentEnvironmentKey(key)
		}
		paneID := process.env["HERDR_PANE_ID"]
		if !agent || paneID == "" {
			continue
		}
		task, err := db.TaskByPane(ctx, paneID)
		if store.IsNotFound(err) {
			continue
		}
		if err != nil {
			return store.Task{}, false, err
		}
		if processHome == "" && (process.cwd == "" || !pathWithin(task.WorktreePath, process.cwd)) {
			continue
		}
		identity, found = task, true
	}
	return identity, found, nil
}

func workerOwnTaskRefusal() error {
	return axi.Failure("worker_forbidden", "The command did not run; Workers may inspect only their own Task or use `posse show` for the Change they are assigned to review. Allowed Posse commands: "+workerAllowedCommands, false)
}

// workerCaller reports whether this process runs on behalf of a Worker of
// home. It is a Worker when it, or any process it descends from, carries
// POSSE_WORKER_HOME for home in its environment, runs inside one of home's
// Sandboxes or Task scratch directories, or has a HERDR_PANE_ID matching a Task.
// Ancestors are read from /proc, so `env -u`, `cd` or a subshell cannot shed
// the identity: the agent process itself keeps the marker and Sandbox cwd.
func (s *Service) workerCaller(ctx context.Context, home string) bool {
	if value := os.Getenv(workerHomeEnv); value != "" && samePath(value, home) {
		return true
	}
	ancestors := processAncestors(procRoot, os.Getpid())
	for _, process := range ancestors {
		if value, ok := process.env[workerHomeEnv]; ok && value != "" && samePath(value, home) {
			return true
		}
	}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return false
	}
	defer db.Close()
	panes := []string{os.Getenv("HERDR_PANE_ID")}
	for _, process := range ancestors {
		panes = append(panes, process.env["HERDR_PANE_ID"])
	}
	for _, paneID := range panes {
		if paneID != "" {
			if _, err := db.TaskByPane(ctx, paneID); err == nil {
				return true
			}
		}
	}
	sandboxes := homeSandboxes(ctx, db)
	scratchRoots := []string{}
	if scratchRoot, err := filepath.EvalSymlinks(filepath.Join(home, "scratch")); err == nil {
		scratchRoots = append(scratchRoots, scratchRoot)
	}
	processEnvs := make([]map[string]string, 0, len(ancestors)+1)
	currentEnv := make(map[string]string)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			currentEnv[key] = value
		}
	}
	processEnvs = append(processEnvs, currentEnv)
	for _, process := range ancestors {
		processEnvs = append(processEnvs, process.env)
	}
	for _, env := range processEnvs {
		taskScratch := env["POSSE_TASK_TEMP"]
		if taskScratch == "" || !pathInside(home, taskScratch) && !pathInside(taskScratch, filepath.Join(home, "scratch")) {
			continue
		}
		if scratchRoot, err := filepath.EvalSymlinks(taskScratch); err == nil {
			scratchRoots = append(scratchRoots, scratchRoot)
		}
	}
	inWorkerPath := func(cwd string) bool {
		return insideAny(cwd, sandboxes) || insideAny(cwd, scratchRoots)
	}
	if cwd, err := os.Getwd(); err == nil && inWorkerPath(cwd) {
		return true
	}
	for _, process := range ancestors {
		if process.cwd != "" && inWorkerPath(process.cwd) {
			return true
		}
	}
	return false
}

// cwdInsideSandbox reports whether the working directory is inside any Sandbox.
func cwdInsideSandbox(ctx context.Context, db *store.DB) bool {
	cwd, err := os.Getwd()
	return err == nil && insideAny(cwd, homeSandboxes(ctx, db))
}

func homeSandboxes(ctx context.Context, db *store.DB) []string {
	projects, err := db.Projects(ctx)
	if err != nil {
		return nil
	}
	paths := []string{}
	for _, project := range projects {
		sandboxes, err := db.Sandboxes(ctx, project.ID)
		if err != nil {
			continue
		}
		for _, sandbox := range sandboxes {
			paths = append(paths, sandbox.Path)
		}
	}
	return paths
}

func insideAny(path string, roots []string) bool {
	for _, root := range roots {
		if pathInside(path, root) {
			return true
		}
	}
	return false
}

// procRoot is where process information is read; tests point it elsewhere.
var procRoot = "/proc"

type ancestorProcess struct {
	pid   int
	cwd   string
	env   map[string]string
	agent bool
}

// processAncestors returns the parent chain of pid, nearest first, with each
// process's working directory and the environment it was started with. It is
// empty where /proc is unavailable.
func processAncestors(root string, pid int) []ancestorProcess {
	ancestors := []ancestorProcess{}
	for depth := 0; depth < 64; depth++ {
		parent := parentPID(root, pid)
		if parent <= 1 {
			return ancestors
		}
		process := ancestorProcess{pid: parent, env: map[string]string{}}
		directory := filepath.Join(root, strconv.Itoa(parent))
		if cwd, err := os.Readlink(filepath.Join(directory, "cwd")); err == nil {
			process.cwd = strings.TrimSuffix(cwd, " (deleted)")
		}
		if environ, err := os.ReadFile(filepath.Join(directory, "environ")); err == nil {
			for _, entry := range strings.Split(string(environ), "\x00") {
				if name, value, ok := strings.Cut(entry, "="); ok && (name == workerHomeEnv || name == "POSSE_TASK_TEMP" || name == "HERDR_PANE_ID" || name == "HOME" || agentEnvironmentKey(name)) {
					process.env[name] = value
				}
			}
		}
		if executable, err := os.Readlink(filepath.Join(directory, "exe")); err == nil {
			process.agent = knownAgentProcess(executable)
		}
		if cmdline, err := os.ReadFile(filepath.Join(directory, "cmdline")); err == nil {
			argv := strings.Split(string(cmdline), "\x00")
			for i, arg := range argv {
				if i > 1 {
					break
				}
				process.agent = process.agent || knownAgentProcess(arg)
			}
		}
		ancestors = append(ancestors, process)
		pid = parent
	}
	return ancestors
}

func parentPID(root string, pid int) int {
	stat, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0
	}
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return 0
	}
	fields := strings.Fields(string(stat)[end+1:])
	if len(fields) < 2 {
		return 0
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0
	}
	return parent
}

func samePath(left, right string) bool {
	if filepath.Clean(left) == filepath.Clean(right) {
		return true
	}
	leftResolved, leftErr := filepath.EvalSymlinks(left)
	rightResolved, rightErr := filepath.EvalSymlinks(right)
	return leftErr == nil && rightErr == nil && leftResolved == rightResolved
}
