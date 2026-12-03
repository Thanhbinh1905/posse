package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestConcurrentReclaimerScaleDoesNotStarveTaskIntent(t *testing.T) {
	fixture := newPRMergeFixture(t, "pr", store.StateWorking)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	otherRoot := filepath.Join(fixture.root, "other")
	initRepo(t, otherRoot)
	other, err := fixture.db.CreateProject(ctx, "other", otherRoot, "main")
	if err != nil {
		t.Fatal(err)
	}
	competitorRoot := filepath.Join(fixture.root, "competitor")
	initRepo(t, competitorRoot)
	competitorProject, err := fixture.db.CreateProject(ctx, "competitor", competitorRoot, "main")
	if err != nil {
		t.Fatal(err)
	}
	competitor, err := fixture.db.CreateTask(ctx, competitorProject.ID, store.Task{Seq: 1, Type: "change", Title: "Competing Task", Branch: "posse/compete", BaseRef: "main"})
	if err != nil {
		t.Fatal(err)
	}
	for _, project := range []store.Project{fixture.project, other} {
		active, err := fixture.db.CreateTask(ctx, project.ID, store.Task{Seq: 2000, Type: "change", Title: "Active Task", Branch: "posse/active", BaseRef: "main"})
		if err != nil {
			t.Fatal(err)
		}
		if err := fixture.db.Transition(ctx, active, store.StateSpawning, store.StateWorking, "cli", "active"); err != nil {
			t.Fatal(err)
		}
	}
	for _, population := range []struct {
		project store.Project
		count   int
	}{{fixture.project, 1388}, {other, 218}} {
		for seq := 1; seq <= population.count; seq++ {
			_, err := fixture.db.ExecContext(ctx, `INSERT INTO tasks(project_id,seq,type,title,state,landing_mode,created_at,updated_at) VALUES(?,?,'change','synthetic terminal history',?,?,?,?)`, population.project.ID, 3000+seq, string(store.StateTornDown), "pr", time.Now().UnixMilli(), time.Now().UnixMilli())
			if err != nil {
				t.Fatal(err)
			}
		}
	}
	fakeProc := filepath.Join(fixture.root, "synthetic-proc")
	if err := os.MkdirAll(fakeProc, 0o700); err != nil {
		t.Fatal(err)
	}
	for pid := 10000; pid < 10670; pid++ {
		processDir := filepath.Join(fakeProc, fmt.Sprint(pid))
		if err := os.MkdirAll(filepath.Join(processDir, "fd"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/", filepath.Join(processDir, "cwd")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(processDir, "maps"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	previousProcRoot := procRoot
	procRoot = fakeProc
	t.Cleanup(func() { procRoot = previousProcRoot })

	gate, err := acquireFileLock(ctx, fixture.db.Path+".mount-lock")
	if err != nil {
		t.Fatal(err)
	}
	services := []*Service{fixture.service, testService(fixture.home, herdr.NewFake())}
	projects := []store.Project{fixture.project, other}
	reclaimerStarted := time.Now()
	for i := range projects {
		services[i].startProjectReclaimer(ctx, fixture.db, projects[i], fixture.home)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, project := range projects {
		marker := filepath.Join(fixture.home, "projects", project.Name, "project-reclaimer.stamp")
		for {
			if _, err := os.Stat(marker); err == nil {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("Project %s Reclaimer did not claim its pass", project.Name)
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	type intentResult struct {
		err     error
		elapsed time.Duration
	}
	intentDone := make(chan intentResult, 1)
	go func() {
		started := time.Now()
		intent, err := fixture.service.startTaskIntent(ctx, fixture.db, competitorProject.ID, competitor, "publish")
		if err == nil {
			err = fixture.db.FinishIntent(ctx, intent.ID, os.Getpid())
		}
		intentDone <- intentResult{err: err, elapsed: time.Since(started)}
	}()
	var intentWait time.Duration
	select {
	case result := <-intentDone:
		intentWait = result.elapsed
		if result.err != nil {
			t.Fatalf("competing Task intent: %v", result.err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("competing Task intent remained starved beyond the real mount-lock budget")
	}
	observedReclaimerLock := false
	observeUntil := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(observeUntil) {
		probe, err := acquireFileLockWithin(ctx, fixture.db.Path+".mount-lock", 0)
		if err != nil {
			observedReclaimerLock = true
			break
		}
		_ = probe.Close()
		time.Sleep(time.Millisecond)
	}
	for i, service := range services {
		if !service.waitForWatchMaintenance(3 * time.Minute) {
			t.Fatalf("Project %s Reclaimer did not finish", projects[i].Name)
		}
		if state := service.reclaimerStateFor(projects[i].ID); state.failures != 0 {
			t.Fatalf("Project %s Reclaimer failed %d times", projects[i].Name, state.failures)
		}
	}
	if observedReclaimerLock {
		t.Fatal("Reclaimer acquired the mount lock for cleaned terminal history")
	}
	t.Logf("two concurrent Project Reclaimers screened 1,606 cleaned terminal Tasks in %s; competing Task intent completed in %s with the real 3s lock budget; mount-lock acquisitions observed during the 500ms, 1ms-interval probe: 0", time.Since(reclaimerStarted), intentWait)
}
