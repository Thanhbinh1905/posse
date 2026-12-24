package app

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

const (
	taskUsageTimeout = 5 * time.Second
	leadUsageTimeout = time.Minute
	leadUsagePeriod  = 24 * time.Hour
	maxSessionLine   = 64 << 20
	sessionTimeForm  = "2006-01-02T15:04:05.000Z"
)

type tokenUsage struct {
	Input       int64 `json:"input"`
	CacheRead   int64 `json:"cache_read"`
	CacheWrite  int64 `json:"cache_write"`
	Output      int64 `json:"output"`
	Requests    int64 `json:"requests"`
	Compactions int64 `json:"compactions"`
}

// usageRow has no numbers when no session could be read, and Incomplete when
// some of the numbers are missing.
type usageRow struct {
	Version string `json:"version"`
	Model   string `json:"model"`
	*tokenUsage
	Incomplete bool `json:"incomplete,omitempty"`
}

// sessionTokens reads the token names of Pi, then Claude, then Codex. Codex
// counts cached tokens as input too.
type sessionTokens struct {
	Input, Output, CacheRead, CacheWrite int64
	InputTokens                          int64 `json:"input_tokens"`
	OutputTokens                         int64 `json:"output_tokens"`
	ClaudeRead                           int64 `json:"cache_read_input_tokens"`
	ClaudeWrite                          int64 `json:"cache_creation_input_tokens"`
	CodexRead                            int64 `json:"cached_input_tokens"`
	CodexWrite                           int64 `json:"cache_write_input_tokens"`
}

type sessionLine struct {
	Type, Subtype, ID, UUID, Timestamp, CWD string
	Usage                                   sessionTokens
	Message                                 struct {
		ID, Role, Model string
		Usage           sessionTokens
	}
	Payload struct {
		CWD, Model string
		ResponseID string `json:"response_id"`
		Usage      sessionTokens
	}
}

type sessionRequest struct {
	model string
	usage tokenUsage
}

// sessionScan adds up the session files of Claude, Codex and Pi. It counts a
// request once, however many lines or copied files repeat it.
type sessionScan struct {
	since      string
	until      string
	requests   map[string]sessionRequest
	files      int
	fresh      int
	incomplete bool
}

func (scan *sessionScan) tree(ctx context.Context, root string, wanted func(string, fs.FileInfo) bool, cwds ...string) {
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() && filepath.Ext(path) == ".jsonl" {
			var info fs.FileInfo
			if info, err = entry.Info(); err == nil && wanted(path, info) {
				err = scan.file(ctx, path, cwds)
			}
		}
		scan.incomplete = scan.incomplete || err != nil && !errors.Is(err, fs.ErrNotExist) || ctx.Err() != nil
		return ctx.Err()
	})
}

func (scan *sessionScan) file(ctx context.Context, path string, cwds []string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	lines := bufio.NewScanner(file)
	lines.Buffer(nil, maxSessionLine)
	owned, model := len(cwds) == 0, "unknown"
	for lines.Scan() && ctx.Err() == nil {
		data := lines.Bytes()
		if owned && !bytes.Contains(data, []byte(`"usage"`)) && !bytes.Contains(data, []byte("compact")) && !bytes.Contains(data, []byte("turn_context")) {
			continue
		}
		var line sessionLine
		var mismatch *json.UnmarshalTypeError
		if err := json.Unmarshal(data, &line); err != nil && !errors.As(err, &mismatch) {
			scan.incomplete = scan.incomplete || owned
			continue
		}
		if cwd := cmp.Or(line.CWD, line.Payload.CWD); !owned && cwd != "" {
			if !slices.ContainsFunc(cwds, func(root string) bool { return pathWithin(root, cwd) }) {
				return nil
			}
			owned = true
		}
		key, tokens, compactions := cmp.Or(line.UUID, line.ID+line.Timestamp), line.Usage, int64(0)
		switch {
		case line.Type == "turn_context":
			model = cmp.Or(line.Payload.Model, model)
			continue
		case line.Type == "assistant" || line.Type == "message" && line.Message.Role == "assistant":
			if line.Message.Model == "<synthetic>" {
				continue
			}
			model = cmp.Or(line.Message.Model, model)
			key, tokens = cmp.Or(line.Message.ID, key), line.Message.Usage
		case line.Type == "token_usage_record":
			key, tokens = cmp.Or(line.Payload.ResponseID, key), line.Payload.Usage
		case line.Subtype == "compact_boundary" || line.Type == "compacted" || line.Type == "compaction":
			compactions = 1
		default:
			continue
		}
		scan.add(line.Timestamp, key, model, tokens, compactions)
	}
	if owned {
		scan.files++
	}
	return errors.Join(lines.Err(), ctx.Err())
}

func (scan *sessionScan) add(at, key, model string, t sessionTokens, compactions int64) {
	if at >= scan.until {
		return
	}
	usage := tokenUsage{
		Input:     t.Input + t.InputTokens - t.CodexRead - t.CodexWrite,
		CacheRead: t.CacheRead + t.ClaudeRead + t.CodexRead, CacheWrite: t.CacheWrite + t.ClaudeWrite + t.CodexWrite,
		Output: t.Output + t.OutputTokens, Compactions: compactions,
	}
	if compactions == 0 || t != (sessionTokens{}) {
		usage.Requests = 1
	}
	if at != "" && at < scan.since {
		model = ""
	} else {
		scan.fresh++
	}
	// Claude can write a request before its last output token is counted.
	if seen, ok := scan.requests[key]; !ok || seen.model != "" && model != "unknown" && seen.usage.Output <= usage.Output {
		scan.requests[key] = sessionRequest{model, usage}
	}
}

func (scan *sessionScan) rows(version, model string) []any {
	totals := map[string]*tokenUsage{}
	for _, request := range scan.requests {
		if request.model == "" {
			continue
		}
		total := totals[request.model]
		if total == nil {
			total = &tokenUsage{}
			totals[request.model] = total
		}
		total.Input += request.usage.Input
		total.CacheRead += request.usage.CacheRead
		total.CacheWrite += request.usage.CacheWrite
		total.Output += request.usage.Output
		total.Requests += request.usage.Requests
		total.Compactions += request.usage.Compactions
	}
	if len(totals) == 0 && scan.files > 0 && !scan.incomplete {
		totals[model] = &tokenUsage{}
	} else if len(totals) == 0 {
		return []any{usageRow{Version: version, Model: model, Incomplete: true}}
	}
	rows := make([]any, 0, len(totals))
	for model, total := range totals {
		rows = append(rows, usageRow{version, model, total, scan.incomplete || total.Requests < total.Compactions && total.Output == 0})
	}
	return rows
}

func newSessionScan(since int64, until time.Time) *sessionScan {
	return &sessionScan{since: time.UnixMilli(since).UTC().Format(sessionTimeForm), until: until.UTC().Format(sessionTimeForm), requests: map[string]sessionRequest{}}
}

func userSessions(kind string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(harnessLayouts[kind].userDir(home), harnessLayouts[kind].sessions)
}

// saveTaskUsage records what the Task used since an interrupted Teardown last
// recorded it, before the Teardown deletes the sessions.
func (s *Service) saveTaskUsage(ctx context.Context, db *store.DB, home string, project store.Project, task store.Task) error {
	now := time.Now()
	last, err := db.LastUsage(ctx, project.ID, task.ID)
	if err != nil {
		return err
	}
	scan := newSessionScan(last, now)
	limited, cancel := context.WithTimeout(ctx, taskUsageTimeout)
	defer cancel()
	state := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(task.Seq), "harness-home", "state")
	for kind, layout := range harnessLayouts {
		scan.tree(limited, filepath.Join(state, filepath.Base(layout.envKey), layout.sessions), func(string, fs.FileInfo) bool { return true })
		if task.WorktreePath == "" || samePath(task.WorktreePath, project.Root) {
			continue
		}
		resolved, _ := filepath.EvalSymlinks(task.WorktreePath)
		scan.tree(limited, userSessions(kind), func(_ string, info fs.FileInfo) bool { return info.ModTime().UnixMilli() >= task.CreatedAt }, task.WorktreePath, cmp.Or(resolved, task.WorktreePath))
	}
	if last != 0 && scan.fresh == 0 {
		return nil
	}
	rows := map[string][]any{"usage": scan.rows(s.currentVersion(), cmp.Or(task.Model, "unknown"))}
	if last == 0 {
		limited, cancel := context.WithTimeout(ctx, taskUsageTimeout)
		defer cancel()
		repositories := taskRepositories(limited, db, project, task)
		if task.Merged() {
			rows["changed_lines"] = []any{s.changedLines(limited, repositories)}
		}
		for _, repository := range repositories {
			if repository.MergeMode == "greenhouse" {
				rows["greenhouse_usage"] = append(rows["greenhouse_usage"], s.greenhouseUsage(limited, repository)...)
			}
		}
	}
	return db.RecordUsage(ctx, now, project.ID, task.ID, rows)
}

// saveLeadUsage records once a day what the Lead used since the last record.
// The first record has no numbers: an earlier Posse version used those tokens.
func (s *Service) saveLeadUsage(ctx context.Context, db *store.DB, project store.Project) error {
	now := time.Now()
	last, err := db.LastUsage(ctx, project.ID, 0)
	if err != nil || now.Sub(time.UnixMilli(last)) < leadUsagePeriod {
		return err
	}
	sessions, err := db.LeadSessions(ctx, project.ID)
	if err != nil {
		return err
	}
	scan := newSessionScan(last, now)
	limited, cancel := context.WithTimeout(ctx, leadUsageTimeout)
	defer cancel()
	for kind := range harnessLayouts {
		if last == 0 {
			break
		}
		scan.tree(limited, userSessions(kind), func(path string, info fs.FileInfo) bool {
			if !slices.ContainsFunc(sessions, func(session string) bool {
				return strings.Contains(path, strings.TrimSuffix(filepath.Base(session), ".jsonl"))
			}) {
				return false
			}
			scan.files++
			return info.ModTime().UnixMilli() >= last
		})
	}
	return db.RecordUsage(ctx, now, project.ID, 0, map[string][]any{"usage": scan.rows(s.currentVersion(), "unknown")})
}

func taskRepositories(ctx context.Context, db *store.DB, project store.Project, task store.Task) []store.Task {
	if project.Kind != store.ProjectKindWorkspace {
		return []store.Task{task}
	}
	members, _ := workspaceMembers(ctx, db, project, task)
	tasks := make([]store.Task, 0, len(members))
	for _, member := range members {
		tasks = append(tasks, member.task)
	}
	return tasks
}

// greenhouseUsage lists the model attempts of the latest Greenhouse run.
func (s *Service) greenhouseUsage(ctx context.Context, task store.Task) []any {
	run, err := s.readGreenhouseRun(ctx, task.WorktreePath, "")
	if err != nil {
		return []any{usageRow{Version: s.currentVersion(), Model: "unknown", Incomplete: true}}
	}
	var rows []any
	for _, attempt := range run.attempts {
		rows = append(rows, map[string]any{"version": s.currentVersion(), "model": cmp.Or(attempt.Model, attempt.Backend), "tokens": attempt.Usage, "incomplete": attempt.Usage == nil})
	}
	return rows
}

func (s *Service) changedLines(ctx context.Context, tasks []store.Task) map[string]any {
	added, deleted, incomplete := 0, 0, len(tasks) == 0
	for _, task := range tasks {
		if task.MergedRef == "" {
			continue
		}
		head := cmp.Or(task.GatedSHA, "HEAD")
		diff, err := gitOutput(ctx, task.WorktreePath, "diff", "--numstat", task.BaseRef+"..."+head)
		if err != nil || diff == "" {
			// The target holds the branch itself after a fast-forward or a merge
			// commit. Its own commits start at the last rebase or the first commit.
			reflog, _ := gitOutput(ctx, task.WorktreePath, "log", "--walk-reflogs", "--format=%H %gs", "HEAD")
			start, own := "", false
			for entry := range strings.Lines(reflog) {
				commit, action, _ := strings.Cut(entry, " ")
				rebased := strings.Contains(action, "(start)")
				if rebased || own {
					start = commit
				}
				if rebased {
					break
				}
				own = strings.HasPrefix(action, "commit") || strings.HasPrefix(action, "cherry-pick")
			}
			if diff = ""; start != "" {
				diff, err = gitOutput(ctx, task.WorktreePath, "log", "--first-parent", "--no-merges", "--numstat", "--format=", start+".."+head)
			}
		}
		incomplete = incomplete || err != nil || diff == ""
		for line := range strings.Lines(diff) {
			if fields := strings.Fields(line); len(fields) > 2 {
				plus, _ := strconv.Atoi(fields[0])
				minus, _ := strconv.Atoi(fields[1])
				added, deleted = added+plus, deleted+minus
			}
		}
	}
	if incomplete {
		return map[string]any{"version": s.currentVersion(), "incomplete": true}
	}
	return map[string]any{"version": s.currentVersion(), "added": added, "deleted": deleted}
}
