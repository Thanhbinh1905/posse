package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/daemon"
	"github.com/thanhbinh1905/posse/internal/store"
)

type cutoverResult struct {
	Archive  string           `json:"archive"`
	Archived map[string]int64 `json:"archived"`
	Imported map[string]int64 `json:"imported"`
}

func databasePlanRow(ctx context.Context, home string) (map[string]any, bool) {
	path := filepath.Join(home, "posse.db")
	if _, err := os.Stat(path); err != nil {
		return nil, false
	}
	version, err := store.SchemaVersionAt(ctx, path)
	if err != nil || !store.PreBaseline(version) {
		return nil, false
	}
	return map[string]any{"step": "database", "target": path, "action": "convert", "version": version}, true
}

// cutover replaces a posse.db at store.CutoverSourceVersion with a baseline
// database holding its open state, keeping the old file as a read-only
// archive.
func (s *Service) cutover(ctx context.Context, home string) (*cutoverResult, error) {
	path := filepath.Join(home, "posse.db")
	if err := daemon.Stop(ctx, home); err != nil {
		return nil, cli.Fail("migration_failed", "could not stop the Posse daemon: "+err.Error(), "Retry `posse update --integrations`").WithRetry(true)
	}
	lock, err := store.AwaitMigrationLock(ctx, path)
	if err != nil {
		return nil, schemaFailure(err)
	}
	defer lock.Close()
	if holders := databaseHolders(path); len(holders) > 0 {
		return nil, cli.Fail("migration_failed", "processes still hold posse.db open: PIDs "+strings.Join(holders, ", "),
			"Stop those processes (Lead and Worker sessions, `posse inbox --wait`), then retry `posse update --integrations`")
	}
	archive := filepath.Join(home, "archive", "posse-"+time.Now().UTC().Format("20060102-150405")+".db")
	if err := os.MkdirAll(filepath.Dir(archive), 0o700); err != nil {
		return nil, err
	}
	if err := store.ArchiveDatabase(ctx, path, archive); err != nil {
		return nil, err
	}
	archived, err := store.TableCounts(ctx, archive)
	if err != nil {
		return nil, err
	}
	next := path + ".next"
	for _, stale := range []string{next, next + "-wal", next + "-shm", store.MigrationLockPath(next)} {
		if err := os.Remove(stale); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	imported, err := store.ImportArchive(ctx, archive, next)
	if err != nil {
		return nil, cli.Fail("migration_failed", "import from "+archive+" failed: "+err.Error(), "posse.db is unchanged; report this failure")
	}
	if err := os.Remove(store.MigrationLockPath(next)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, old := range []string{path, path + "-wal", path + "-shm"} {
		if err := os.Remove(old); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	if err := os.Rename(next, path); err != nil {
		return nil, fmt.Errorf("install the converted database: %w; restore it from %s", err, archive)
	}
	return &cutoverResult{Archive: archive, Archived: archived, Imported: imported}, nil
}

// databaseHolders lists other processes of this user that hold the database
// or its WAL files open.
func databaseHolders(path string) []string {
	targets := map[string]bool{path: true, path + "-wal": true, path + "-shm": true}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		targets[resolved], targets[resolved+"-wal"], targets[resolved+"-shm"] = true, true, true
	}
	self := os.Getpid()
	holders := map[int]bool{}
	if runtime.GOOS == "linux" {
		fds, _ := filepath.Glob("/proc/[0-9]*/fd/*")
		for _, fd := range fds {
			link, err := os.Readlink(fd)
			if err != nil || !targets[link] {
				continue
			}
			if pid, err := strconv.Atoi(strings.Split(fd, "/")[2]); err == nil && pid != self {
				holders[pid] = true
			}
		}
	} else if output, err := exec.Command("lsof", "-t", "--", path, path+"-wal", path+"-shm").Output(); err == nil {
		for _, field := range strings.Fields(string(output)) {
			if pid, err := strconv.Atoi(field); err == nil && pid != self {
				holders[pid] = true
			}
		}
	}
	var names []string
	for _, pid := range slices.Sorted(maps.Keys(holders)) {
		names = append(names, strconv.Itoa(pid))
	}
	return names
}

// schemaFailure turns store migration and contention errors into structured CLI errors.
func schemaFailure(err error) error {
	if store.IsBusy(err) {
		return cli.Fail("store_busy", "the store was busy while opening or migrating the database", "Retry the command").WithRetry(true)
	}
	if legacy, ok := errors.AsType[*store.LegacySchemaError](err); ok {
		if legacy.Version == store.CutoverSourceVersion {
			return cli.Fail("migration_failed", legacy.Error(), "Run `posse update --integrations` to convert it")
		}
		return cli.Fail("migration_failed", fmt.Sprintf("%s; this posse converts only version %d", legacy.Error(), store.CutoverSourceVersion),
			fmt.Sprintf("Install the release that brings posse.db to version %d, run any posse command with it, then install this release again", store.CutoverSourceVersion))
	}
	return err
}
