package app

import (
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
	"mvdan.cc/sh/v3/syntax"
)

// guardExitBlocked is the exit code Claude Code and Codex PreToolUse hooks use
// to refuse a tool call; stderr is shown to the agent.
const guardExitBlocked = 2

// RunGuard is the `posse _guard` PreToolUse hook. Outside a Worker it allows
// everything. In a Worker it refuses a shell command that could change the
// Herdr session the Worker runs in, or run a posse build other than the
// installed one against the Worker's posse home, and a shell command or file
// tool that writes that home outside the Worker's Sandbox, Task scratch and Task candidate checkouts.
// ADR 0007 states what it covers and what it cannot.
func (s *Service) RunGuard(stdin io.Reader, stderr io.Writer) int {
	data, err := io.ReadAll(io.LimitReader(stdin, 4<<20))
	if err != nil {
		return 0
	}
	var input struct {
		CWD       string `json:"cwd"`
		ToolName  string `json:"tool_name"`
		ToolInput struct {
			Command      json.RawMessage `json:"command"`
			FilePath     string          `json:"file_path"`
			NotebookPath string          `json:"notebook_path"`
		} `json:"tool_input"`
	}
	if json.Unmarshal(data, &input) != nil {
		return 0
	}
	command, written := "", ""
	if fileWriteTools[input.ToolName] {
		written = input.ToolInput.FilePath + input.ToolInput.NotebookPath
		if written == "" {
			return 0
		}
	} else if len(input.ToolInput.Command) == 0 {
		return 0
	} else if json.Unmarshal(input.ToolInput.Command, &command) != nil {
		var argv []string
		if json.Unmarshal(input.ToolInput.Command, &argv) != nil {
			return 0
		}
		command = strings.Join(quoteArgv(argv), " ")
	}
	if written == "" && strings.TrimSpace(command) == "" {
		return 0
	}
	home, err := s.homePath()
	if err != nil || !s.workerCaller(context.Background(), home) {
		return 0
	}
	db, openErr := store.OpenReadOnly(home)
	if openErr != nil {
		fmt.Fprintf(stderr, "posse: refused Worker action because branch authorship could not be verified: %v. Nothing ran. Allowed Posse commands: %s.\n", openErr, workerAllowedCommands)
		return guardExitBlocked
	}
	task, taskErr := s.workerTask(context.Background(), db)
	if taskErr == nil {
		taskErr = requireWorkerBranchAuthor(context.Background(), db, task)
	}
	_ = db.Close()
	if taskErr != nil && (os.Getenv("POSSE_TASK_GENERATION") != "" || taskErr == store.ErrBranchAuthorStale) {
		if taskErr == store.ErrBranchAuthorStale {
			if noticeDB, noticeErr := store.Open(home); noticeErr != nil {
				fmt.Fprintf(stderr, "posse: could not open the store to notify the Lead about the stale branch author claim: %v\n", noticeErr)
			} else {
				project, projectErr := noticeDB.ProjectByID(context.Background(), task.ProjectID)
				if projectErr == nil {
					summary := fmt.Sprintf("%s: Worker attempt %d no longer holds the branch author claim; repository-changing actions remain blocked", task.Title, task.Launches)
					projectErr = createNoticeOnce(context.Background(), noticeDB, store.Notice{ProjectID: project.ID, TaskID: task.ID, Kind: "worker_branch_author_stale", Summary: summary, DataJSON: marshalJSON(map[string]any{"attempt": task.Launches})})
				}
				_ = noticeDB.Close()
				if projectErr != nil {
					fmt.Fprintf(stderr, "posse: could not create a stale branch author Notice for the Lead: %v\n", projectErr)
				}
			}
		}
		fmt.Fprintf(stderr, "posse: refused Worker action because this attempt no longer holds the branch author claim: %v. Nothing ran. Allowed Posse commands: %s.\n", taskErr, workerAllowedCommands)
		return guardExitBlocked
	}
	cwd := input.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	self, _ := os.Executable()
	scope := guardScope{env: os.Environ(), cwd: cwd, workerHome: home, writable: s.workerWritable(home), posse: self}
	refused, reason := false, guardReason{}
	if written != "" {
		refused, reason = guardFileWrite(written, scope)
	} else {
		refused, reason = guardCommand(command, scope)
	}
	if !refused {
		return 0
	}
	fmt.Fprintf(stderr, "posse: refused %s from a posse Worker by guard rule %s: %s. Nothing ran. Allowed Posse commands: %s. Workers never change the User's Herdr session or posse home. Run experiments against an isolated Herdr server and a temporary POSSE_HOME instead. Use a clean environment, for example `%s`, with your isolated Herdr binary on PATH.\n", reason.command, reason.rule, reason.why, workerAllowedCommands, guardIsolatedRecipe)
	return guardExitBlocked
}

// guardIsolatedRecipe is the isolated Herdr setup a refusal tells a Worker to use.
const guardIsolatedRecipe = "env -i HOME=/tmp/posse-e2e-lab/home XDG_CONFIG_HOME=/tmp/posse-e2e-lab/xdg POSSE_HOME=/tmp/posse-e2e-lab/posse PATH=/usr/local/bin:/usr/bin:/bin herdr server"

// fileWriteTools are the agent tools that write the file their input names.
var fileWriteTools = map[string]bool{"Write": true, "Edit": true, "MultiEdit": true, "NotebookEdit": true}

// workerWritable returns the places in home the calling Worker may write: its
// Task's Sandbox, scratch and candidate checkouts, or every Sandbox and scratch directory when
// posse cannot tell which Task the Worker runs.
func (s *Service) workerWritable(home string) []string {
	fallback := []string{filepath.Join(home, "pool"), filepath.Join(home, "scratch")}
	db, err := store.OpenReadOnly(home)
	if err != nil {
		return fallback
	}
	defer db.Close()
	ctx := context.Background()
	var task store.Task
	var project store.Project
	projectName, taskSeq := os.Getenv("POSSE_PROJECT"), os.Getenv("POSSE_TASK_SEQ")
	if projectName != "" && taskSeq != "" {
		var err error
		project, err = db.ProjectByName(ctx, projectName)
		if err != nil {
			return nil
		}
		task, err = db.Task(ctx, project.ID, taskSeq)
		if err != nil {
			return nil
		}
	} else {
		var err error
		task, err = s.workerTask(ctx, db)
		if err != nil {
			return fallback
		}
		project, err = db.ProjectByID(ctx, task.ProjectID)
		if err != nil {
			return fallback
		}
	}
	if task.WorktreePath == "" {
		return nil
	}
	scratch, err := taskScratchPath(home, project, task)
	if err != nil {
		return fallback
	}
	candidates := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "candidates")
	return []string{task.WorktreePath, scratch, candidates}
}

type guardReason struct {
	rule    string
	command string
	why     string
}

// Guard rules name the check that refused a command.
const (
	ruleTooDeep             = "too-deep"
	ruleUnparsedHerdr       = "unparsed-herdr"
	ruleDynamicProgramHerdr = "dynamic-program-herdr"
	ruleGitPush             = "git-push"
	ruleSocketAlias         = "socket-alias"
	ruleNamesSessionSocket  = "names-session-socket"
	ruleInterpreterHerdr    = "interpreter-herdr"
	ruleOpaqueHerdr         = "opaque-herdr"
	rulePosseBuild          = "posse-build-worker-home"
	ruleCurlUnknownSocket   = "curl-unknown-socket"
	ruleCurlSessionSocket   = "curl-session-socket"
	ruleHerdrDynamicArgs    = "herdr-dynamic-args"
	ruleHerdrUnknownServer  = "herdr-unknown-server"
	ruleHerdrDefaultSocket  = "herdr-default-socket"
	ruleHerdrSessionChange  = "herdr-session-change"
	ruleWorkerHomeWrite     = "worker-home-write"
)

// guardScope is what a guarded command runs against.
type guardScope struct {
	env        []string
	cwd        string
	workerHome string   // the posse home this process is a Worker of
	writable   []string // the places in workerHome the Worker may write
	posse      string   // the posse executable running the guard
}

// guardCommand reports whether a shell command may change the Herdr session
// reached from scope.env, or run another posse build against the Worker home.
func guardCommand(script string, scope guardScope) (bool, guardReason) {
	state := newShellEnv(scope.env)
	g := &guard{realSocket: herdr.SocketPath(scope.env), userHome: state.values["HOME"], workerHome: scope.workerHome, writable: scope.writable, posse: scope.posse, visited: map[string]bool{}}
	state.cwd = scope.cwd
	return g.check(state, script, 0, false)
}

// guardFileWrite reports whether an agent tool that writes path writes the
// Worker home outside the places the Worker may write.
func guardFileWrite(path string, scope guardScope) (bool, guardReason) {
	state := newShellEnv(scope.env)
	state.cwd = scope.cwd
	g := &guard{workerHome: scope.workerHome, writable: scope.writable}
	return g.homeWrite(state, path, path)
}

// guardHerdrCommand is guardCommand for a Worker of no posse home.
func guardHerdrCommand(script string, env []string) (bool, guardReason) {
	cwd, _ := os.Getwd()
	return guardCommand(script, guardScope{env: env, cwd: cwd})
}

const (
	guardMaxDepth    = 6
	guardMaxFileSize = 1 << 20
)

type guard struct {
	realSocket string
	userHome   string
	workerHome string
	writable   []string
	posse      string
	visited    map[string]bool
	source     string            // the script being checked at the current depth
	written    map[string]bool   // files source writes by name; nil when unknown
	input      string            // what the command being checked reads on stdin
	hereInput  bool              // the command reads its own here-document or here-string
	loopItems  map[string]string // source of the unresolved item each loop variable holds
}

func refuse(rule, command, why string) (bool, guardReason) {
	return true, guardReason{rule: rule, command: "`" + firstLine(command) + "`", why: why}
}

func (g *guard) check(e *shellEnv, script string, depth int, stdinRedirected bool) (bool, guardReason) {
	if depth > guardMaxDepth {
		if g.mentionsHerdr(script) {
			return refuse(ruleTooDeep, script, "it nests commands too deeply for posse to check")
		}
		return false, guardReason{}
	}
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(script), "")
	if err != nil {
		if g.mentionsHerdr(script) {
			return refuse(ruleUnparsedHerdr, script, "posse could not parse this command, and it mentions Herdr")
		}
		return false, guardReason{}
	}
	outer, outerWritten := g.source, g.written
	g.source, g.written = script, writtenFiles(script, file)
	defer func() { g.source, g.written = outer, outerWritten }()
	_, refused, reason := g.statements(e, script, file.Stmts, depth, stdinRedirected)
	return refused, reason
}

// writtenFiles returns the base names of the files a script visibly writes
// by redirection, or nil when it may write files posse cannot name: a dynamic
// or copying target, or a `>` that is not a parsed redirection. The `>` in the
// here-document data `cat` writes to a file is not one.
func writtenFiles(script string, file *syntax.File) map[string]bool {
	names := map[string]bool{}
	text, known := script, true
	syntax.Walk(file, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.Stmt:
			call, ok := node.Cmd.(*syntax.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			switch filepath.Base(call.Args[0].Lit()) {
			case "cat":
				toFile := slices.ContainsFunc(node.Redirs, func(redirect *syntax.Redirect) bool {
					return redirect.Op == syntax.RdrOut || redirect.Op == syntax.AppOut || redirect.Op == syntax.RdrClob
				})
				for _, redirect := range node.Redirs {
					if toFile && redirect.Hdoc != nil {
						text = strings.Replace(text, sourceText(script, redirect.Hdoc), "", 1)
					}
				}
			case "cp", "mv", "ln", "install", "tee", "dd", "rsync", "tar", "unzip", "patch", "git", "go", "curl", "wget":
				known = false
			}
		case *syntax.Redirect:
			if !strings.Contains(node.Op.String(), ">") {
				return true
			}
			text = strings.Replace(text, node.Op.String(), "", 1)
			target := node.Word.Lit()
			switch {
			case node.Op == syntax.DplOut && (target == "-" || strings.Trim(target, "0123456789") == ""):
			case target == "" || strings.ContainsAny(target, "*?["):
				known = false
			default:
				names[filepath.Base(target)] = true
			}
		}
		return true
	})
	if !known || strings.Contains(text, ">") {
		return nil
	}
	return names
}

func (g *guard) statements(e *shellEnv, script string, stmts []*syntax.Stmt, depth int, stdinRedirected bool) (*shellEnv, bool, guardReason) {
	failed := e.clone()
	for index, stmt := range stmts {
		stmtFailed, refused, reason := g.statement(e, script, stmt, depth, stdinRedirected)
		if refused {
			return nil, true, reason
		}
		failed = stmtFailed
		if index+1 < len(stmts) {
			e.merge(e, failed)
		}
	}
	return failed, false, guardReason{}
}

func (g *guard) statement(succeeded *shellEnv, script string, stmt *syntax.Stmt, depth int, stdinRedirected bool) (failed *shellEnv, refused bool, reason guardReason) {
	failed, refused, reason = g.statementCmd(succeeded, script, stmt, depth, stdinRedirected)
	if refused {
		return nil, true, reason
	}
	if stmt.Negated {
		succeeded.merge(succeeded, failed)
		failed = succeeded.clone()
	}
	return failed, false, guardReason{}
}

func (g *guard) statementCmd(e *shellEnv, script string, stmt *syntax.Stmt, depth int, stdinRedirected bool) (*shellEnv, bool, guardReason) {
	if refused, reason := g.redirectsToHome(e, script, stmt); refused {
		return nil, true, reason
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.IfClause:
		if len(cmd.Cond) == 0 {
			return g.statements(e, script, cmd.Then, depth, stdinRedirected)
		}
		condFailed, refused, reason := g.statements(e, script, cmd.Cond, depth, stdinRedirected)
		if refused {
			return nil, true, reason
		}
		thenEnv := e.clone()
		thenFailed, refused, reason := g.statements(thenEnv, script, cmd.Then, depth, stdinRedirected)
		if refused {
			return nil, true, reason
		}
		elseEnv := condFailed.clone()
		failed := thenFailed.clone()
		if cmd.Else != nil {
			elseFailed, refused, reason := g.statement(elseEnv, script, &syntax.Stmt{Cmd: cmd.Else}, depth, stdinRedirected)
			if refused {
				return nil, true, reason
			}
			failed.merge(thenFailed, elseFailed)
		}
		e.merge(thenEnv, elseEnv)
		return failed, false, guardReason{}
	case *syntax.FuncDecl:
		body := e.clone()
		failed, refused, reason := g.statement(body, script, cmd.Body, depth, stdinRedirected)
		if refused {
			return nil, true, reason
		}
		e.merge(e, body, failed)
		return e.clone(), false, guardReason{}
	case *syntax.Block:
		return g.statements(e, script, cmd.Stmts, depth, stdinRedirected)
	case *syntax.Subshell:
		if _, refused, reason := g.statements(e.clone(), script, cmd.Stmts, depth, stdinRedirected); refused {
			return nil, true, reason
		}
		return e.clone(), false, guardReason{}
	case *syntax.BinaryCmd:
		left := e.clone()
		leftFailed, refused, reason := g.statement(left, script, cmd.X, depth, stdinRedirected)
		if refused {
			return nil, true, reason
		}
		right := left.clone()
		if cmd.Op == syntax.OrStmt {
			right = leftFailed.clone()
		}
		piped := cmd.Op == syntax.Pipe || cmd.Op == syntax.PipeAll
		input := g.input
		if piped {
			g.input = pipeInput(left, script, cmd.X, input)
		}
		rightFailed, refused, reason := g.statement(right, script, cmd.Y, depth, stdinRedirected || piped)
		g.input = input
		if refused {
			return nil, true, reason
		}
		if cmd.Op == syntax.AndStmt {
			failed := e.clone()
			failed.merge(e, leftFailed, rightFailed)
			*e = *right
			return failed, false, guardReason{}
		}
		e.merge(left, right, e, rightFailed)
		return e.clone(), false, guardReason{}
	case *syntax.WhileClause:
		body := e.clone()
		condFailed, refused, reason := g.statements(body, script, cmd.Cond, depth, stdinRedirected)
		if refused {
			return nil, true, reason
		}
		doFailed, refused, reason := g.statements(body, script, cmd.Do, depth, stdinRedirected)
		if refused {
			return nil, true, reason
		}
		e.merge(e, body, condFailed, doFailed)
		return e.clone(), false, guardReason{}
	case *syntax.ForClause:
		if refused, reason := g.forLoop(e, script, cmd, depth, stdinRedirected); refused {
			return nil, true, reason
		}
		return e.clone(), false, guardReason{}
	case *syntax.CaseClause:
		paths := []*shellEnv{e.clone()} // no pattern need match
		for _, item := range cmd.Items {
			branch := e.clone()
			failed, refused, reason := g.statements(branch, script, item.Stmts, depth, stdinRedirected)
			if refused {
				return nil, true, reason
			}
			paths = append(paths, branch, failed)
		}
		e.merge(paths...)
		return e.clone(), false, guardReason{}
	}
	unknownCWD := false
	if outer, ok := stmt.Cmd.(*syntax.CallExpr); ok && len(outer.Args) > 1 {
		name, known := e.word(script, outer.Args[0])
		_, pathKnown := e.word(script, outer.Args[1])
		unknownCWD = known && (name == "cd" || name == "pushd") && !pathKnown && wordHasCommandSubstitution(outer.Args[1])
	}
	refused, reason := false, guardReason{}
	syntax.Walk(stmt, func(node syntax.Node) bool {
		if refused {
			return false
		}
		switch node := node.(type) {
		case *syntax.Stmt:
			if node != stmt {
				refused, reason = g.redirectsToHome(e, script, node)
			}
		case *syntax.DeclClause:
			if node.Variant != nil && node.Variant.Value == "export" {
				for _, assign := range node.Args {
					e.assign(script, assign, true)
				}
			}
		case *syntax.CallExpr:
			refused, reason = g.call(e, script, node, stmt, depth, stdinRedirected)
		}
		return !refused
	})
	if unknownCWD {
		e.cwd = ""
	}
	if refused {
		return nil, true, reason
	}
	return e.clone(), false, guardReason{}
}

// forLoop checks the body of a for loop once for each item it iterates over,
// with the loop variable bound to that item.
func (g *guard) forLoop(e *shellEnv, script string, loop *syntax.ForClause, depth int, stdinRedirected bool) (bool, guardReason) {
	bodies := []*shellEnv{e}
	check := func(body *shellEnv) (bool, guardReason) {
		failed, refused, reason := g.statements(body, script, loop.Do, depth, stdinRedirected)
		bodies = append(bodies, body, failed)
		return refused, reason
	}
	iter, ok := loop.Loop.(*syntax.WordIter)
	if !ok || !iter.InPos.IsValid() {
		body := e.clone()
		if ok {
			body.unknown[iter.Name.Value] = true
		}
		if refused, reason := check(body); refused {
			return true, reason
		}
		e.merge(bodies...)
		return false, guardReason{}
	}
	name := iter.Name.Value
	for _, item := range iter.Items {
		value, known := e.word(script, item)
		if !known {
			body := e.clone()
			body.unknown[name] = true
			previous, bound := g.loopItems[name]
			if g.loopItems == nil {
				g.loopItems = map[string]string{}
			}
			g.loopItems[name] = sourceText(script, item)
			refused, reason := check(body)
			delete(g.loopItems, name)
			if bound {
				g.loopItems[name] = previous
			}
			if refused {
				return true, reason
			}
			continue
		}
		values := []string{value}
		if _, quoted := item.Parts[0].(*syntax.DblQuoted); len(item.Parts) > 1 || !quoted {
			values = strings.Fields(value)
		}
		for _, value := range values {
			body := e.clone()
			body.values[name] = value
			delete(body.unknown, name)
			if refused, reason := check(body); refused {
				return true, reason
			}
		}
	}
	e.merge(bodies...)
	e.unknown[name] = true
	return false, guardReason{}
}

// redirectsToHome refuses a statement that redirects output into the
// Worker's posse home.
func (g *guard) redirectsToHome(e *shellEnv, script string, stmt *syntax.Stmt) (bool, guardReason) {
	for _, redirect := range stmt.Redirs {
		if !strings.Contains(redirect.Op.String(), ">") || redirect.Word == nil {
			continue
		}
		target, ok := e.word(script, redirect.Word)
		if !ok || redirect.Op == syntax.DplOut && (target == "-" || strings.Trim(target, "0123456789") == "") {
			continue
		}
		if refused, reason := g.homeWrite(e, sourceText(script, stmt), target); refused {
			return true, reason
		}
	}
	return false, guardReason{}
}

// merge retains only environment facts established on every possible path.
func (e *shellEnv) merge(paths ...*shellEnv) {
	first := paths[0]
	names := map[string]struct{}{}
	for _, state := range append([]*shellEnv{e}, paths...) {
		for name := range state.values {
			names[name] = struct{}{}
		}
		for name := range state.exported {
			names[name] = struct{}{}
		}
		for name := range state.unknown {
			names[name] = struct{}{}
		}
	}
	for name := range names {
		common := true
		for _, path := range paths[1:] {
			if first.values[name] != path.values[name] || first.exported[name] != path.exported[name] || first.unknown[name] != path.unknown[name] {
				common = false
			}
		}
		value, set := first.values[name]
		exported, unknown := first.exported[name], first.unknown[name]
		if !common {
			unknown = true
			for _, path := range paths {
				exported = exported || path.exported[name]
			}
		}
		if set {
			e.values[name] = value
		} else {
			delete(e.values, name)
		}
		if exported {
			e.exported[name] = true
		} else {
			delete(e.exported, name)
		}
		if unknown {
			e.unknown[name] = true
		} else {
			delete(e.unknown, name)
		}
	}
	e.cwd = first.cwd
	for _, path := range paths[1:] {
		if e.cwd != path.cwd {
			e.cwd = ""
		}
	}
}

// call evaluates one simple command. Bare assignments, `unset` and `cd`
// change the tracked state; everything else is checked by command.
func (g *guard) call(e *shellEnv, script string, call *syntax.CallExpr, stmt *syntax.Stmt, depth int, stdinRedirected bool) (bool, guardReason) {
	if len(call.Args) == 0 {
		for _, assign := range call.Assigns {
			e.assign(script, assign, false)
		}
		return false, guardReason{}
	}
	child := e.clone()
	for _, assign := range call.Assigns {
		child.assign(script, assign, true)
	}
	args := make([]string, len(call.Args))
	literal := make([]bool, len(call.Args))
	for index, word := range call.Args {
		args[index], literal[index] = e.word(script, word)
		if !literal[index] {
			// Keep the source of an unresolved env assignment so envPrefix can
			// track which variable is unknown without losing the next program.
			args[index] = sourceText(script, word)
		}
	}
	raw := sourceText(script, call)
	if literal[0] {
		switch args[0] {
		case "unset":
			for index := 1; index < len(args); index++ {
				if literal[index] && !strings.HasPrefix(args[index], "-") {
					e.unset(args[index])
				}
			}
			return false, guardReason{}
		case "cd", "pushd":
			knownTarget := len(args) > 1 && literal[1] && !directoryStackTarget(args[0], args[1])
			if knownTarget {
				e.cwd = e.path(args[1])
			} else if len(call.Args) < 2 || !wordHasCommandSubstitution(call.Args[1]) {
				e.cwd = ""
			}
			return false, guardReason{}
		}
	}
	stdin, fromFile := "", false
	if stmt != nil {
		stdin = hereText(e, script, stmt)
		for _, redirect := range stmt.Redirs {
			fromFile = fromFile || redirect.Op == syntax.RdrIn || redirect.Op == syntax.RdrInOut
		}
	}
	g.hereInput = stdin != ""
	switch {
	case g.hereInput:
	case fromFile:
		// posse does not read the file, so anything the script names may arrive.
		stdin = script
	default:
		// Here-document data of other commands goes to those commands only.
		stdin = g.input
	}
	return g.command(child, args, literal, raw, stdin, depth, stdinRedirected || stmt != nil && len(stmt.Redirs) > 0)
}

func directoryStackTarget(command, target string) bool {
	if strings.HasPrefix(target, "-") {
		return true
	}
	if command != "pushd" || len(target) < 2 || target[0] != '+' {
		return false
	}
	for _, char := range target[1:] {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}

func wordHasCommandSubstitution(word *syntax.Word) bool {
	found := false
	syntax.Walk(word, func(node syntax.Node) bool {
		if _, ok := node.(*syntax.CmdSubst); ok {
			found = true
			return false
		}
		return !found
	})
	return found
}

// hereText returns the here-documents and here-strings a statement reads.
func hereText(e *shellEnv, script string, stmt *syntax.Stmt) string {
	text := ""
	for _, redirect := range stmt.Redirs {
		if redirect.Hdoc != nil {
			text += sourceText(script, redirect.Hdoc) + "\n"
		}
		if redirect.Op == syntax.WordHdoc && redirect.Word != nil {
			value, _ := e.word(script, redirect.Word)
			text += value + "\n"
		}
	}
	return text
}

// pipeInput is what the right side of a pipe may read: anything the left side
// shows, its here-documents and the stdin it passes on.
func pipeInput(e *shellEnv, script string, left *syntax.Stmt, input string) string {
	text := sourceText(script, left) + "\n"
	syntax.Walk(left, func(node syntax.Node) bool {
		if stmt, ok := node.(*syntax.Stmt); ok {
			text += hereText(e, script, stmt)
		}
		return true
	})
	return text + input
}

// writes reports whether the script being checked may write the named file
// before it runs it.
func (g *guard) writes(name string) bool {
	if !strings.Contains(g.source, ">") {
		return false
	}
	return g.written == nil || g.written[filepath.Base(name)] || strings.ContainsAny(name, "*?[")
}

func (g *guard) command(e *shellEnv, args []string, literal []bool, raw, stdin string, depth int, stdinRedirected bool) (bool, guardReason) {
	input := g.input
	g.input = stdin
	defer func() { g.input = input }()
	for len(args) > 0 {
		if !literal[0] || args[0] == "" {
			if g.mentionsHerdr(raw) {
				return refuse(ruleDynamicProgramHerdr, raw, "posse cannot tell which program this runs, and it mentions Herdr")
			}
			source := args[0]
			if item, ok := g.loopItems[strings.Trim(source, `"${}`)]; ok {
				source = item
			}
			if strings.HasPrefix(filepath.Base(strings.Trim(source, `"'`)), "posse") {
				return g.posseBuild(e, "", raw)
			}
			return false, guardReason{}
		}
		program := args[0]
		name := filepath.Base(program)
		for _, target := range writtenPaths(name, args[1:], literal[1:]) {
			if refused, reason := g.homeWrite(e, raw, target); refused {
				return true, reason
			}
		}
		switch {
		case name == "command" && len(args) == 3 && literal[1] && literal[2] && (args[1] == "-v" || args[1] == "-V"):
			// These shell-builtin forms inspect a single program name; they do
			// not execute it. All other command forms still unwrap and check it.
			return false, guardReason{}
		case wrapperOptions[name] != nil:
			args, literal = skipWrapper(name, args[1:], literal[1:])
			continue
		case name == "env":
			var split string
			args, literal, split = e.envPrefix(args[1:], literal[1:])
			if split != "" {
				return g.check(e, split+" "+strings.Join(quoteArgv(args), " "), depth+1, stdinRedirected)
			}
			continue
		case name == "find":
			for index, arg := range args {
				if arg == "-exec" || arg == "-execdir" || arg == "-ok" || arg == "-okdir" {
					end := index + 1
					for end < len(args) && args[end] != ";" && args[end] != "+" {
						end++
					}
					return g.command(e, args[index+1:end], literal[index+1:end], raw, stdin, depth, stdinRedirected)
				}
			}
			return false, guardReason{}
		case name == "herdr":
			return g.herdr(e, args, literal)
		case name == "curl":
			return g.curl(e, args, literal, raw)
		case name == "git" && g.workerHome != "":
			if gitRemoteWrite(e, args[1:], literal[1:]) {
				return refuse(ruleGitPush, raw, "Workers must push their Task branch through `posse publish`, not `git push`")
			}
			if target := gitTargetOutsideWorker(e, args[1:], literal[1:], g.writable); target != "" && !gitRemoteInspection(e, args[1:], literal[1:]) {
				return refuse(ruleWorkerHomeWrite, raw, "it runs Git against "+target+" outside this Worker's Sandbox and Task scratch")
			}
			return false, guardReason{}
		case name == "ln" && len(args) >= 3 && sameSocket(args[len(args)-2], g.realSocket):
			return refuse(ruleSocketAlias, raw, "it aliases the Worker's Herdr socket")
		case name == "make" || name == "gmake":
			code := ""
			explicit := false
			for index := 1; index+1 < len(args); index++ {
				if args[index] == "-f" && literal[index+1] {
					explicit = true
					if args[index+1] == "-" {
						code += "\n" + stdin
					}
					if g.writes(args[index+1]) {
						code += "\n" + g.source
					}
					if contents, ok := g.readFile(e, args[index+1]); ok {
						code += "\n" + contents
					}
				}
			}
			if !explicit {
				for _, file := range []string{"GNUmakefile", "makefile", "Makefile"} {
					if g.writes(file) {
						code += "\n" + g.source
					}
					if contents, ok := g.readFile(e, file); ok {
						code += "\n" + contents
						break
					}
				}
			}
			return g.opaque(e, raw, code)
		case strings.HasPrefix(name, "posse") && !strings.HasSuffix(name, ".sh"):
			path := e.lookPath(program)
			if strings.Contains(program, "/") {
				path = e.path(program)
			}
			if path != "" && textFile(path) {
				return g.executable(e, path, args, literal, raw, depth, stdinRedirected)
			}
			return g.posseBuild(e, program, raw)
		case name == "go" && len(args) > 2 && args[1] == "run":
			for _, arg := range args[2:] {
				if strings.HasSuffix(strings.TrimSuffix(arg, "/"), "cmd/posse") {
					return g.posseBuild(e, "", raw)
				}
			}
			return false, guardReason{}
		case shells[name]:
			return g.shell(e, args, literal, raw, stdin, depth, stdinRedirected)
		case name == "source" || name == ".":
			if len(args) < 2 || !literal[1] {
				return g.opaque(e, raw, raw)
			}
			return g.script(e, args[1], raw, depth, stdinRedirected)
		case name == "eval":
			return g.check(e.clone(), strings.Join(args[1:], " "), depth+1, stdinRedirected)
		case interpreters.MatchString(name):
			return g.interpreter(e, args, literal, raw, stdin, stdinRedirected)
		case socketTools[name]:
			return g.opaque(e, raw, strings.Join(args, " "))
		case strings.Contains(program, "/"):
			if g.isPosseBinary(e, program) {
				return g.posseBuild(e, program, raw)
			}
			return g.executable(e, program, args, literal, raw, depth, stdinRedirected)
		}
		if resolved := e.lookPath(program); resolved != "" && g.isPosseBinary(e, resolved) {
			return g.posseBuild(e, resolved, raw)
		}
		return false, guardReason{}
	}
	return false, guardReason{}
}

func gitRemoteInspection(e *shellEnv, args []string, literal []bool) bool {
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM"} {
		if e.unknown[name] || e.exported[name] && e.values[name] != "" {
			return false
		}
	}
	index := 0
	for index < len(args) {
		if !literal[index] {
			return false
		}
		switch args[index] {
		case "-C":
			index += 2
		case "--":
			index++
			goto command
		default:
			if strings.HasPrefix(args[index], "-") {
				return false
			}
			goto command
		}
	}
command:
	if index+2 != len(args) || !literal[index] || args[index] != "remote" || !literal[index+1] || !oneOfString(args[index+1], "-v", "--verbose") {
		return false
	}
	cwd := gitEffectiveCWD(e, args, literal)
	if cwd == "" {
		return false
	}
	if _, found, known := gitConfigAlias(e, cwd, "remote"); !known || found {
		return false
	}
	if e.unknown["GIT_CONFIG_COUNT"] || e.unknown["GIT_CONFIG_PARAMETERS"] || strings.Contains(strings.ToLower(e.values["GIT_CONFIG_PARAMETERS"]), "alias.") {
		return false
	}
	if e.exported["GIT_CONFIG_COUNT"] {
		count, err := strconv.Atoi(e.values["GIT_CONFIG_COUNT"])
		if err != nil || count < 0 || count > 128 {
			return false
		}
		for i := 0; i < count; i++ {
			suffix := strconv.Itoa(i)
			if e.unknown["GIT_CONFIG_KEY_"+suffix] || e.unknown["GIT_CONFIG_VALUE_"+suffix] || strings.EqualFold(e.values["GIT_CONFIG_KEY_"+suffix], "alias.remote") {
				return false
			}
		}
	}
	return true
}

func gitTargetOutsideWorker(e *shellEnv, args []string, literal []bool, writable []string) string {
	return gitTargetOutsideWorkerDepth(e, args, literal, writable, 0)
}

func gitTargetOutsideWorkerDepth(e *shellEnv, args []string, literal []bool, writable []string, depth int) string {
	if depth >= 6 {
		return "unresolved Git alias"
	}
	if target := gitPathOutsideWorker(e.cwd, writable); target != "" {
		return target
	}
	gitEnv := e.clone()
	gitEnv.cwd = gitEffectiveCWD(e, args, literal)
	if gitEnv.cwd == "" {
		return "unresolved Git directory"
	}
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY"} {
		if e.unknown[name] {
			return "unresolved " + name
		}
		if path := e.values[name]; path != "" && e.exported[name] {
			if target := gitPathOutsideWorker(gitEnv.path(path), writable); target != "" {
				return target
			}
		}
	}
	if target := gitConfigWorktreeTarget(gitEnv, args, literal, writable); target != "" {
		return target
	}
	if target := gitDestinationOutsideWorker(e, args, literal, writable); target != "" {
		return target
	}
	cwd := e.cwd
	for i := 0; i < len(args); i++ {
		arg := args[i]
		path := ""
		isChangeDir := false
		switch {
		case arg == "-C" || arg == "--git-dir" || arg == "--work-tree":
			if i+1 >= len(args) {
				return "unresolved Git directory"
			}
			isChangeDir = arg == "-C"
			i++
			path = args[i]
		case strings.HasPrefix(arg, "--git-dir="):
			path = strings.TrimPrefix(arg, "--git-dir=")
		case strings.HasPrefix(arg, "--work-tree="):
			path = strings.TrimPrefix(arg, "--work-tree=")
		case strings.HasPrefix(arg, "-C") && len(arg) > 2:
			isChangeDir = true
			path = arg[2:]
		}
		if path == "" {
			continue
		}
		pathEnv := e.clone()
		pathEnv.cwd = cwd
		if !literal[i] {
			path = pathEnv.path(path)
			if path == "" || resolvedNewPath(path) != resolvedNewPath(cwd) {
				return "unresolved Git directory"
			}
		} else {
			path = pathEnv.path(path)
		}
		if isChangeDir {
			cwd = path
		}
		if target := gitPathOutsideWorker(path, writable); target != "" {
			return target
		}
	}
	return gitAliasTargetOutsideWorker(e, args, literal, writable, depth)
}

func gitEffectiveCWD(e *shellEnv, args []string, literal []bool) string {
	cwd := e.cwd
	for i := 0; i < len(args); i++ {
		arg := args[i]
		path := ""
		switch {
		case arg == "-C":
			if i+1 >= len(args) {
				return ""
			}
			i++
			path = args[i]
		case strings.HasPrefix(arg, "-C") && len(arg) > 2:
			path = arg[2:]
		}
		if path == "" {
			continue
		}
		pathEnv := e.clone()
		pathEnv.cwd = cwd
		if !literal[i] {
			path = pathEnv.path(path)
			if path == "" || resolvedNewPath(path) != resolvedNewPath(cwd) {
				return ""
			}
		} else {
			path = pathEnv.path(path)
		}
		cwd = path
	}
	return cwd
}

func gitAliasTargetOutsideWorker(e *shellEnv, args []string, literal []bool, writable []string, depth int) string {
	aliases := map[string]string{}
	cwd := e.cwd
	command := -1
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !literal[i] {
			return "unresolved Git alias"
		}
		if arg == "--" {
			i++
			command = i
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			command = i
			break
		}
		switch {
		case oneOfString(arg, "-c", "-C", "--git-dir", "--work-tree", "--namespace", "--config-env"):
			if i+1 >= len(args) {
				return "unresolved Git alias"
			}
			i++
			value := args[i]
			if arg == "-c" {
				recordGitAlias(aliases, value)
			}
			if arg == "-C" {
				pathEnv := e.clone()
				pathEnv.cwd = cwd
				cwd = pathEnv.path(value)
			}
			if arg == "--config-env" {
				recordGitConfigEnvAlias(aliases, e, value)
			}
		case strings.HasPrefix(arg, "-c") && len(arg) > 2:
			recordGitAlias(aliases, arg[2:])
		case strings.HasPrefix(arg, "-C") && len(arg) > 2:
			pathEnv := e.clone()
			pathEnv.cwd = cwd
			cwd = pathEnv.path(arg[2:])
		case strings.HasPrefix(arg, "--config-env="):
			recordGitConfigEnvAlias(aliases, e, strings.TrimPrefix(arg, "--config-env="))
		case strings.HasPrefix(arg, "--git-dir=") || strings.HasPrefix(arg, "--work-tree=") || strings.HasPrefix(arg, "--namespace=") || strings.HasPrefix(arg, "--exec-path=") || strings.HasPrefix(arg, "--list-cmds=") ||
			oneOfString(arg, "-P", "-p", "--no-pager", "--paginate", "--bare", "--version", "--help", "--no-optional-locks", "--no-replace-objects", "--literal-pathspecs", "--glob-pathspecs", "--noglob-pathspecs", "--icase-pathspecs", "--exec-path", "--html-path", "--man-path", "--info-path", "--no-lazy-fetch", "--no-advice"):
		default:
			return "unresolved Git alias"
		}
	}
	if command < 0 || command >= len(args) {
		return ""
	}
	subcommand := args[command]
	count := 0
	if raw := e.values["GIT_CONFIG_COUNT"]; raw != "" {
		var err error
		count, err = strconv.Atoi(raw)
		if err != nil {
			return "unresolved Git alias"
		}
	}
	if count < 0 || count > 128 || e.unknown["GIT_CONFIG_COUNT"] {
		return "unresolved Git alias"
	}
	for n := 0; n < count; n++ {
		keyName, valueName := "GIT_CONFIG_KEY_"+strconv.Itoa(n), "GIT_CONFIG_VALUE_"+strconv.Itoa(n)
		if e.unknown[keyName] || e.unknown[valueName] {
			return "unresolved Git alias"
		}
		if e.values[keyName] == "alias."+subcommand {
			aliases[subcommand] = e.values[valueName]
		}
	}
	alias := aliases[subcommand]
	if alias == "" {
		configured, found, known := gitConfigAlias(e, cwd, subcommand)
		if !known {
			return "unresolved Git alias"
		}
		if found {
			alias = configured
		}
	}
	if alias == "" {
		return ""
	}
	if strings.HasPrefix(alias, "!") {
		return "unresolved Git alias"
	}
	fields := strings.Fields(alias)
	if len(fields) == 0 {
		return "unresolved Git alias"
	}
	expanded := append(append([]string(nil), args[:command]...), fields...)
	expanded = append(expanded, args[command+1:]...)
	return gitTargetOutsideWorkerDepth(e, expanded, allLiteral(len(expanded)), writable, depth+1)
}

func gitConfigWorktreeTarget(e *shellEnv, args []string, literal []bool, writable []string) string {
	for i := 0; i < len(args); i++ {
		if !literal[i] {
			continue
		}
		value := ""
		if args[i] == "-c" && i+1 < len(args) {
			i++
			if !literal[i] {
				return "unresolved Git configuration"
			}
			value = args[i]
		} else if strings.HasPrefix(args[i], "--config-env=") {
			key, name, ok := strings.Cut(strings.TrimPrefix(args[i], "--config-env="), "=")
			if !ok || !strings.EqualFold(key, "core.worktree") {
				continue
			}
			if e.unknown[name] || e.values[name] == "" {
				return "unresolved core.worktree configuration"
			}
			if target := gitPathOutsideWorker(e.path(e.values[name]), writable); target != "" {
				return target
			}
			continue
		} else if strings.HasPrefix(args[i], "-c") && len(args[i]) > 2 {
			value = strings.TrimPrefix(args[i], "-c")
		}
		key, path, ok := strings.Cut(value, "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "core.worktree") {
			if target := gitPathOutsideWorker(e.path(strings.Trim(path, "\\\"'")), writable); target != "" {
				return target
			}
		}
	}
	if e.unknown["GIT_CONFIG_COUNT"] {
		return "unresolved Git configuration"
	}
	if raw := e.values["GIT_CONFIG_COUNT"]; raw != "" && e.exported["GIT_CONFIG_COUNT"] {
		count, err := strconv.Atoi(raw)
		if err != nil || count < 0 || count > 128 {
			return "unresolved Git configuration"
		}
		for i := 0; i < count; i++ {
			n := strconv.Itoa(i)
			keyName, valueName := "GIT_CONFIG_KEY_"+n, "GIT_CONFIG_VALUE_"+n
			if e.unknown[keyName] || e.unknown[valueName] {
				return "unresolved Git configuration"
			}
			if strings.EqualFold(e.values[keyName], "core.worktree") {
				if target := gitPathOutsideWorker(e.path(e.values[valueName]), writable); target != "" {
					return target
				}
			}
		}
	}
	if e.unknown["GIT_CONFIG_PARAMETERS"] || strings.Contains(strings.ToLower(e.values["GIT_CONFIG_PARAMETERS"]), "core.worktree") {
		return "unresolved Git configuration"
	}
	for _, path := range gitConfigWorktrees(e.cwd) {
		if target := gitPathOutsideWorker(path, writable); target != "" {
			return target
		}
	}
	return ""
}

func gitConfigAlias(e *shellEnv, cwd, subcommand string) (string, bool, bool) {
	if e.unknown["GIT_CONFIG_PARAMETERS"] || strings.Contains(strings.ToLower(e.values["GIT_CONFIG_PARAMETERS"]), "alias.") {
		return "", false, false
	}
	paths := []string{}
	if e.values["GIT_CONFIG_NOSYSTEM"] != "1" && e.values["GIT_CONFIG_NOSYSTEM"] != "true" {
		system := "/etc/gitconfig"
		if e.unknown["GIT_CONFIG_SYSTEM"] {
			return "", false, false
		}
		if e.exported["GIT_CONFIG_SYSTEM"] && e.values["GIT_CONFIG_SYSTEM"] != "" {
			system = e.path(e.values["GIT_CONFIG_SYSTEM"])
		}
		paths = append(paths, system)
	}
	if e.unknown["GIT_CONFIG_GLOBAL"] || e.unknown["HOME"] || e.unknown["XDG_CONFIG_HOME"] {
		return "", false, false
	}
	if e.exported["GIT_CONFIG_GLOBAL"] && e.values["GIT_CONFIG_GLOBAL"] != "" {
		paths = append(paths, e.path(e.values["GIT_CONFIG_GLOBAL"]))
	} else if home := e.values["HOME"]; home != "" {
		if xdg := e.values["XDG_CONFIG_HOME"]; xdg != "" && e.exported["XDG_CONFIG_HOME"] {
			paths = append(paths, filepath.Join(xdg, "git", "config"))
		} else {
			paths = append(paths, filepath.Join(home, ".config", "git", "config"))
		}
		paths = append(paths, filepath.Join(home, ".gitconfig"))
	}
	for dir := filepath.Clean(cwd); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		gitDir, ok := gitDirectoryAt(dir)
		if !ok {
			continue
		}
		commonDir := gitDir
		if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
			commonDir = strings.TrimSpace(string(data))
			if !filepath.IsAbs(commonDir) {
				commonDir = filepath.Join(gitDir, commonDir)
			}
		} else if !os.IsNotExist(err) {
			return "", false, false
		}
		paths = append(paths, filepath.Join(commonDir, "config"), filepath.Join(gitDir, "config.worktree"))
		break
	}
	alias := ""
	found := false
	for _, path := range paths {
		if path == "" {
			return "", false, false
		}
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", false, false
		}
		value, exists, valid := parseGitConfigAlias(data, subcommand)
		if !valid {
			return "", false, false
		}
		if exists {
			alias, found = value, true
		}
	}
	return alias, found, true
}

func parseGitConfigAlias(data []byte, subcommand string) (string, bool, bool) {
	section := ""
	alias, found := "", false
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasSuffix(line, "\\") {
			return "", false, false
		}
		line = gitConfigLine(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") {
			if !strings.HasSuffix(line, "]") {
				return "", false, false
			}
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if strings.HasPrefix(section, "include") {
				return "", false, false
			}
			continue
		}
		if section != "alias" {
			continue
		}
		key, value, hasValue := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !strings.EqualFold(key, subcommand) {
			continue
		}
		if !hasValue {
			value = "true"
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, `"`) {
			unquoted, err := strconv.Unquote(value)
			if err != nil {
				return "", false, false
			}
			value = unquoted
		}
		alias, found = value, true
	}
	return alias, found, true
}

func gitConfigLine(line string) string {
	quoted, escaped := false, false
	for index, char := range line {
		if escaped {
			escaped = false
			continue
		}
		if char == '\\' && quoted {
			escaped = true
			continue
		}
		if char == '"' {
			quoted = !quoted
		}
		if !quoted && (char == '#' || char == ';') {
			return strings.TrimSpace(line[:index])
		}
	}
	return line
}

func gitDirectoryAt(dir string) (string, bool) {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		return "", false
	}
	if info.IsDir() {
		return gitPath, true
	}
	data, err := os.ReadFile(gitPath)
	if err != nil || !strings.HasPrefix(strings.TrimSpace(string(data)), "gitdir:") {
		return "", false
	}
	gitDir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	backlink, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
	if err != nil {
		return "", false
	}
	backlinkPath := strings.TrimSpace(string(backlink))
	if !filepath.IsAbs(backlinkPath) {
		backlinkPath = filepath.Join(gitDir, backlinkPath)
	}
	if resolvedNewPath(backlinkPath) != resolvedNewPath(gitPath) {
		return "", false
	}
	return gitDir, true
}

func gitConfigWorktrees(cwd string) []string {
	for dir := filepath.Clean(cwd); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		gitPath := filepath.Join(dir, ".git")
		info, err := os.Stat(gitPath)
		if err != nil {
			continue
		}
		gitDir := gitPath
		if !info.IsDir() {
			data, err := os.ReadFile(gitPath)
			if err != nil || !strings.HasPrefix(strings.TrimSpace(string(data)), "gitdir:") {
				return []string{""}
			}
			gitDir = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
			if !filepath.IsAbs(gitDir) {
				gitDir = filepath.Join(dir, gitDir)
			}
			backlink, err := os.ReadFile(filepath.Join(gitDir, "gitdir"))
			if err != nil {
				return []string{""}
			}
			backlinkPath := strings.TrimSpace(string(backlink))
			if !filepath.IsAbs(backlinkPath) {
				backlinkPath = filepath.Join(gitDir, backlinkPath)
			}
			if resolvedNewPath(backlinkPath) != resolvedNewPath(gitPath) {
				return []string{""}
			}
		}
		var paths []string
		for _, name := range []string{"config", "config.worktree"} {
			data, err := os.ReadFile(filepath.Join(gitDir, name))
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return []string{""}
			}
			values, valid := gitConfigWorktreeValues(data, gitDir)
			if !valid {
				return []string{""}
			}
			paths = append(paths, values...)
		}
		return paths
	}
	return nil
}

func gitConfigWorktreeValues(data []byte, gitDir string) ([]string, bool) {
	var worktrees []string
	inCore := false
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.SplitN(line, "#", 2)[0])
		line = strings.TrimSpace(strings.SplitN(line, ";", 2)[0])
		if strings.HasPrefix(line, "[") {
			section := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(line, "["), "]"))
			if strings.HasPrefix(strings.ToLower(section), "include") {
				return nil, false
			}
			inCore = strings.EqualFold(section, "core")
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if inCore && ok && strings.EqualFold(strings.TrimSpace(key), "worktree") {
			value = strings.TrimSpace(value)
			if strings.HasPrefix(value, `"`) {
				if unquoted, err := strconv.Unquote(value); err == nil {
					value = unquoted
				}
			}
			if !filepath.IsAbs(value) {
				value = filepath.Join(gitDir, value)
			}
			worktrees = append(worktrees, value)
		}
	}
	return worktrees, true
}

func gitDestinationOutsideWorker(e *shellEnv, args []string, literal []bool, writable []string) string {
	command := -1
	valueOptions := map[string]bool{"-C": true, "--git-dir": true, "--work-tree": true, "-c": true, "--config-env": true, "--exec-path": true, "--namespace": true, "--super-prefix": true}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !literal[i] {
			return "unresolved Git command"
		}
		if valueOptions[arg] {
			i++
			continue
		}
		if strings.HasPrefix(arg, "-") {
			continue
		}
		command = i
		break
	}
	if command < 0 {
		return ""
	}
	if args[command] == "worktree" {
		if command+1 >= len(args) {
			return ""
		}
		start := command + 2
		options := map[string]bool{"-b": true, "-B": true, "--reason": true, "--orphan": true}
		switch args[command+1] {
		case "add", "remove", "lock", "unlock":
			return gitDestinationArg(e, args, literal, start, 1, options, writable)
		case "move":
			if target := gitDestinationArg(e, args, literal, start, 1, options, writable); target != "" {
				return target
			}
			return gitDestinationArg(e, args, literal, start, 2, options, writable)
		case "repair":
			for i := start; i < len(args); i++ {
				if args[i] == "--" {
					continue
				}
				if strings.HasPrefix(args[i], "-") {
					continue
				}
				if target := gitCheckDestination(e, args[i], literal[i], writable); target != "" {
					return target
				}
			}
		}
		return ""
	}
	switch args[command] {
	case "init":
		if target := gitSubcommandPathOption(e, args, literal, command+1, writable, map[string]bool{"--separate-git-dir": true, "--template": true, "-t": true, "--initial-branch": true, "-b": true}); target != "" {
			return target
		}
		return gitDestinationArg(e, args, literal, command+1, 1, map[string]bool{"--separate-git-dir": true, "--template": true, "-t": true, "--initial-branch": true, "-b": true}, writable)
	case "clone":
		if target := gitSubcommandPathOption(e, args, literal, command+1, writable, map[string]bool{"--separate-git-dir": true}); target != "" {
			return target
		}
		return gitDestinationArg(e, args, literal, command+1, 2, map[string]bool{"-b": true, "--branch": true, "-o": true, "--origin": true, "-u": true, "--upload-pack": true, "-j": true, "--jobs": true, "--depth": true, "--shallow-since": true, "--shallow-exclude": true, "--filter": true, "--server-option": true, "--revision": true, "--bundle-uri": true, "-c": true, "--config": true}, writable)
	case "submodule":
		if command+1 < len(args) && args[command+1] == "add" {
			return gitDestinationArg(e, args, literal, command+2, 2, map[string]bool{"-b": true, "--branch": true, "--name": true, "--reference": true, "--depth": true, "--filter": true}, writable)
		}
	}
	return ""
}

func gitSubcommandPathOption(e *shellEnv, args []string, literal []bool, start int, writable []string, valueOptions map[string]bool) string {
	for i := start; i < len(args); i++ {
		arg := args[i]
		if valueOptions[arg] {
			if i+1 >= len(args) {
				return "unresolved Git destination"
			}
			i++
			if arg == "--separate-git-dir" {
				if !literal[i] {
					return "unresolved Git destination"
				}
				if target := gitPathOutsideWorker(e.path(args[i]), writable); target != "" {
					return target
				}
			}
			continue
		}
		if strings.HasPrefix(arg, "--separate-git-dir=") {
			if !literal[i] {
				return "unresolved Git destination"
			}
			if target := gitPathOutsideWorker(e.path(strings.TrimPrefix(arg, "--separate-git-dir=")), writable); target != "" {
				return target
			}
		}
	}
	return ""
}

func gitDestinationArg(e *shellEnv, args []string, literal []bool, start, want int, valueOptions map[string]bool, writable []string) string {
	positionals := 0
	for i := start; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			i++
			for ; i < len(args); i++ {
				positionals++
				if positionals == want {
					return gitCheckDestination(e, args[i], literal[i], writable)
				}
			}
			return ""
		}
		if strings.HasPrefix(arg, "-") {
			if valueOptions[arg] {
				i++
				if i >= len(args) {
					return "unresolved Git destination"
				}
			}
			continue
		}
		positionals++
		if positionals == want {
			return gitCheckDestination(e, arg, literal[i], writable)
		}
	}
	return ""
}

func gitCheckDestination(e *shellEnv, path string, literal bool, writable []string) string {
	if !literal {
		return "unresolved Git destination"
	}
	return gitPathOutsideWorker(e.path(path), writable)
}

func gitPathOutsideWorker(path string, writable []string) string {
	if path == "" {
		return "unresolved Git directory"
	}
	resolved := resolvedNewPath(path)
	for _, root := range writable {
		if lexicallyInside(resolved, resolvedNewPath(root)) {
			return ""
		}
	}
	return path
}

// homeWrite refuses a write to a path in the Worker's posse home outside the
// places the Worker may write.
func (g *guard) homeWrite(e *shellEnv, raw, name string) (bool, guardReason) {
	path := e.path(name)
	if g.workerHome == "" || path == "" {
		return false, guardReason{}
	}
	resolved := resolvedNewPath(path)
	if !lexicallyInside(resolved, resolvedNewPath(g.workerHome)) {
		return false, guardReason{}
	}
	for _, root := range g.writable {
		if lexicallyInside(resolved, resolvedNewPath(root)) {
			return false, guardReason{}
		}
	}
	return refuse(ruleWorkerHomeWrite, raw, "it writes "+path+" in the live posse home "+g.workerHome+", and a Worker writes there only in its Sandbox, Task scratch and Task candidate checkouts")
}

// resolvedNewPath resolves the symlinks of the longest existing ancestor of a
// path that may not exist yet.
func resolvedNewPath(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for {
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(path)
		if parent == path {
			return filepath.Join(path, rest)
		}
		rest = filepath.Join(filepath.Base(path), rest)
		path = parent
	}
}

func lexicallyInside(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// writtenPaths returns the files a file-writing program changes, taken from
// its literal arguments.
func writtenPaths(name string, args []string, literal []bool) []string {
	language := strings.TrimRight(name, "0123456789.")
	editor := name == "sed" || language == "perl" || language == "ruby"
	copier := name == "cp" || name == "mv" || name == "ln" || name == "install"
	var valueOptions map[string]bool
	switch {
	case copier:
		valueOptions = map[string]bool{"-t": true, "-S": true, "-m": true, "-o": true, "-g": true}
	case name == "mkdir" || name == "truncate" || name == "touch" || name == "shred":
		valueOptions = map[string]bool{"-m": true, "-s": true, "-r": true, "-d": true, "-t": true, "-n": true}
	case name == "sed":
		valueOptions = map[string]bool{"-e": true, "-f": true, "-l": true}
	case editor:
		valueOptions = map[string]bool{"-e": true, "-E": true, "-I": true, "-M": true, "-m": true, "-r": true}
	case !slices.Contains([]string{"tee", "rm", "rmdir", "unlink", "chmod", "chown", "chgrp", "rsync", "dd"}, name):
		return nil
	}
	var positionals, targets []string
	inPlace, inline, options := false, false, true
	for index := 0; index < len(args); index++ {
		arg := args[index]
		if !literal[index] {
			arg = ""
		}
		switch {
		case !options || arg == "" || arg == "-" || !strings.HasPrefix(arg, "-"):
			if name == "dd" && strings.HasPrefix(arg, "of=") {
				targets = append(targets, strings.TrimPrefix(arg, "of="))
			}
			positionals = append(positionals, arg)
		case arg == "--":
			options = false
		case strings.HasPrefix(arg, "--target-directory="):
			targets = append(targets, strings.TrimPrefix(arg, "--target-directory="))
		case arg == "--target-directory":
			if index+1 < len(args) {
				if literal[index+1] {
					targets = append(targets, args[index+1])
				}
				index++
			}
		case strings.HasPrefix(arg, "--in-place"):
			inPlace = true
		case copier && !strings.HasPrefix(arg, "--"):
			// Short options bundle, as in -vt DIR, and a value option takes the
			// rest of the bundle or the next argument.
			for offset, option := range arg[1:] {
				if !valueOptions["-"+string(option)] {
					continue
				}
				value := arg[2+offset:]
				if value == "" && index+1 < len(args) {
					index++
					if literal[index] {
						value = args[index]
					}
				}
				if option == 't' {
					targets = append(targets, value)
				}
				break
			}
		case valueOptions[arg[:2]] && len(arg) > 2:
		case valueOptions[arg]:
			if index+1 < len(args) {
				inline = inline || arg == "-e" || arg == "-E" || arg == "-f"
				index++
			}
		case editor && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "i"):
			inPlace = true
		}
	}
	switch name {
	case "cp", "ln", "install", "rsync":
		if len(targets) == 0 && len(positionals) > 1 {
			targets = append(targets, positionals[len(positionals)-1])
		}
	case "chmod", "chown", "chgrp":
		if len(positionals) > 0 {
			targets = append(targets, positionals[1:]...)
		}
	case "dd":
	case "mv", "tee", "rm", "rmdir", "unlink", "mkdir", "truncate", "touch", "shred":
		targets = append(targets, positionals...)
	default:
		// An editor without inline code reads its script from the first operand.
		if inPlace && !inline && len(positionals) > 0 {
			positionals = positionals[1:]
		}
		if inPlace {
			targets = append(targets, positionals...)
		}
	}
	return slices.DeleteFunc(targets, func(target string) bool { return target == "" })
}

// wrapperOptions lists programs that run the rest of their arguments as a
// command, with the options of each that take a value.
var wrapperOptions = map[string]map[string]bool{
	"command": {}, "exec": {"-a": true}, "nohup": {}, "builtin": {}, "time": {"-f": true, "-o": true},
	"nice": {"-n": true}, "ionice": {"-c": true, "-n": true}, "setsid": {}, "stdbuf": {"-i": true, "-o": true, "-e": true},
	"sudo": {"-u": true, "-g": true, "-C": true, "-D": true}, "doas": {"-u": true}, "chrt": {}, "taskset": {},
	"timeout": {"-s": true, "-k": true, "--signal": true, "--kill-after": true}, "watch": {"-n": true, "-d": false},
	"xargs": {"-I": true, "-i": false, "-n": true, "-P": true, "-L": true, "-d": true, "-E": true, "-s": true, "-a": true},
	"flock": {"-w": true, "-E": true}, "unbuffer": {}, "script": {},
}

// skipWrapper drops a wrapper's options and positional operands, returning
// the command it runs.
func skipWrapper(name string, args []string, literal []bool) ([]string, []bool) {
	options := wrapperOptions[name]
	for len(args) > 0 && strings.HasPrefix(args[0], "-") && args[0] != "-" {
		if args[0] == "--" {
			return args[1:], literal[1:]
		}
		takesValue := options[args[0]] && !strings.Contains(args[0], "=")
		args, literal = args[1:], literal[1:]
		if takesValue && len(args) > 0 {
			args, literal = args[1:], literal[1:]
		}
	}
	switch name {
	case "timeout", "chrt", "flock":
		if len(args) > 0 {
			args, literal = args[1:], literal[1:]
		}
	case "taskset":
		if len(args) > 0 {
			args, literal = args[1:], literal[1:]
		}
	case "script":
		for index := 0; index+1 < len(args); index++ {
			if args[index] == "-c" {
				return []string{"sh", "-c", args[index+1]}, []bool{true, true, literal[index+1]}
			}
		}
		return nil, nil
	}
	return args, literal
}

var (
	shells       = map[string]bool{"sh": true, "bash": true, "zsh": true, "dash": true, "ksh": true, "mksh": true, "ash": true, "busybox": true}
	interpreters = regexp.MustCompile(`^(python[0-9.]*|pypy[0-9.]*|node|nodejs|deno|bun|perl[0-9.]*|ruby[0-9.]*|php[0-9.]*|lua[0-9.]*|luajit|tclsh[0-9.]*|osascript|Rscript|julia|expect|awk|gawk|mawk|nawk)$`)
	socketTools  = map[string]bool{"socat": true, "nc": true, "ncat": true, "netcat": true, "curl": true, "websocat": true, "wscat": true}
)

func (g *guard) shell(e *shellEnv, args []string, literal []bool, raw, stdin string, depth int, stdinRedirected bool) (bool, guardReason) {
	// Nested checks set hereInput for their own commands.
	here := g.hereInput
	start := 1
	if filepath.Base(args[0]) == "busybox" {
		if len(args) < 2 || !shells[args[1]] {
			return false, guardReason{}
		}
		start = 2
	}
	if shellNoexec(args[start:]) {
		return false, guardReason{}
	}
	for index := start; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "-c" || strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "c"):
			if index+1 >= len(args) || !literal[index+1] {
				return g.opaque(e, raw, raw)
			}
			return g.check(e.clone(), args[index+1], depth+1, stdinRedirected)
		case arg == "-o" || arg == "+o" || arg == "-O" || arg == "+O" || arg == "--rcfile" || arg == "--init-file":
			index++
		case strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+"):
		default:
			if !literal[index] {
				return g.opaque(e, raw, raw)
			}
			return g.script(e, arg, raw, depth, stdinRedirected)
		}
	}
	if refused, reason := g.check(e.clone(), stdin, depth+1, stdinRedirected); refused || here {
		return refused, reason
	}
	// Input that is not a here-document is output posse cannot evaluate.
	return g.opaque(e, raw, stdin)
}

func shellNoexec(args []string) bool {
	noexec := false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "--":
			return noexec
		case arg == "-c" || strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && strings.Contains(arg, "c"):
			return noexec
		case arg == "-n" || arg == "--noexec":
			noexec = true
		case arg == "+n":
			noexec = false
		case arg == "-o" || arg == "+o":
			if index+1 < len(args) && args[index+1] == "noexec" {
				noexec = arg == "-o"
			}
			index++
		case arg == "-O" || arg == "+O" || arg == "--rcfile" || arg == "--init-file":
			index++
		case strings.HasPrefix(arg, "--rcfile=") || strings.HasPrefix(arg, "--init-file="):
			continue
		case strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--"):
			noexec = noexec || strings.Contains(arg[1:], "n")
		case strings.HasPrefix(arg, "+"):
			if strings.Contains(arg[1:], "n") {
				noexec = false
			}
		case strings.HasPrefix(arg, "--"):
			continue
		default:
			return noexec
		}
	}
	return noexec
}

// script checks a shell script file the command runs.
func (g *guard) script(e *shellEnv, name, raw string, depth int, stdinRedirected bool) (bool, guardReason) {
	contents, ok := g.readFile(e, name)
	if !ok {
		// A file written earlier in this tool call does not exist yet.
		if g.writes(name) {
			return g.opaque(e, raw, g.source)
		}
		return false, guardReason{}
	}
	return g.check(e.clone(), contents, depth+1, stdinRedirected)
}

func (g *guard) interpreter(e *shellEnv, args []string, literal []bool, raw, stdin string, stdinRedirected bool) (bool, guardReason) {
	code, inline := "", false
	for index := 1; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "-c" || arg == "-e" || arg == "-E" || arg == "-r" || arg == "--eval" || arg == "-p" || arg == "--print" || arg == "-m":
			if index+1 < len(args) {
				code += args[index+1] + "\n"
				index++
				inline = true
			}
		case strings.HasPrefix(arg, "-"):
		case inline:
			// Arguments after inline code are data files the code reads.
			index = len(args)
		default:
			if contents, ok := g.readFile(e, arg); ok {
				code += contents + "\n"
			} else {
				code += arg + "\n"
			}
			index = len(args)
		}
	}
	if strings.TrimSpace(code) == "" {
		code = stdin
	}
	name := filepath.Base(args[0])
	if pythonInterpreter(name) && provenPythonInvocation(e, args, literal, stdinRedirected) {
		return false, guardReason{}
	}
	if pythonInterpreter(name) && pythonRunsUnseenCode(e, args) {
		return g.opaque(e, raw, raw+"\n"+code)
	}
	return g.interpreterCode(e, name, raw, raw+"\n"+code+"\n"+stdin)
}

// pythonRunsUnseenCode reports an interactive mode or startup override that
// can run code the command does not show, so any Herdr mention is refused.
func pythonRunsUnseenCode(e *shellEnv, args []string) bool {
	for _, arg := range args[1:] {
		if arg == "-c" || arg == "-m" || arg == "--" || !strings.HasPrefix(arg, "-") {
			break
		}
		if !strings.HasPrefix(arg, "--") && strings.Contains(arg, "i") {
			return true
		}
	}
	for _, name := range []string{"PYTHONINSPECT", "PYTHONSTARTUP", "PYTHONPATH", "PYTHONHOME", "PYTHONUSERBASE"} {
		if e.unknown[name] || e.exported[name] {
			return true
		}
	}
	return false
}

// interpreterCode checks a program for an interpreter. Text that only names
// Herdr, such as Go source importing the herdr package that the program edits,
// cannot reach the session. The program is refused when it names the Herdr
// socket or its variables, or when it can start processes and names herdr as
// a program to run.
func (g *guard) interpreterCode(e *shellEnv, interpreter, raw, code string) (bool, guardReason) {
	code = strings.NewReplacer(`\t`, "\t", `\n`, "\n").Replace(code)
	if g.namesRealSocket(code) {
		return refuse(ruleNamesSessionSocket, raw, "it names the socket of the Herdr session this Worker runs in")
	}
	if !herdrSocketReference.MatchString(code) && !herdrEnvironmentAccess.MatchString(code) && !(startsProcess(interpreter, raw, code) && herdrProgram.MatchString(code)) {
		return false, guardReason{}
	}
	if socket, known := e.socket(); known && g.realSocket != "" && !sameSocket(socket, g.realSocket) {
		return false, guardReason{}
	}
	return refuse(ruleInterpreterHerdr, raw, "it can run herdr or open its socket in a way posse cannot check, and its environment still points at the Worker's Herdr session")
}

var (
	herdrSocketReference   = regexp.MustCompile(`herdr\.sock`)
	herdrEnvironmentAccess = regexp.MustCompile(
		`(?:process\.env|Bun\.env|Deno\.env|os\.environb?|ENVIRON|ENV)\s*(?:\.\s*HERDR_[A-Z0-9_]+|\[\s*b?['"]HERDR_[A-Z0-9_]+['"]|\.\s*[A-Za-z_]\w*\s*\(\s*b?['"]HERDR_[A-Z0-9_]+['"])|` +
			`(?:getenv|os\.Getenv|os\.LookupEnv|System\.getenv|Environment\.GetEnvironmentVariable|std::env::(?:var|var_os))\s*\(\s*['"]HERDR_[A-Z0-9_]+['"]|` +
			`\$ENV\s*\{\s*['"]?HERDR_[A-Z0-9_]+`,
	)
	// herdrProgram matches herdr as a command word or as an absolute,
	// home-relative or ./ executable path, not as a package path or identifier.
	herdrProgram = regexp.MustCompile("(^|[\\s\"'`(\\[,;|&=]|\\$\\()(?:(?:/|~/|\\$\\{?HOME\\}?/|\\./)[^\\s\"'`]*/)?herdr($|[\\s\"'`)\\],;|&])")
	processStart = regexp.MustCompile(`subprocess|os\.(system|popen|exec|spawn|posix_spawn)|pty\.spawn|popen|child_process|exec(Sync|File)\b|spawnSync|\bspawn\s*\(|\bsystem(\s*\(|\s+["'q])|\bexec(\s*\(|\s+["'])|\bqx\s*[({\[/|!'"]|%x[({\[]|shell_exec|passthru|proc_open|pcntl_exec|os\.execute|Open3|Deno\.(Command|run)|Bun\.spawn|do shell script|\bgetline\b|\|&|(?m)^\s*(exec|spawn)\s`)
	awkPipe      = regexp.MustCompile(`\|\s*"|"\s*\|`)
	// pythonDynamicCode imports a module or runs code named by a string.
	pythonDynamicCode = regexp.MustCompile(`(^|[^\w.])(__import__|import_module|exec|eval|compile|getattr)\s*\(`)
	// backtickRuns lists interpreters where a backquoted string runs a command.
	backtickRuns = map[string]bool{"perl": true, "ruby": true, "php": true}
)

// startsProcess reports whether interpreter code, which starts with the raw
// command that runs it, can start another program.
func startsProcess(interpreter, raw, code string) bool {
	language := strings.TrimRight(interpreter, "0123456789.")
	if pythonInterpreter(language) {
		// Text in Python string literals and comments is data, such as test
		// cases an edit script writes; only code can start a process.
		code = raw + "\n" + pythonCode(strings.TrimPrefix(code, raw))
		if pythonDynamicCode.MatchString(code) {
			return true
		}
	}
	if processStart.MatchString(code) {
		return true
	}
	if backtickRuns[language] && strings.Contains(code, "`") {
		return true
	}
	// awk pipes print output into, or reads from, a shell command.
	return strings.HasSuffix(language, "awk") && awkPipe.MatchString(code)
}

// pythonCode blanks the contents of Python comments and string literals other
// than f-strings, whose replacement fields are code.
func pythonCode(code string) string {
	var out strings.Builder
	for index := 0; index < len(code); {
		switch char := code[index]; char {
		case '#':
			end := strings.IndexByte(code[index:], '\n')
			if end < 0 {
				return out.String()
			}
			index += end
		case '\'', '"':
			start := index
			for start > 0 && strings.ContainsRune("rRbBuUfF", rune(code[start-1])) {
				start--
			}
			quote := code[index : index+1]
			if strings.HasPrefix(code[index:], strings.Repeat(quote, 3)) {
				quote = strings.Repeat(quote, 3)
			}
			end := index + len(quote)
			for end < len(code) && !strings.HasPrefix(code[end:], quote) && (len(quote) == 3 || code[end] != '\n') {
				if code[end] == '\\' {
					end++
				}
				end++
			}
			if strings.HasPrefix(code[min(end, len(code)):], quote) {
				end += len(quote)
			}
			end = min(end, len(code))
			if strings.ContainsAny(code[start:index], "fF") {
				out.WriteString(code[index:end])
			} else {
				out.WriteString(quote + quote)
			}
			index = end
		default:
			out.WriteByte(char)
			index++
		}
	}
	return out.String()
}

// executable checks a program named by path: a text script is read and
// checked by its interpreter; a binary is opaque.
func (g *guard) executable(e *shellEnv, program string, args []string, literal []bool, raw string, depth int, stdinRedirected bool) (bool, guardReason) {
	contents, ok := g.readFile(e, program)
	if !ok {
		if g.writes(program) {
			return g.opaque(e, raw, g.source)
		}
		return false, guardReason{}
	}
	firstLine, _, _ := strings.Cut(contents, "\n")
	if !strings.HasPrefix(firstLine, "#!") {
		if bytes.IndexByte([]byte(contents), 0) >= 0 {
			return false, guardReason{}
		}
		return g.check(e.clone(), contents, depth+1, stdinRedirected)
	}
	fields := strings.Fields(strings.TrimPrefix(firstLine, "#!"))
	if len(fields) == 0 {
		return false, guardReason{}
	}
	interpreter := filepath.Base(fields[0])
	if interpreter == "env" && len(fields) > 1 {
		interpreter = filepath.Base(fields[len(fields)-1])
	}
	if shells[interpreter] {
		return g.check(e.clone(), contents, depth+1, stdinRedirected)
	}
	if interpreters.MatchString(interpreter) && !(pythonInterpreter(interpreter) && pythonRunsUnseenCode(e, fields)) {
		return g.interpreterCode(e, interpreter, raw, raw+"\n"+contents)
	}
	return g.opaque(e, raw, raw+"\n"+contents)
}

func (g *guard) readFile(e *shellEnv, name string) (string, bool) {
	path := e.path(name)
	if path == "" || g.visited[path] {
		return "", false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > guardMaxFileSize {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	g.visited[path] = true
	return string(data), true
}

// opaque checks code posse cannot follow (an interpreter, a socket tool, an
// unknown program): it is refused when it refers to Herdr or its socket,
// unless its environment points Herdr at another server and the code does
// not name the session's socket itself.
func (g *guard) opaque(e *shellEnv, raw, code string) (bool, guardReason) {
	code = strings.NewReplacer(`\t`, "\t", `\n`, "\n").Replace(code)
	if !g.mentionsHerdr(code) {
		return false, guardReason{}
	}
	if g.namesRealSocket(code) {
		return refuse(ruleNamesSessionSocket, raw, "it names the socket of the Herdr session this Worker runs in")
	}
	if socket, known := e.socket(); known && g.realSocket != "" && !sameSocket(socket, g.realSocket) {
		return false, guardReason{}
	}
	return refuse(ruleOpaqueHerdr, raw, "it reaches Herdr in a way posse cannot check, and its environment still points at the Worker's Herdr session")
}

var herdrReference = regexp.MustCompile(`(^|[^A-Za-z0-9_.-])herdr($|[^A-Za-z0-9_-])|herdr\.sock|HERDR_SOCKET_PATH|HERDR_BIN_PATH`)

func (g *guard) mentionsHerdr(text string) bool {
	return herdrReference.MatchString(text)
}

func (g *guard) namesRealSocket(text string) bool {
	if g.realSocket == "" {
		return false
	}
	if strings.Contains(text, g.realSocket) {
		return true
	}
	if home := g.userHome; home != "" && strings.HasPrefix(g.realSocket, home+"/") {
		relative := strings.TrimPrefix(g.realSocket, home)
		if strings.Contains(text, "~"+relative) || strings.Contains(text, "$HOME"+relative) || strings.Contains(text, "${HOME}"+relative) {
			return true
		}
	}
	return strings.HasSuffix(g.realSocket, "/.config/herdr/herdr.sock") && strings.Contains(text, ".config/herdr/herdr.sock")
}

// sameSocket catches hard links as well as symlinks and identical paths.
func sameSocket(a, b string) bool {
	if samePath(a, b) {
		return true
	}
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}

// isPosseBinary recognizes renamed Go builds of posse by embedded build info.
// Other opaque native programs remain outside a shell hook's authority.
func (g *guard) isPosseBinary(e *shellEnv, program string) bool {
	path := e.path(program)
	if path == "" {
		return false
	}
	info, err := buildinfo.ReadFile(path)
	return err == nil && info.Path == "github.com/thanhbinh1905/posse/cmd/posse"
}

// textFile reports a regular file that is a script rather than a binary.
func textFile(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	head := make([]byte, 512)
	n, _ := io.ReadFull(file, head)
	head = head[:n]
	return n > 0 && !bytes.HasPrefix(head, []byte("\x7fELF")) && bytes.IndexByte(head, 0) < 0
}

// posseBuild refuses a posse executable other than the one running the guard
// against the Worker home: an older or foreign build would not enforce Worker
// mode, and could migrate the database.
func (g *guard) posseBuild(e *shellEnv, program, raw string) (bool, guardReason) {
	if g.workerHome == "" {
		return false, guardReason{}
	}
	if program != "" && g.posse != "" {
		resolved := program
		if !strings.Contains(program, "/") {
			resolved = e.lookPath(program)
		} else {
			resolved = e.path(program)
		}
		if resolved != "" && samePath(resolved, g.posse) {
			return false, guardReason{}
		}
	}
	home, known := e.posseHome()
	if known && !samePath(home, g.workerHome) {
		return false, guardReason{}
	}
	return refuse(rulePosseBuild, raw, "it runs a posse build other than the installed one against the Worker's posse home")
}

func (g *guard) curl(e *shellEnv, args []string, literal []bool, raw string) (bool, guardReason) {
	for index := 1; index < len(args); index++ {
		arg := args[index]
		if !literal[index] {
			if g.mentionsHerdr(raw) {
				return g.opaque(e, raw, strings.Join(args, " "))
			}
			continue
		}
		if arg == "--" {
			break
		}
		socket := ""
		switch {
		case arg == "--unix-socket":
			index++
			if index >= len(args) || !literal[index] || args[index] == "" {
				return refuse(ruleCurlUnknownSocket, raw, "posse cannot tell which Herdr server curl reaches")
			}
			socket = args[index]
		case strings.HasPrefix(arg, "--unix-socket="):
			socket = strings.TrimPrefix(arg, "--unix-socket=")
		}
		if socket == "" {
			continue
		}
		socket = e.path(socket)
		if socket == "" || g.realSocket == "" {
			return refuse(ruleCurlUnknownSocket, raw, "posse cannot tell which Herdr server curl reaches")
		}
		if sameSocket(socket, g.realSocket) {
			return refuse(ruleCurlSessionSocket, raw, "it targets the Herdr session this Worker runs in")
		}
	}
	return false, guardReason{}
}

func (g *guard) herdr(e *shellEnv, args []string, literal []bool) (bool, guardReason) {
	display := strings.Join(args, " ")
	for index := range args {
		if !literal[index] {
			return refuse(ruleHerdrDynamicArgs, display, "posse cannot tell what this herdr command does")
		}
	}
	positionals := []string{}
	targetKnown := true
	// Help is read-only only before the `--` delimiter. After `--`,
	// even --help may be a label or pane command argument.
	for index := 1; index < len(args); index++ {
		arg := args[index]
		switch {
		case arg == "--":
			positionals = append(positionals, args[index+1:]...)
			index = len(args)
		case readOnlyHerdrFlags[arg]:
			return false, guardReason{}
		case arg == "--session" || arg == "--remote" || strings.HasPrefix(arg, "--session=") || strings.HasPrefix(arg, "--remote="):
			targetKnown = false
			if !strings.Contains(arg, "=") {
				index++
			}
		case strings.HasPrefix(arg, "-"):
		default:
			positionals = append(positionals, arg)
		}
	}
	if readOnlyHerdr(positionals) {
		return false, guardReason{}
	}
	socket, known := e.socket()
	if !known || !targetKnown {
		return refuse(ruleHerdrUnknownServer, display, "posse cannot tell which Herdr server it reaches")
	}
	if g.realSocket == "" || sameSocket(socket, g.realSocket) {
		if g.realSocket != "" && e.values["HERDR_SOCKET_PATH"] == "" {
			return refuse(ruleHerdrDefaultSocket, display, "the default socket reaches the User's Herdr server")
		}
		return refuse(ruleHerdrSessionChange, display, "it changes the Herdr session this Worker runs in")
	}
	return false, guardReason{}
}

var readOnlyHerdrFlags = map[string]bool{"--help": true, "-h": true, "--version": true, "-V": true, "--skill": true, "--default-config": true}

// readOnlyHerdr reports whether herdr positionals name a command that only
// reads state.
func readOnlyHerdr(positionals []string) bool {
	if len(positionals) == 0 {
		return false
	}
	switch positionals[0] {
	case "status", "help", "completion":
		return true
	case "api":
		return len(positionals) > 1 && (positionals[1] == "schema" || positionals[1] == "snapshot")
	}
	if len(positionals) == 1 {
		return false
	}
	switch positionals[1] {
	case "list", "get", "read", "status", "explain", "wait-output":
		return true
	}
	return false
}

var (
	validName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	simpleVar = regexp.MustCompile(`^\$(\{([A-Za-z_][A-Za-z0-9_]*)\}|([A-Za-z_][A-Za-z0-9_]*))$`)
)

var provenPythonInspections = func() []*regexp.Regexp {
	literal := `(?:'[^'\\\r\n]*(?:\\.[^'\\\r\n]*)*'|"[^"\\\r\n]*(?:\\.[^"\\\r\n]*)*")`
	return []*regexp.Regexp{
		regexp.MustCompile(`(?s)^\s*print\s*\(\s*` + literal + `\s*\)\s*;?\s*$`),
		regexp.MustCompile(`(?s)^\s*from\s+pathlib\s+import\s+Path\s*[;\n]\s*print\s*\(\s*Path\s*\(\s*` + literal + `\s*\)\s*\.\s*read_text\s*\(\s*\)\s*\)\s*;?\s*$`),
		regexp.MustCompile(`(?s)^\s*import\s+importlib\.metadata\s*;\s*print\s*\(\s*importlib\.metadata\.version\s*\(\s*` + literal + `\s*\)\s*\)\s*;?\s*$`),
		regexp.MustCompile(`(?s)^\s*from\s+importlib\.metadata\s+import\s+version\s*;\s*print\s*\(\s*version\s*\(\s*` + literal + `\s*\)\s*\)\s*;?\s*$`),
		regexp.MustCompile(`(?s)^\s*import\s+sys\s*;\s*print\s*\(\s*sys\.version(?:_info)?\s*\)\s*;?\s*$`),
		regexp.MustCompile(`(?s)^\s*import\s+sys\s*;\s*print\s*\(\s*` + literal + `\s*,\s*sys\.version(?:_info)?\s*\)\s*;?\s*$`),
	}
}()

func pythonInterpreter(name string) bool {
	return strings.HasPrefix(name, "python") || strings.HasPrefix(name, "pypy")
}

// provenPythonInvocation allows only a literal -c command in the default,
// non-interactive mode. Other arguments, explicit stdin and startup environment
// overrides leave Python execution outside the guard's narrow proof.
func provenPythonInvocation(e *shellEnv, args []string, literal []bool, stdinRedirected bool) bool {
	if stdinRedirected || len(args) != 3 || len(literal) != 3 || !literal[0] || !literal[1] || !literal[2] || args[1] != "-c" {
		return false
	}
	for _, name := range []string{"PYTHONINSPECT", "PYTHONSTARTUP", "PYTHONPATH", "PYTHONHOME", "PYTHONUSERBASE"} {
		if e.unknown[name] || e.exported[name] {
			return false
		}
	}
	return provenPythonInspection(args[2])
}

// provenPythonInspection recognizes a few single-purpose read-only probes.
// Other interpreter programs remain opaque and are checked conservatively.
func provenPythonInspection(code string) bool {
	code = strings.TrimSpace(code)
	for _, pattern := range provenPythonInspections {
		if pattern.MatchString(code) {
			return true
		}
	}
	return false
}

// shellEnv tracks the environment and working directory a command will see,
// as far as the script shows them. A variable set from an expansion posse
// cannot resolve is unknown; an unknown working directory is empty.
type shellEnv struct {
	values   map[string]string
	exported map[string]bool
	unknown  map[string]bool
	cwd      string
}

func newShellEnv(env []string) *shellEnv {
	state := &shellEnv{values: map[string]string{}, exported: map[string]bool{}, unknown: map[string]bool{}}
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok {
			state.values[name], state.exported[name] = value, true
		}
	}
	return state
}

func (e *shellEnv) hasGitDirectoryOverride() bool {
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_CONFIG_COUNT", "GIT_CONFIG_PARAMETERS"} {
		if e.unknown[name] || e.exported[name] && e.values[name] != "" {
			return true
		}
	}
	return false
}

func (e *shellEnv) clone() *shellEnv {
	copied := &shellEnv{values: map[string]string{}, exported: map[string]bool{}, unknown: map[string]bool{}, cwd: e.cwd}
	for key, value := range e.values {
		copied.values[key] = value
	}
	for key := range e.exported {
		copied.exported[key] = true
	}
	for key := range e.unknown {
		copied.unknown[key] = true
	}
	return copied
}

// envPrefix applies `env [-i] [-u NAME] [-C DIR] [-S STRING] [NAME=VALUE]...`
// and returns the command that follows, and the -S string when there is one.
func (e *shellEnv) envPrefix(args []string, literal []bool) ([]string, []bool, string) {
	split := ""
	for len(args) > 0 {
		arg := args[0]
		if !literal[0] {
			name, _, assignment := strings.Cut(arg, "=")
			if !assignment || !validName.MatchString(name) {
				break
			}
			// The value is dynamic, but an unrelated assignment does not
			// make a known Herdr socket or the following program unknown.
			delete(e.values, name)
			e.unknown[name], e.exported[name] = true, true
			args, literal = args[1:], literal[1:]
			continue
		}
		switch {
		case arg == "-i" || arg == "--ignore-environment" || arg == "-":
			e.values, e.exported, e.unknown = map[string]string{}, map[string]bool{}, map[string]bool{}
		case arg == "-u" || arg == "--unset":
			if len(args) > 1 {
				e.unset(args[1])
				args, literal = args[1:], literal[1:]
			}
		case strings.HasPrefix(arg, "--unset="):
			e.unset(strings.TrimPrefix(arg, "--unset="))
		case strings.HasPrefix(arg, "-u") && len(arg) > 2:
			e.unset(arg[2:])
		case arg == "-C" || arg == "--chdir":
			if len(args) > 1 {
				e.cwd = e.path(args[1])
				args, literal = args[1:], literal[1:]
			}
		case arg == "-S" || arg == "--split-string":
			if len(args) > 1 {
				split = args[1]
				args, literal = args[1:], literal[1:]
			}
		case strings.HasPrefix(arg, "-S") && len(arg) > 2:
			split = arg[2:]
		case strings.HasPrefix(arg, "-"):
		case strings.Contains(arg, "=") && validName.MatchString(arg[:strings.Index(arg, "=")]):
			name, value, _ := strings.Cut(arg, "=")
			e.values[name], e.exported[name] = value, true
			delete(e.unknown, name)
		default:
			return args, literal, split
		}
		args, literal = args[1:], literal[1:]
	}
	return args, literal, split
}

func (e *shellEnv) assign(script string, assign *syntax.Assign, export bool) {
	if assign.Name == nil {
		return
	}
	name := assign.Name.Value
	if export {
		e.exported[name] = true
	}
	if assign.Naked {
		return
	}
	if assign.Value == nil {
		e.values[name] = ""
		delete(e.unknown, name)
		return
	}
	value, ok := e.word(script, assign.Value)
	if !ok || assign.Append || assign.Array != nil {
		e.unknown[name] = true
		return
	}
	e.values[name] = value
	delete(e.unknown, name)
}

func (e *shellEnv) unset(name string) {
	delete(e.values, name)
	delete(e.exported, name)
	delete(e.unknown, name)
}

// path resolves a file name against the tracked working directory and HOME.
func (e *shellEnv) path(name string) string {
	if strings.HasPrefix(name, "~/") && !e.unknown["HOME"] && e.values["HOME"] != "" {
		name = filepath.Join(e.values["HOME"], name[2:])
	}
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	if e.cwd == "" {
		return ""
	}
	path := filepath.Join(e.cwd, name)
	// posse does not know where a mktemp path is, so `..` out of it is unknown.
	if strings.HasPrefix(e.cwd, mktempPath) && path != mktempPath && !strings.HasPrefix(path, mktempPath+"/") {
		return ""
	}
	return path
}

// lookPath resolves a program name through the tracked PATH.
func (e *shellEnv) lookPath(name string) string {
	if e.unknown["PATH"] {
		return ""
	}
	for _, directory := range filepath.SplitList(e.values["PATH"]) {
		if directory == "" {
			continue
		}
		candidate := e.path(filepath.Join(directory, name))
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	if path, err := exec.LookPath(name); err == nil && e.values["PATH"] == os.Getenv("PATH") {
		return path
	}
	return ""
}

// posseHome resolves the posse home a posse command uses with this
// environment.
func (e *shellEnv) posseHome() (string, bool) {
	if e.unknown["POSSE_HOME"] || e.unknown["HOME"] {
		return "", false
	}
	home := e.values["POSSE_HOME"]
	if home == "" || !e.exported["POSSE_HOME"] {
		if e.values["HOME"] == "" || e.unknown["XDG_CONFIG_HOME"] {
			return "", false
		}
		lookup := func(name string) string {
			if name == "POSSE_HOME" || e.values[name] == "" || !e.exported[name] && name != "HOME" {
				return ""
			}
			return e.path(e.values[name])
		}
		pointer, err := config.HomePointerPath(lookup)
		if err != nil {
			return "", false
		}
		if strings.HasPrefix(pointer, mktempPath) {
			// A fresh temp directory holds no pointer.
			home = filepath.Join(lookup("HOME"), ".posse")
		} else {
			resolved, err := config.ResolveHome(lookup)
			if err != nil {
				return "", false
			}
			home = resolved.Path
		}
	}
	// posse resolves a relative home against the directory it runs in.
	home = e.path(home)
	return home, home != ""
}

// mktempPath stands for the path `$(mktemp ...)` prints. mktemp creates it,
// so neither it nor a path below it is an existing posse home or Herdr socket.
// The NUL byte keeps it from naming a real file.
const mktempPath = "/\x00mktemp"

// word returns a word's value when it is literal, quoted text, a plain
// $NAME / ${NAME} of a known variable, or a path that starts at mktempPath,
// alone or after NAME=, and stays below it.
func (e *shellEnv) word(script string, word *syntax.Word) (string, bool) {
	var builder strings.Builder
	for _, part := range word.Parts {
		value, ok := e.part(script, part)
		if !ok {
			return "", false
		}
		builder.WriteString(value)
	}
	value := builder.String()
	if index := strings.Index(value, mktempPath); index >= 0 {
		below := value[index+len(mktempPath):]
		if index > 0 && value[index-1] != '=' || below != "" && !strings.HasPrefix(below, "/") || slices.Contains(strings.Split(below, "/"), "..") {
			return "", false
		}
	}
	return value, true
}

func (e *shellEnv) part(script string, part syntax.WordPart) (string, bool) {
	switch part := part.(type) {
	case *syntax.Lit:
		return part.Value, true
	case *syntax.SglQuoted:
		return part.Value, !part.Dollar
	case *syntax.DblQuoted:
		var builder strings.Builder
		for _, inner := range part.Parts {
			value, ok := e.part(script, inner)
			if !ok {
				return "", false
			}
			builder.WriteString(value)
		}
		return builder.String(), true
	case *syntax.CmdSubst:
		if sourceText(script, part) == "$(pwd)" && e.cwd != "" {
			return e.cwd, true
		}
		if gitTopLevelCall(part) && e.cwd != "" && !e.hasGitDirectoryOverride() {
			if root, ok := gitTopLevelDirectory(e.cwd, e); ok {
				return root, true
			}
		}
		if mktempCall(part) {
			return mktempPath, true
		}
		return "", false
	case *syntax.ParamExp:
		match := simpleVar.FindStringSubmatch(sourceText(script, part))
		if match == nil {
			return "", false
		}
		name := match[2] + match[3]
		if e.unknown[name] {
			return "", false
		}
		return e.values[name], true
	}
	return "", false
}

func gitTopLevelDirectory(cwd string, e *shellEnv) (string, bool) {
	for dir := filepath.Clean(cwd); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		if _, ok := gitDirectoryAt(dir); !ok {
			continue
		}
		worktrees, known := gitConfigWorktreesWithEnv(e, cwd)
		if !known {
			return "", false
		}
		for _, worktree := range worktrees {
			if worktree == "" || resolvedNewPath(worktree) != resolvedNewPath(dir) {
				return "", false
			}
		}
		return dir, true
	}
	return "", false
}

func gitEnvironmentBool(value string) (bool, bool) {
	switch strings.ToLower(value) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

func gitConfigWorktreesWithEnv(e *shellEnv, cwd string) ([]string, bool) {
	paths := []string{}
	if e.unknown["GIT_CONFIG_NOSYSTEM"] {
		return nil, false
	}
	noSystem := false
	if e.exported["GIT_CONFIG_NOSYSTEM"] && e.values["GIT_CONFIG_NOSYSTEM"] != "" {
		var valid bool
		noSystem, valid = gitEnvironmentBool(e.values["GIT_CONFIG_NOSYSTEM"])
		if !valid {
			return nil, false
		}
	}
	if !noSystem {
		if e.unknown["GIT_CONFIG_SYSTEM"] {
			return nil, false
		}
		system := "/etc/gitconfig"
		if e.exported["GIT_CONFIG_SYSTEM"] && e.values["GIT_CONFIG_SYSTEM"] != "" {
			system = e.path(e.values["GIT_CONFIG_SYSTEM"])
		}
		paths = append(paths, system)
	}
	if e.unknown["GIT_CONFIG_GLOBAL"] || e.unknown["HOME"] || e.unknown["XDG_CONFIG_HOME"] {
		return nil, false
	}
	if e.exported["GIT_CONFIG_GLOBAL"] && e.values["GIT_CONFIG_GLOBAL"] != "" {
		paths = append(paths, e.path(e.values["GIT_CONFIG_GLOBAL"]))
	} else if home := e.values["HOME"]; home != "" {
		if xdg := e.values["XDG_CONFIG_HOME"]; xdg != "" && e.exported["XDG_CONFIG_HOME"] {
			paths = append(paths, filepath.Join(xdg, "git", "config"))
		} else {
			paths = append(paths, filepath.Join(home, ".config", "git", "config"))
		}
		paths = append(paths, filepath.Join(home, ".gitconfig"))
	}
	var worktrees []string
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, false
		}
		values, valid := gitConfigWorktreeValues(data, filepath.Dir(path))
		if !valid {
			return nil, false
		}
		worktrees = append(worktrees, values...)
	}
	local := gitConfigWorktrees(cwd)
	for _, worktree := range local {
		if worktree == "" {
			return nil, false
		}
	}
	if len(local) > 0 {
		worktrees = append(worktrees, local...)
	}
	if len(worktrees) == 0 {
		return nil, true
	}
	return worktrees[len(worktrees)-1:], true
}

func gitTopLevelCall(subst *syntax.CmdSubst) bool {
	if len(subst.Stmts) != 1 {
		return false
	}
	stmt := subst.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Background || stmt.Coprocess || len(stmt.Redirs) > 0 || len(call.Assigns) > 0 || len(call.Args) != 3 {
		return false
	}
	return call.Args[0].Lit() == "git" && call.Args[1].Lit() == "rev-parse" && call.Args[2].Lit() == "--show-toplevel"
}

// mktempCall reports a command substitution that only runs mktemp and prints
// the path it creates.
func mktempCall(subst *syntax.CmdSubst) bool {
	if len(subst.Stmts) != 1 {
		return false
	}
	stmt := subst.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || stmt.Background || stmt.Coprocess || len(stmt.Redirs) > 0 || len(call.Assigns) > 0 || len(call.Args) == 0 {
		return false
	}
	if name := call.Args[0].Lit(); name != "mktemp" && name != "/usr/bin/mktemp" && name != "/bin/mktemp" {
		return false
	}
	for _, arg := range call.Args[1:] {
		if value := arg.Lit(); value == "--help" || value == "--version" {
			return false
		}
	}
	return true
}

// socket resolves the Herdr socket a herdr command reaches with this
// environment, the way the herdr CLI does.
func (e *shellEnv) socket() (string, bool) {
	if e.unknown["HERDR_SOCKET_PATH"] {
		return "", false
	}
	if e.values["HERDR_SOCKET_PATH"] == "" || !e.exported["HERDR_SOCKET_PATH"] {
		if e.unknown["HERDR_CONFIG_PATH"] || e.unknown["HERDR_SESSION"] {
			return "", false
		}
		if e.values["HERDR_CONFIG_PATH"] == "" || !e.exported["HERDR_CONFIG_PATH"] {
			if e.unknown["XDG_CONFIG_HOME"] {
				return "", false
			}
			if (e.values["XDG_CONFIG_HOME"] == "" || !e.exported["XDG_CONFIG_HOME"]) && e.unknown["HOME"] {
				return "", false
			}
		}
	}
	// The guard models the external Herdr CLI, which does not read Posse's
	// test-only socket override; Client.Run materializes it as HERDR_SOCKET_PATH.
	env := []string{}
	for name, value := range e.values {
		if e.exported[name] && name != "POSSE_TEST_HERDR" && name != "POSSE_TEST_HERDR_SOCKET_PATH" {
			env = append(env, name+"="+value)
		}
	}
	// herdr resolves a relative socket path against the directory it runs in.
	socket := e.path(herdr.SocketPath(env))
	return socket, socket != ""
}

func sourceText(script string, node syntax.Node) string {
	start, end := int(node.Pos().Offset()), int(node.End().Offset())
	if start < 0 || end > len(script) || start >= end {
		return ""
	}
	return script[start:end]
}

func quoteArgv(argv []string) []string {
	quoted := make([]string, len(argv))
	for index, arg := range argv {
		quoted[index] = shellQuote(arg)
	}
	return quoted
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	return line
}
