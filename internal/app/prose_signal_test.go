package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestSignalAcceptsProseFromFileAndStdin(t *testing.T) {
	for _, input := range []string{"file", "stdin"} {
		t.Run(input, func(t *testing.T) {
			fixture := newWorkerFixture(t)
			db, err := store.Open(fixture.home)
			if err != nil {
				t.Fatal(err)
			}
			task, err := db.Task(context.Background(), fixture.project.ID, "t1")
			if err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			t.Setenv(workerHomeEnv, fixture.home)
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", task.PaneID)
			t.Chdir(fixture.sandbox)
			service := testService(fixture.home, herdr.NewFake())
			want := "Markdown `code` and $value"
			path := filepath.Join(t.TempDir(), "note.md")
			if err := os.WriteFile(path, []byte(want), 0o600); err != nil {
				t.Fatal(err)
			}
			args := []string{"signal", "working", "--note-file", path}
			if input == "stdin" {
				args[3] = "-"
				old := os.Stdin
				r, w, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := w.WriteString(want); err != nil {
					t.Fatal(err)
				}
				w.Close()
				os.Stdin = r
				t.Cleanup(func() { os.Stdin = old; r.Close() })
			}
			if code, output := runCLI(t, service, args...); code != 0 || !strings.Contains(output, "signal: working") {
				t.Fatalf("signal failed: code=%d output=%s", code, output)
			}
			db, err = store.Open(fixture.home)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			signals, err := db.TaskSignals(context.Background(), task.ID, 1)
			if err != nil || len(signals) == 0 || signals[0].Note != want {
				t.Fatalf("Signal note = %#v, %v; want %q", signals, err, want)
			}
		})
	}
}
