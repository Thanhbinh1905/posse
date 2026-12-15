package store

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestCompletedWorkerObservationIsDurableAtomicAndConcurrent(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "posse.db")
	db, err := OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, Task{Seq: 2, Type: "change", Title: "t2", MergeMode: "local", AutonomyReview: "ask", AutonomyMerge: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, StateSpawning, StateWorking, "cli", "start"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, StateWorking, StateDone, "worker", "done"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetTaskGatedSHA(ctx, id, "head"); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"gated", "merging", "merged", "unchanged"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO task_repos(task_id,repo,worktree_path,base_ref,landing_mode,state,gated_sha,updated_at) VALUES(?,?,'/sandbox','base','local',?,'head',0)`, id, state, state); err != nil {
			t.Fatal(err)
		}
	}
	task, err := db.Task(ctx, project.ID, "t2")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if notice, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p2", "generation", "working", RepositoryFingerprints{}, now); err != nil || notice {
		t.Fatalf("first observation: %#v %v", notice, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	// Another CLI process must reuse the persisted first observation.
	db, err = OpenAt(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p2", "generation", "idle", RepositoryFingerprints{}, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p2", "generation", "working", RepositoryFingerprints{}, now.Add(3*time.Second))
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil && !errors.Is(err, ErrStateRace) {
			t.Fatal(err)
		}
	}
	repos, err := db.TaskRepos(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range repos {
		if repo.Repo == "merged" {
			if repo.State != TaskRepoMerged || repo.GatedSHA != "head" {
				t.Fatalf("merged Member changed: %#v", repo)
			}
		} else if repo.GatedSHA != "" || ((repo.Repo == "gated" || repo.Repo == "merging" || repo.Repo == "unchanged") && repo.State != TaskRepoOpen) {
			t.Fatalf("stale Member gate survived: %#v", repo)
		}
	}
}

func TestCompletedWorkerUnchangedNewTurnKeepsDone(t *testing.T) {
	ctx := context.Background()
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "t1", MergeMode: "local", AutonomyReview: "ask", AutonomyMerge: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		from, to State
		source   string
	}{{StateSpawning, StateWorking, "cli"}, {StateWorking, StateDone, "worker"}} {
		if err := db.Transition(ctx, id, step.from, step.to, step.source, "step"); err != nil {
			t.Fatal(err)
		}
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := "head-1"
	read := func() (string, error) { return fingerprint, nil }
	now := time.Now()
	observe := func(status string) bool {
		t.Helper()
		now = now.Add(time.Second)
		notice, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p1", "generation", status, RepositoryFingerprints{TurnEnd: read, Current: read}, now)
		if err != nil {
			t.Fatal(err)
		}
		return notice
	}
	observe("working")
	observe("idle")
	if observe("working") {
		t.Fatal("unchanged new turn reopened the Task")
	}
	observe("idle")
	if current, _ := db.Task(ctx, project.ID, "t1"); current.State != StateDone {
		t.Fatalf("state = %s; want done", current.State)
	}
	fingerprint = "head-2"
	if !observe("working") {
		t.Fatal("changed new turn did not reopen the Task")
	}
	if queued, err := db.OldestQueuedMessage(ctx, id); err != nil || queued.Body == "" {
		t.Fatalf("no signal-again instruction queued: %#v %v", queued, err)
	}
}

func TestCompletedWorkerUnreadableTurnEndBaselineReopensOnNewTurn(t *testing.T) {
	ctx := context.Background()
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "t1", MergeMode: "local", AutonomyReview: "ask", AutonomyMerge: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, StateSpawning, StateWorking, "cli", "start"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, StateWorking, StateDone, "worker", "done"); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	unreadable := func() (string, error) { return "", errors.New("git unavailable") }
	readable := func() (string, error) { return "head-1", nil }
	now := time.Now()
	for _, step := range []struct {
		status string
		read   func() (string, error)
	}{{"working", readable}, {"idle", unreadable}} {
		now = now.Add(time.Second)
		if _, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p1", "generation", step.status, RepositoryFingerprints{TurnEnd: step.read, Current: step.read}, now); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(time.Second)
	notice, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p1", "generation", "working", RepositoryFingerprints{Current: readable}, now)
	if err != nil || !notice {
		t.Fatalf("new turn after an unreadable turn end did not reopen: %#v %v", notice, err)
	}
}

// Reproduce #509: a new turn's only working observation can precede its
// commit, so the turn's end must compare the repository again.
func TestCompletedWorkerTurnChangeAfterWorkingObservationReopensAtTurnEnd(t *testing.T) {
	for _, test := range []struct {
		name string
		// staleTurnEnd reports the pre-snapshot read taken before the commit.
		staleTurnEnd bool
	}{{"turn end read after commit", false}, {"turn end read before commit", true}} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			project, err := db.CreateProject(ctx, "shop", "/repo", "main")
			if err != nil {
				t.Fatal(err)
			}
			id, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "t1", MergeMode: "local", AutonomyReview: "ask", AutonomyMerge: "ask"})
			if err != nil {
				t.Fatal(err)
			}
			if err := db.Transition(ctx, id, StateSpawning, StateWorking, "cli", "start"); err != nil {
				t.Fatal(err)
			}
			if err := db.Transition(ctx, id, StateWorking, StateDone, "worker", "done"); err != nil {
				t.Fatal(err)
			}
			task, err := db.Task(ctx, project.ID, "t1")
			if err != nil {
				t.Fatal(err)
			}
			head := "head-1"
			read := func() (string, error) { return head, nil }
			stale := func() (string, error) { return "head-1", nil }
			now := time.Now()
			observe := func(status string, fingerprints RepositoryFingerprints) bool {
				t.Helper()
				now = now.Add(time.Second)
				notice, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p1", "generation", status, fingerprints, now)
				if err != nil {
					t.Fatal(err)
				}
				return notice
			}
			same := RepositoryFingerprints{TurnEnd: read, Current: read}
			observe("working", same)
			observe("idle", same)
			if observe("working", same) {
				t.Fatal("new turn reopened the Task before it changed the repository")
			}
			head = "head-2"
			turnEnd := same
			if test.staleTurnEnd {
				turnEnd.TurnEnd = stale
			}
			if !observe("idle", turnEnd) {
				t.Fatal("turn that committed after its working observation did not reopen")
			}
			if current, _ := db.Task(ctx, project.ID, "t1"); current.State != StateWorking {
				t.Fatalf("state = %s; want working", current.State)
			}
			if queued, err := db.OldestQueuedMessage(ctx, id); err != nil || queued.Body == "" {
				t.Fatalf("no signal-again instruction queued: %#v %v", queued, err)
			}
		})
	}
}

func TestCompletedWorkerUnchangedResumedTurnEndKeepsDone(t *testing.T) {
	ctx := context.Background()
	db, err := OpenAt(filepath.Join(t.TempDir(), "posse.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(ctx, "shop", "/repo", "main")
	if err != nil {
		t.Fatal(err)
	}
	id, err := db.CreateTask(ctx, project.ID, Task{Seq: 1, Type: "change", Title: "t1", MergeMode: "local", AutonomyReview: "ask", AutonomyMerge: "ask"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, StateSpawning, StateWorking, "cli", "start"); err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(ctx, id, StateWorking, StateDone, "worker", "done"); err != nil {
		t.Fatal(err)
	}
	task, err := db.Task(ctx, project.ID, "t1")
	if err != nil {
		t.Fatal(err)
	}
	read := func() (string, error) { return "head-1", nil }
	same := RepositoryFingerprints{TurnEnd: read, Current: read}
	now := time.Now()
	for _, status := range []string{"working", "idle", "working", "idle", "idle"} {
		now = now.Add(time.Second)
		if notice, err := db.ObserveCompletedWorkerState(ctx, task, "w1:p1", "generation", status, same, now); err != nil || notice {
			t.Fatalf("%s observation = %#v, %v; want no reopen", status, notice, err)
		}
	}
	var turnEnded, resumed int
	if err := db.QueryRowContext(ctx, `SELECT turn_ended,resumed FROM completed_rider_busy WHERE task_id=?`, id).Scan(&turnEnded, &resumed); err != nil || turnEnded != 1 || resumed != 0 {
		t.Fatalf("turn boundary = ended %d resumed %d, %v; want ended 1 resumed 0", turnEnded, resumed, err)
	}
	if current, _ := db.Task(ctx, project.ID, "t1"); current.State != StateDone {
		t.Fatalf("state = %s; want done", current.State)
	}
}
