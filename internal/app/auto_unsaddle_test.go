package app

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestSeenTaskDoneAutoTeardownsReportedTaskOnlyForFinishedPolicy(t *testing.T) {
	for _, policy := range []string{"finished", "merged", "never"} {
		t.Run(policy, func(t *testing.T) {
			ctx := context.Background()
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			initRepo(t, repo)
			home := filepath.Join(root, "posse")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[defaults]\nauto_teardown = \""+policy+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			db, err := store.Open(home)
			if err != nil {
				t.Fatal(err)
			}
			project, err := db.CreateProject(ctx, "shop", repo, "main")
			if err != nil {
				t.Fatal(err)
			}
			taskID, err := db.CreateTask(ctx, project.ID, store.Task{Seq: 1, Type: "research", Title: "Report", MergeMode: "local"})
			if err != nil {
				t.Fatal(err)
			}
			for _, transition := range []struct {
				from, to store.State
				source   string
			}{{store.StateSpawning, store.StateWorking, "cli"}, {store.StateWorking, store.StateDone, "worker"}, {store.StateDone, store.StateReported, "cli"}} {
				if err := db.Transition(ctx, taskID, transition.from, transition.to, transition.source, "state fixture"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, TaskID: taskID, Kind: "task_done", Summary: "Report finished"}); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ClaimInbox(ctx, project.ID, "lead", true); err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(home, project.Name)
			if err != nil {
				t.Fatal(err)
			}
			if err := testService(home, herdr.NewFake()).autoTeardownMergedTasks(ctx, db, project, cfg); err != nil {
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			observer, err := store.Open(home)
			if err != nil {
				t.Fatal(err)
			}
			defer observer.Close()
			task, err := observer.Task(ctx, project.ID, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if policy == "finished" {
				if task.State != store.StateTornDown {
					t.Fatalf("finished policy did not auto-teardown the reported Task: state=%s", task.State)
				}
			} else if task.State != store.StateReported {
				t.Fatalf("%s policy auto-torn down a reported Task: state=%s", policy, task.State)
			}
		})
	}
}

func stringID(id int64) string { return strconv.FormatInt(id, 10) }
