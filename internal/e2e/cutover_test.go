//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

//go:embed testdata/cutover-source-schema.sql
var cutoverSourceSchema string

// TestCutoverImportsOpenStateAndRollbackRestoresArchive runs the section 9
// cutover through `posse update --integrations` and then its rollback
// commands. POSSE_E2E_CUTOVER_SOURCE names a read-only copy of a live
// posse.db to convert instead of the seeded fixture; POSSE_E2E_CUTOVER_OLD_BINARY
// names the pre-cutover posse, whose `posse status --all` must list the same
// open Tasks before the cutover and after the rollback.
func TestCutoverImportsOpenStateAndRollbackRestoresArchive(t *testing.T) {
	root := newFixtureRoot(t, herdr.TestRootName())
	binDir := filepath.Join(root, "bin")
	for _, dir := range []string{binDir, "home", "posse", "claude", "codex", "roots"} {
		if err := os.MkdirAll(filepath.Join(root, strings.TrimPrefix(dir, root)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	binary := filepath.Join(binDir, "posse")
	build := exec.Command("go", "build", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	if err := os.WriteFile(filepath.Join(binDir, "claude"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	herdrBinary, err := exec.LookPath("herdr")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(herdrBinary, filepath.Join(binDir, "herdr")); err != nil {
		t.Fatal(err)
	}
	stable := filepath.Join(newFixtureRootAt(t, "/var/tmp", fixturePrefix("installed-")), "posse")
	copyFile(t, binary, stable)
	env := isolatedE2EEnv(t, root)
	env = setEnv(env, "POSSE_TEST_ROOT", root)
	env = setEnv(env, "PATH", binDir+":/usr/bin:/bin")
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(root, "posse")
	path := filepath.Join(home, "posse.db")
	live := os.Getenv("POSSE_E2E_CUTOVER_SOURCE")
	if live != "" {
		copyCutoverSource(t, live, path)
		isolateLiveCopy(t, path, filepath.Join(root, "roots"))
	} else {
		seedCutoverSource(t, path, filepath.Join(root, "roots"))
	}
	source := openCutoverDB(t, path)
	want := cutoverExpectation(t, source)
	source.Close()

	oldBinary := os.Getenv("POSSE_E2E_CUTOVER_OLD_BINARY")
	before := ""
	if oldBinary != "" {
		before = statusTaskRows(runPosse(t, oldBinary, root, env, "status", "--all"))
		t.Logf("old posse status --all, open Tasks:\n%s", before)
	}

	preview := runPosse(t, binary, root, env, "update", "--integrations", "--check", "--human", "--binary", stable)
	if !strings.Contains(preview, fmt.Sprintf("Posse database: will be converted from schema version %d", store.CutoverSourceVersion)) {
		t.Fatalf("setup preview does not announce the cutover:\n%s", preview)
	}
	applied := runPosse(t, binary, root, env, "update", "--integrations", "--human", "--binary", stable)
	t.Logf("posse update --integrations --human:\n%s", applied)
	for _, line := range []string{"✓  Posse database: converted to the baseline schema", "archived ", "imported projects "} {
		if !strings.Contains(applied, line) {
			t.Fatalf("cutover output lacks %q:\n%s", line, applied)
		}
	}
	if live == "" {
		if daemon.Running(home) == 0 {
			t.Fatal("the cutover did not start the daemon of a home with an up Project")
		}
	} else if daemon.Running(home) != 0 {
		t.Fatal("the daemon started on a live copy whose Projects are all down")
	}
	if err := daemon.Stop(context.Background(), home); err != nil {
		t.Fatal(err)
	}

	converted := openCutoverDB(t, path)
	tables := queryStrings(t, converted, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	t.Logf("tables of the converted posse.db: %s", strings.Join(tables, ", "))
	if !slices.Equal(tables, []string{"actions", "decisions", "deliveries", "events", "goose_db_version", "inbox", "members", "messages", "projects", "task_members", "tasks"}) {
		t.Fatalf("converted posse.db tables = %v", tables)
	}
	got := cutoverExpectation(t, converted)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("imported state differs from the source:\n got %+v\nwant %+v", got, want)
	}
	if count := queryInt(t, converted, `SELECT COUNT(*) FROM inbox WHERE summary='old notice'`); count != 0 {
		t.Fatal("the cutover imported a Notice that no Decision came from")
	}
	converted.Close()
	after := statusTaskRows(runPosse(t, binary, root, env, "status", "--all"))
	t.Logf("new posse status --all, open Tasks:\n%s", after)
	if before != "" && before != after {
		t.Fatalf("open Tasks in posse status differ:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if again := runPosse(t, binary, root, env, "update", "--integrations", "--check", "--human", "--binary", stable); strings.Contains(again, "Posse database") {
		t.Fatalf("a converted home still plans a cutover:\n%s", again)
	}
	if err := daemon.Stop(context.Background(), home); err != nil {
		t.Fatal(err)
	}

	archives, err := filepath.Glob(filepath.Join(home, "archive", "posse-*.db"))
	if err != nil || len(archives) != 1 {
		t.Fatalf("archives = %v, %v", archives, err)
	}
	if info, err := os.Stat(archives[0]); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("archive mode = %v, %v", info.Mode(), err)
	}

	// Section 9 rollback, with the fixture's installed binary in place of
	// ~/.local/bin/posse and the daemon already stopped.
	installed, previous := filepath.Join(binDir, "posse-installed"), filepath.Join(binDir, "posse.prev")
	copyFile(t, binary, installed)
	if oldBinary != "" {
		copyFile(t, oldBinary, previous)
	} else if err := os.WriteFile(previous, []byte("#!/bin/sh\necho previous posse\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rollback := exec.Command("/bin/sh", "-ec", `cp "$PREV" "$BIN"
rm -f "$HOME_DIR/posse.db" "$HOME_DIR/posse.db-wal" "$HOME_DIR/posse.db-shm"
cp "$ARCHIVE" "$HOME_DIR/posse.db" && chmod 600 "$HOME_DIR/posse.db"`)
	rollback.Env = append(os.Environ(), "PREV="+previous, "BIN="+installed, "HOME_DIR="+home, "ARCHIVE="+archives[0])
	if output, err := rollback.CombinedOutput(); err != nil {
		t.Fatalf("rollback: %v\n%s", err, output)
	}
	if !sameFileBytes(t, installed, previous) {
		t.Fatal("rollback did not restore the previous binary")
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("restored posse.db mode = %v, %v", info.Mode(), err)
	}
	restored := openCutoverDB(t, path)
	if version := queryInt(t, restored, `SELECT MAX(version_id) FROM goose_db_version`); int64(version) != store.CutoverSourceVersion {
		t.Fatalf("restored schema version = %d", version)
	}
	if fmt.Sprint(cutoverExpectation(t, restored)) != fmt.Sprint(want) {
		t.Fatal("restored posse.db differs from the source")
	}
	restored.Close()
	if oldBinary != "" {
		if rolledBack := statusTaskRows(runPosse(t, installed, root, env, "status", "--all")); rolledBack != before {
			t.Fatalf("open Tasks after rollback differ:\nbefore:\n%s\nafter rollback:\n%s", before, rolledBack)
		}
	}
}

// cutoverState is what the cutover must carry over, read with SQL that works
// on both schemas.
type cutoverState struct {
	projects, members int
	nextSeq           []string
	openTasks         []string
	taskMembers       []string
	signals           []string
	launches          []string
	turns             []string
	skills            int
	messages          []string
	decisions         []string
	deliveries        []string
	notices           []string
}

func cutoverExpectation(t *testing.T, db *sql.DB) cutoverState {
	t.Helper()
	tableFor := func(oldName, newName string) string {
		if queryInt(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, newName) == 1 {
			return newName
		}
		return oldName
	}
	members, taskMembers, deliveries, inbox := tableFor("project_repos", "members"), tableFor("task_repos", "task_members"), tableFor("pr_observations", "deliveries"), tableFor("notices", "inbox")
	nextSeq := `(SELECT COALESCE(MAX(seq),0)+1 FROM tasks WHERE project_id=p.id)`
	note := `COALESCE(json_extract(e.data_json,'$.note'), e.name, '')`
	memberCount := queryInt(t, db, `SELECT COUNT(*) FROM `+members) + queryInt(t, db, `SELECT COUNT(*) FROM projects p WHERE p.kind='repo' AND NOT EXISTS(SELECT 1 FROM `+members+` r WHERE r.project_id=p.id AND r.path='.')`)
	if members == "members" {
		nextSeq, note = "p.next_seq", `COALESCE(json_extract(e.data_json,'$.note'), '')`
	}
	open := `SELECT id FROM tasks WHERE state<>'closed'`
	taskMemberRows := `SELECT task_id||':'||repo||':'||worktree_path FROM ` + taskMembers + ` WHERE task_id IN (` + open + `)
UNION ALL SELECT t.id||':'||p.name||':'||t.worktree_path FROM tasks t JOIN projects p ON p.id=t.project_id WHERE p.kind='repo' AND t.state<>'closed' AND NOT EXISTS(SELECT 1 FROM ` + taskMembers + ` r WHERE r.task_id=t.id AND r.repo=p.name)`
	return cutoverState{
		projects:    queryInt(t, db, `SELECT COUNT(*) FROM projects`),
		members:     memberCount,
		nextSeq:     queryStrings(t, db, `SELECT p.name||'='||`+nextSeq+` FROM projects p ORDER BY p.name`),
		openTasks:   queryStrings(t, db, `SELECT p.name||'/t'||t.seq||':'||t.type||':'||t.title FROM tasks t JOIN projects p ON p.id=t.project_id WHERE t.state<>'closed' ORDER BY p.name, t.seq`),
		taskMembers: queryStrings(t, db, taskMemberRows+` ORDER BY 1`),
		signals: queryStrings(t, db, `SELECT e.task_id||':'||e.kind||':'||`+note+`||':'||json_remove(e.data_json,'$.note') FROM events e
			WHERE e.task_id IN (`+open+`) AND e.id IN (SELECT MAX(id) FROM events WHERE kind IN ('done','ask','fail') GROUP BY task_id, kind) ORDER BY e.id`),
		launches: queryStrings(t, db, `SELECT task_id||':'||command||':'||state FROM actions WHERE task_id IN (`+open+`)
			AND id IN (SELECT MAX(id) FROM actions WHERE kind IN ('launch','relaunch') AND state<>'failed' GROUP BY task_id) ORDER BY id`),
		turns: queryStrings(t, db, `SELECT task_id||':'||kind||':'||received_at FROM events WHERE task_id IN (`+open+`)
			AND id IN (SELECT MAX(id) FROM events WHERE kind IN ('turn_start','turn_end') GROUP BY task_id) ORDER BY id`),
		skills:     queryInt(t, db, `SELECT COUNT(*) FROM events WHERE kind='skill' AND task_id IN (`+open+`)`),
		messages:   queryStrings(t, db, `SELECT task_id||':'||status||':'||COALESCE(delivered_at,0) FROM messages WHERE task_id IN (`+open+`) AND status NOT IN ('withdrawn','undeliverable','abandoned_at_teardown') ORDER BY id`),
		decisions:  queryStrings(t, db, `SELECT task_id||':'||kind||':'||origin FROM decisions WHERE task_id IN (`+open+`) AND answered_at=0 AND obsolete_at=0 ORDER BY id`),
		deliveries: queryStrings(t, db, `SELECT d.task_id||':'||CASE WHEN p.kind='repo' THEN p.name ELSE d.repo END||':'||d.pr_url||':'||d.state FROM `+deliveries+` d JOIN tasks t ON t.id=d.task_id JOIN projects p ON p.id=t.project_id WHERE d.task_id IN (`+open+`) ORDER BY d.id`),
		notices:    queryStrings(t, db, `SELECT id||':'||kind||':'||data_json FROM `+inbox+` WHERE 'notice:'||id IN (SELECT origin FROM decisions WHERE task_id IN (`+open+`) AND answered_at=0 AND obsolete_at=0) ORDER BY id`),
	}
}

func statusTaskRows(output string) string {
	var rows []string
	for _, line := range strings.Split(output, "\n") {
		if regexp.MustCompile(`^\s+[a-z0-9-]+/t[0-9]+,`).MatchString(line) {
			rows = append(rows, strings.TrimSpace(line))
		}
	}
	return strings.Join(rows, "\n")
}

func openCutoverDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path}).String()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

func queryInt(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var value int
	if err := db.QueryRow(query, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}

func queryStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	values := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatal(err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return values
}

func copyFile(t *testing.T, from, to string) {
	t.Helper()
	data, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

func sameFileBytes(t *testing.T, a, b string) bool {
	t.Helper()
	left, err := os.ReadFile(a)
	if err != nil {
		t.Fatal(err)
	}
	right, err := os.ReadFile(b)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Equal(left, right)
}

// copyCutoverSource copies a posse.db with VACUUM INTO, opening the source
// read-only.
func copyCutoverSource(t *testing.T, source, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: source}).String()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`VACUUM INTO ?`, path); err != nil {
		t.Fatal(err)
	}
}

// isolateLiveCopy keeps commands run on a live copy away from the machine's
// real Projects: every Project is down, so setup starts no daemon, and roots
// and worktrees point into empty fixture directories. Pane ids get a prefix,
// so posse does not take the test, running in a Worker pane, for that Worker.
func isolateLiveCopy(t *testing.T, path, roots string) {
	t.Helper()
	db := openCutoverDB(t, path)
	defer db.Close()
	for _, statement := range []string{
		`UPDATE projects SET down_at=1 WHERE down_at=0`,
		`UPDATE projects SET root=?1||'/'||name`,
		`UPDATE tasks SET worktree_path=?1||'/tasks/t'||id WHERE worktree_path<>''`,
		`UPDATE task_repos SET worktree_path=?1||'/tasks/t'||task_id||'/'||repo`,
		`UPDATE tasks SET pane_id='copy-'||pane_id WHERE pane_id<>''`,
	} {
		if _, err := db.Exec(statement, roots); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	for _, dir := range queryStrings(t, db, `SELECT root FROM projects UNION SELECT worktree_path FROM tasks WHERE worktree_path<>'' AND state<>'closed' UNION SELECT r.worktree_path FROM task_repos r JOIN tasks t ON t.id=r.task_id WHERE t.state<>'closed'`) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// seedCutoverSource writes a posse.db at the cutover source version with one
// row of each kind the importer moves or leaves in the archive.
func seedCutoverSource(t *testing.T, path, roots string) {
	t.Helper()
	db := openCutoverDB(t, path)
	defer db.Close()
	if _, err := db.Exec(cutoverSourceSchema); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"shop", "ws/api"} {
		if err := os.MkdirAll(filepath.Join(roots, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	shop, ws := filepath.Join(roots, "shop"), filepath.Join(roots, "ws")
	for _, statement := range []string{
		`INSERT INTO projects(id,name,root,default_branch,status,created_at,last_activity_at,kind,project_uuid,herdr_workspace_id) VALUES
		 (1,'shop','` + shop + `','main','active',1,1,'repo','u1','w1'),(2,'ws','` + ws + `','','parked',1,1,'workspace','u2','')`,
		`INSERT INTO project_runtime(project_id,lead_agent_kind,lead_agent_session) VALUES(1,'claude','lead-session')`,
		`INSERT INTO project_repos(id,project_id,name,path,default_branch,created_at,updated_at) VALUES(1,2,'api','api','main',1,1)`,
		`INSERT INTO tasks(id,project_id,seq,type,title,state,close_reason,landing_mode,created_at,updated_at,reviews_task_id,worktree_path) VALUES
		 (1,1,1,'change','merged change','closed','merged','pr',1,1,NULL,''),
		 (2,1,2,'change','open change','active','','pr',2,2,NULL,'` + shop + `-t2'),
		 (3,1,3,'review','review of t2','closed','reported','pr',3,3,2,''),
		 (4,2,1,'change','workspace change','active','','pr',4,4,NULL,'` + ws + `-t1')`,
		`INSERT INTO task_repos(id,task_id,repo,worktree_path,base_ref,landing_mode,updated_at) VALUES(1,4,'api','` + ws + `-t1/api','abc','pr',4)`,
		`INSERT INTO actions(id,project_id,task_id,command,state,step,updated_at,created_at,finished_at) VALUES
		 (1,1,2,'start','done','done:task.admission',10,10,10),(2,1,2,'teardown','failed','in_progress:report.attachments',11,11,11),
		 (3,2,4,'start','done','done:task.admission',12,12,12),(4,1,1,'start','done','done:task.admission',1,1,1)`,
		`INSERT INTO events(id,received_at,kind,source,name,project_id,task_id,data_json) VALUES
		 (1,20,'turn_start','claude','',1,2,'{}'),(2,21,'skill','claude','',1,2,'{"skill":"posse-deslop"}'),
		 (3,22,'done','task','declared from events.name',1,2,'{"heads":{"shop":"abc"},"pr_url":"https://example.test/pr/2"}'),
		 (4,23,'done','task','',1,3,'{"verdict":"approved","note":"review note"}'),(5,5,'done','task','old',1,1,'{}'),
		 (6,30,'ask','task','',2,4,'{"note":"which base?"}'),(7,31,'turn_end','claude','',2,4,'{}')`,
		`INSERT INTO signals(task_id,verb,note,data_json,at) VALUES(2,'done','declared from events.name','{}',22)`,
		`INSERT INTO messages(id,task_id,body,created_at,delivered_at,status) VALUES
		 (1,2,'delivered',18,19,'delivered'),(2,2,'withdrawn',26,NULL,'withdrawn'),(3,4,'queued',32,NULL,'queued')`,
		`INSERT INTO decisions(id,project_id,task_id,origin,question,options_json,created_at,kind) VALUES
		 (1,1,2,'notice:1','Merge open change?','["approve"]',27,'merge'),(2,2,4,'signal:6','which base?','[]',30,'question')`,
		`INSERT INTO decisions(id,project_id,task_id,origin,question,options_json,created_at,kind,obsolete_at) VALUES(3,1,2,'notice:0','stale','[]',20,'merge',21)`,
		`INSERT INTO pr_observations(id,project_id,task_id,pr_url,head_sha,state,observed_at,repo,checks,review,mergeable) VALUES(1,1,2,'https://example.test/pr/2','abc','OPEN',28,'','{"state":"SUCCESS"}','APPROVED','MERGEABLE')`,
		`UPDATE tasks SET gated_sha='abc',pr_url='https://example.test/pr/2' WHERE id=2`,
		`INSERT INTO notices(id,project_id,task_id,kind,summary,data_json,created_at,delivered_at,acked_at) VALUES
		 (1,1,2,'merge_ready','ready','{"head_sha":"abc","heads":["=abc"],"once_key":"=abc"}',29,29,29),(2,2,4,'worker_question','old notice','{}',30,NULL,NULL)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
}

func TestPreBaselineHomeAtAnotherVersionIsRefused(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	for _, statement := range []string{`DELETE FROM goose_db_version WHERE version_id > 0`, `INSERT INTO goose_db_version(version_id,is_applied) VALUES(54,1)`} {
		if _, err := f.db.Exec(statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	want := fmt.Sprintf("schema version 54, from before the baseline; this posse converts only version %d", store.CutoverSourceVersion)
	stable := filepath.Join(newFixtureRootAt(t, "/var/tmp", fixturePrefix("installed-")), "posse")
	copyFile(t, f.binary, stable)
	for _, args := range [][]string{{"status", "--all"}, {"update", "--integrations", "--check", "--binary", stable}} {
		command := exec.Command(f.binary, args...)
		command.Dir, command.Env = f.repo, f.leadEnv
		output, err := command.CombinedOutput()
		if err == nil || !strings.Contains(string(output), want) {
			t.Fatalf("posse %s on a version 54 home: err=%v output=%s; want %q", strings.Join(args, " "), err, output, want)
		}
	}
}
