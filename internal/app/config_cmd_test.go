package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestConfigRollbackPreservesOriginalMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	original := []byte("[defaults]\nmax_workers = 4\n")
	if err := os.WriteFile(path, original, 0o640); err != nil {
		t.Fatal(err)
	}
	snapshot, mode, exists, err := configSnapshot(path)
	if err != nil || !exists || mode.Perm() != 0o640 {
		t.Fatalf("config snapshot = exists %v mode %o err %v", exists, mode.Perm(), err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := restoreConfigFile(path, snapshot, exists, mode); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != string(original) {
		t.Fatalf("restored bytes = %q, err %v", data, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("restored mode = %o, err %v", info.Mode().Perm(), err)
	}
}

func TestConfigSetRepairsNoMistakesLegacyDelivery(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(home, "config.toml")
	original := "[defaults]\nmerge_mode = 'local'\nreview = 'no-mistakes'\n"
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)
	code, output := runCLI(t, service, "config", "set", "defaults.delivery", "pr")
	if code != 0 {
		t.Fatalf("config set repair: code=%d output=%s", code, output)
	}
	cfg, err := config.Load(home, "")
	if err != nil || cfg.Defaults.Delivery != "pr" {
		t.Fatalf("repaired config delivery=%q err=%v", cfg.Defaults.Delivery, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(data), "merge_mode") || strings.Contains(string(data), "review =") {
		t.Fatalf("config set retained legacy assignments: %q err=%v", data, err)
	}
}

func TestConfigSetRequiresGreenhouseInstallation(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	t.Setenv("HOME", filepath.Join(root, "missing-home"))
	t.Setenv("PATH", t.TempDir())
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)
	code, output := runCLI(t, service, "config", "set", "defaults.delivery", "greenhouse")
	if code == 0 || !strings.Contains(output, "greenhouse_unavailable") || !strings.Contains(output, "go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest") {
		t.Fatalf("config set without Greenhouse: code=%d output=%s", code, output)
	}
	if _, err := os.Stat(filepath.Join(home, "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("refused config set wrote the config file: %v", err)
	}
}

func TestConfigSetLegacyGreenhouseProviderSelectsGreenhouseDelivery(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	greenhouseBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(greenhouseBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(greenhouseBin, "greenhouse"), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)
	code, output := runCLI(t, service, "config", "set", "review_provider", "greenhouse")
	if code != 0 {
		t.Fatalf("legacy config set: code=%d output=%s", code, output)
	}
	cfg, err := config.Load(home, "")
	if err != nil || cfg.Defaults.Delivery != "greenhouse" {
		t.Fatalf("legacy review_provider selected delivery %q, err=%v", cfg.Defaults.Delivery, err)
	}
}

func TestConfigSetRequiresGreenhouseInstallationForLegacyDeliveryKeys(t *testing.T) {
	for _, tc := range []struct {
		key     string
		project bool
	}{
		{key: "defaults.merge_mode"},
		{key: "repositories.api.merge_mode", project: true},
	} {
		t.Run(tc.key, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			initRepo(t, repo)
			home := filepath.Join(root, "posse")
			if tc.project {
				db, err := store.Open(home)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.CreateProject(context.Background(), "shop", repo, "main"); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", filepath.Join(root, "missing-home"))
			t.Setenv("PATH", t.TempDir())
			service := testService(home, herdr.NewFake())
			t.Chdir(repo)
			args := []string{"config", "set", tc.key, "greenhouse"}
			if tc.project {
				args = append(args, "--project", "shop")
			}
			code, output := runCLI(t, service, args...)
			if code == 0 || !strings.Contains(output, "greenhouse_unavailable") {
				t.Fatalf("legacy config set without Greenhouse: code=%d output=%s", code, output)
			}
			projectName := ""
			if tc.project {
				projectName = "shop"
			}
			if _, err := os.Stat(config.ConfigPath(home, projectName)); !os.IsNotExist(err) {
				t.Fatalf("refused legacy config set wrote the config file: %v", err)
			}
		})
	}
}

func TestConfigSetWritesModelPrices(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte("[profiles.fast]\nkind = \"codex\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)
	prices := map[string]float64{
		"input_per_million":       1.25,
		"output_per_million":      2.5,
		"cache_read_per_million":  0.125,
		"cache_write_per_million": 0.75,
	}
	for name, price := range prices {
		code, output := runCLI(t, service, "config", "set", "profiles.fast.prices."+name, fmt.Sprint(price))
		if code != 0 {
			t.Fatalf("config set failed for %s: code=%d output=%s", name, code, output)
		}
	}
	cfg, err := config.Load(home, "")
	if err != nil {
		t.Fatalf("config after setting model prices is invalid: %v", err)
	}
	got := cfg.Profiles["fast"].Prices
	for name, want := range prices {
		var actual *float64
		switch name {
		case "input_per_million":
			actual = got.InputPerMillion
		case "output_per_million":
			actual = got.OutputPerMillion
		case "cache_read_per_million":
			actual = got.CacheReadPerMillion
		case "cache_write_per_million":
			actual = got.CacheWritePerMillion
		}
		if actual == nil || *actual != want {
			t.Errorf("%s = %v, want %v", name, actual, want)
		}
	}
}

func TestConfigSetRejectsUnknownProfileOnValidHome(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)
	if code, output := runCLI(t, service, "config", "show"); code != 0 {
		t.Fatalf("fresh config is invalid: code=%d output=%s", code, output)
	}

	code, output := runCLI(t, service, "config", "set", "dispatch", `[{ type = "change", use = "ghost" }]`)
	if code != 1 || !strings.Contains(output, "references unknown Profile ghost") {
		t.Fatalf("invalid Profile reference was accepted: code=%d output=%s", code, output)
	}
	if _, err := os.Stat(filepath.Join(home, "config.toml")); !os.IsNotExist(err) {
		t.Fatalf("rejected edit left config behind: %v", err)
	}
	if code, output := runCLI(t, service, "config", "show"); code != 0 {
		t.Fatalf("rejected edit made the valid home invalid: code=%d output=%s", code, output)
	}
}

func TestConfigUnsetRejectsNewSemanticErrorAlongsideExistingError(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	path := filepath.Join(home, "config.toml")
	original := []byte("[profiles.fast]\nkind = 'custom'\nmodel = 'model-1'\n[kinds.custom]\nmodel_args = ['--model', '{model}']\n[dispatch.default]\nuse = 'missing'\n")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)

	code, output := runCLI(t, service, "config", "unset", "kinds.custom.model_args")
	if code != 1 || !strings.Contains(output, "Worker kind has no model_args template") {
		t.Fatalf("unset introduced a new semantic error: code=%d output=%s", code, output)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("rejected unset changed the original config: %q err=%v", data, err)
	}
}

func TestConfigSetRejectsNewErrorAlongsideTwoExistingErrors(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	path := filepath.Join(home, "config.toml")
	original := []byte("[defaults]\nreview = 'on_risk'\n[pool]\nkeep_idle = -1\n")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)

	code, output := runCLI(t, service, "config", "set", "dispatch", `[{ type = "change", use = "ghost" }]`)
	if code != 1 || !strings.Contains(output, "references unknown Profile ghost") {
		t.Fatalf("edit introduced a third invalid setting: code=%d output=%s", code, output)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(data, original) {
		t.Fatalf("rejected edit changed the original invalid config: %q err=%v", data, err)
	}
}

func TestConfigEditsCanRepairMultipleInvalidSettings(t *testing.T) {
	for _, edits := range [][][]string{
		{{"config", "set", "defaults.review", "none"}, {"config", "set", "pool.keep_idle", "2"}},
		{{"config", "set", "pool.keep_idle", "2"}, {"config", "set", "defaults.review", "none"}},
	} {
		t.Run(edits[0][2], func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			initRepo(t, repo)
			home := filepath.Join(root, "posse")
			path := filepath.Join(home, "config.toml")
			if err := os.MkdirAll(home, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("[defaults]\nreview = 'on_risk'\n[pool]\nkeep_idle = -1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			service := testService(home, herdr.NewFake())
			t.Chdir(repo)
			for _, args := range edits {
				if code, output := runCLI(t, service, args...); code != 0 {
					t.Fatalf("could not repair %v while another setting was invalid: %d %s", args, code, output)
				}
			}
			if code, output := runCLI(t, service, "config", "show"); code != 0 {
				t.Fatalf("config remained invalid after both repairs: %d %s", code, output)
			}
		})
	}
}

func TestConfigProjectLegacyReviewMigratesAndCanBeChangedByCLI(t *testing.T) {
	for _, action := range []string{"set", "unset"} {
		t.Run(action, func(t *testing.T) {
			root := t.TempDir()
			repo := filepath.Join(root, "repo")
			initRepo(t, repo)
			home := filepath.Join(root, "posse")
			db, err := store.Open(home)
			if err != nil {
				t.Fatal(err)
			}
			project, err := db.CreateProject(context.Background(), "shop", repo, "main")
			if err != nil {
				db.Close()
				t.Fatal(err)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(home, "projects", project.Name, "config.toml")
			if err := os.WriteFile(path, []byte("review = 'on_risk'\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			service := testService(home, herdr.NewFake())
			t.Chdir(repo)
			if code, output := runCLI(t, service, "config", "show", "--project", "shop"); code != 0 || !strings.Contains(output, "delivery") {
				t.Fatalf("legacy Project policy did not migrate to delivery: code=%d output=%s", code, output)
			}
			args := []string{"config", action, "defaults.review", "--project", "shop"}
			if action == "set" {
				args = []string{"config", action, "defaults.review", "none", "--project", "shop"}
			}
			if code, output := runCLI(t, service, args...); code != 0 {
				t.Fatalf("Project shorthand was not repaired with %s: %d %s", action, code, output)
			}
			if _, err := config.Load(home, "shop"); err != nil {
				t.Fatalf("Project config remains invalid after %s: %v", action, err)
			}
		})
	}
}

func TestConfigUserOnlyBoundaryForPaneRoles(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	workerID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "research", Title: "Config", State: store.StateSpawning, MergeMode: "local", PaneID: "w1:p2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), workerID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Chdir(repo)

	t.Setenv("HERDR_PANE_ID", "w1:p2")
	for _, args := range [][]string{
		{"config", "set", "defaults.max_workers", "6", "--project", "shop"},
		{"config", "set", "defaults.gate", `["make check"]`, "--project", "shop"},
		{"config", "set", "review_loop.max_rounds", "2", "--project", "shop"},
	} {
		if code := cli.Run(args); code != 1 || !strings.Contains(output.String()+errorsOut.String(), "worker_forbidden") {
			t.Fatalf("Worker was allowed to change config with %v: code=%d out=%s err=%s", args, code, output, errorsOut)
		}
		output.Reset()
		errorsOut.Reset()
	}
	if code := cli.Run([]string{"config", "show", "--project", "shop"}); code != 0 {
		t.Fatalf("Worker could not read config: %s %s", output, errorsOut)
	}
	output.Reset()
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if code := cli.Run([]string{"config", "set", "defaults.max_workers", "6", "--project", "shop"}); code != 0 {
		t.Fatalf("Lead could not change a shared setting: %s %s", output, errorsOut)
	}
	output.Reset()
	if code := cli.Run([]string{"config", "set", "autonomy.merge", `"auto"`, "--project", "shop"}); code != 1 || !strings.Contains(output.String()+errorsOut.String(), "user_only") {
		t.Fatalf("Lead was allowed to change a User-only setting: code=%d out=%s err=%s", code, output, errorsOut)
	}
	output.Reset()
	errorsOut.Reset()
	if code := cli.Run([]string{"config", "set", "review_loop.max_rounds", "2", "--project", "shop"}); code != 1 || !strings.Contains(output.String()+errorsOut.String(), "user_only") {
		t.Fatalf("Lead was allowed to change a User-only validation setting: code=%d out=%s err=%s", code, output, errorsOut)
	}
	if _, err := os.Stat(filepath.Join(home, "projects", "shop", "config.toml")); err != nil {
		t.Fatal(err)
	}
}

func TestConfigUserOnlyApprovalIsRecordedForLeadOnly(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "research", Title: "Config", State: store.StateSpawning, MergeMode: "local", PaneID: "w1:p2"}); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Chdir(repo)
	run := func(wantCode int, wantError string, args ...string) {
		t.Helper()
		output.Reset()
		errorsOut.Reset()
		if code := cli.Run(args); code != wantCode || (wantError != "" && !strings.Contains(output.String()+errorsOut.String(), wantError)) {
			t.Fatalf("posse %v: code=%d stdout=%s stderr=%s; want code %d, error %q", args, code, output, errorsOut, wantCode, wantError)
		}
	}
	projectPath := filepath.Join(home, "projects", "shop", "config.toml")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	for _, args := range [][]string{
		{"config", "set", "autonomy.yolo", "true", "--project", "shop"},
		{"config", "set", "autonomy.yolo", "true", "--project", "shop", "--user-approved", "  "},
		{"config", "unset", "autonomy.yolo", "--project", "shop"},
		{"config", "unset", "autonomy.yolo", "--project", "shop", "--user-approved", "  "},
	} {
		run(1, "user_only", args...)
	}
	if _, err := os.Stat(projectPath); !os.IsNotExist(err) {
		t.Fatalf("refused Lead command wrote config: %v", err)
	}
	quote := "set yolo auto merge for this repo"
	run(0, "", "config", "set", "autonomy.yolo", "true", "--project", "shop", "--user-approved", quote)
	var projectID int64
	var key, action, value, recordedQuote string
	if err := db.QueryRowContext(context.Background(), `SELECT project_id,key,action,value,user_quote FROM config_approvals ORDER BY id DESC LIMIT 1`).Scan(&projectID, &key, &action, &value, &recordedQuote); err != nil {
		t.Fatal(err)
	}
	if projectID != project.ID || key != "autonomy.yolo" || action != "set" || value != "true" || recordedQuote != quote {
		t.Fatalf("recorded approval = %d %q %q %q %q", projectID, key, action, value, recordedQuote)
	}
	run(0, "", "config", "unset", "autonomy.yolo", "--project", "shop", "--user-approved", "  unset yolo  ")
	var unsetValue *string
	if err := db.QueryRowContext(context.Background(), `SELECT project_id,key,action,value,user_quote FROM config_approvals ORDER BY id DESC LIMIT 1`).Scan(&projectID, &key, &action, &unsetValue, &recordedQuote); err != nil {
		t.Fatal(err)
	}
	if projectID != project.ID || key != "autonomy.yolo" || action != "unset" || unsetValue != nil || recordedQuote != "  unset yolo  " {
		t.Fatalf("recorded unset approval = %d %q %q %v %q", projectID, key, action, unsetValue, recordedQuote)
	}
	var count int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM config_approvals`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("Lead approval count = %d, %v", count, err)
	}
	run(1, "config_invalid", "config", "set", "autonomy.yolo", "not-a-boolean", "--project", "shop", "--user-approved", quote)
	run(0, "", "config", "set", "defaults.review", `"quick"`, "--user-approved", quote)
	if err := db.QueryRowContext(context.Background(), `SELECT project_id,key,action,value,user_quote FROM config_approvals ORDER BY id DESC LIMIT 1`).Scan(&projectID, &key, &action, &value, &recordedQuote); err != nil {
		t.Fatal(err)
	}
	if projectID != project.ID || key != "defaults.review" || action != "set" || value != `"quick"` || recordedQuote != quote {
		t.Fatalf("global approval = %d %q %q %q %q", projectID, key, action, value, recordedQuote)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	run(1, "worker_forbidden", "config", "set", "autonomy.yolo", "true", "--project", "shop", "--user-approved", quote)
	run(1, "worker_forbidden", "config", "unset", "autonomy.yolo", "--project", "shop", "--user-approved", quote)
	run(1, "worker_forbidden", "config", "set", "defaults.max_workers", "6", "--project", "shop", "--user-approved", quote)
	t.Setenv("HERDR_PANE_ID", "")
	run(0, "", "config", "set", "autonomy.yolo", "true", "--project", "shop")
	run(0, "", "config", "unset", "autonomy.yolo", "--project", "shop")
	run(1, "config_invalid", "config", "unset", "defaults.gate")
	run(1, "config_invalid", "config", "set", "gate", `['make check']`)
	run(1, "config_invalid", "config", "unset", "gate")
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM config_approvals`).Scan(&count); err != nil || count != 3 {
		t.Fatalf("unexpected approval count = %d, %v", count, err)
	}
	before, err := os.ReadFile(projectPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `CREATE TRIGGER reject_config_approval BEFORE INSERT ON config_approvals BEGIN SELECT RAISE(ABORT, 'approval blocked'); END`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	run(1, "approval blocked", "config", "set", "autonomy.yolo", "true", "--project", "shop", "--user-approved", quote)
	after, err := os.ReadFile(projectPath)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("failed approval changed config: before=%q after=%q err=%v", before, after, err)
	}
}

func TestConfigSetRefusesNoMistakesWithItsReplacement(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateProject(context.Background(), "shop", repo, "main"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Chdir(repo)
	projectPath := config.ConfigPath(home, "shop")
	for key := range map[string]struct{}{"defaults.merge_mode": {}, "repositories.api.merge_mode": {}, "defaults.review": {}, "repositories.api.review": {}} {
		output.Reset()
		errorsOut.Reset()
		code := cli.Run([]string{"config", "set", key, "no-mistakes", "--project", "shop"})
		text := output.String() + errorsOut.String()
		target := strings.ReplaceAll(key, "merge_mode", "delivery")
		target = strings.ReplaceAll(target, "review", "delivery")
		if code != 1 || !strings.Contains(text, "config_migration_required") || !strings.Contains(text, target+": no-mistakes was removed; use pr") ||
			!strings.Contains(text, "posse config set "+target+" pr --project shop") {
			t.Fatalf("config set %s no-mistakes: code=%d output=%s", key, code, text)
		}
		if _, err := os.Stat(projectPath); !os.IsNotExist(err) {
			t.Fatalf("refused config set %s wrote %s: %v", key, projectPath, err)
		}
	}
}

func TestProjectAddRegistersWithoutStartingLead(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	service := testService(filepath.Join(root, "posse"), herdr.NewFake())
	output := &bytes.Buffer{}
	cli := service.CLI()
	cli.Out = output
	t.Chdir(repo)
	if code := cli.Run([]string{"project", "add", "--name", "registered"}); code != 0 {
		t.Fatalf("project add exit=%d output=%s", code, output)
	}
	db, err := store.Open(filepath.Join(root, "posse"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.ProjectByName(context.Background(), "registered")
	if err != nil || project.LeadPaneID != "" || project.HerdrWorkspaceID != "" {
		t.Fatalf("project add started or did not register a Lead: %#v, %v", project, err)
	}
}

func TestNextTaskSequenceIgnoresBranchNamesAndSkipsTaskDirectories(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	gitTest(t, repo, "branch", "posse/t1")
	gitTest(t, repo, "branch", "posse/t3")
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "projects", "shop", "tasks", "t1"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, sequence, err := createTaskWithSequence(context.Background(), db, project, home, store.Task{Type: "research", Title: "Sequence", ShortName: "sequence", MergeMode: "local"})
	if err != nil || sequence != 2 {
		t.Fatalf("next safe sequence = %d, %v; want 2", sequence, err)
	}
}

func TestReadAndSignalContinueWhenHerdrIsDown(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "research", Title: "Offline", MergeMode: "local", PaneID: "w1:p2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), taskID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	fake := herdr.NewFake()
	fake.Server.Running = false
	service := testService(home, fake)
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Chdir(repo)
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"list"}); code != 0 {
		t.Fatalf("read-only list failed while Herdr was down: code=%d out=%s err=%s", code, output, errorsOut)
	}
	output.Reset()
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	if code := cli.Run([]string{"signal", "needs-decision", "blocked offline"}); code != 0 {
		t.Fatalf("Worker Signal failed while Herdr was down: code=%d out=%s err=%s", code, output, errorsOut)
	}
	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	task, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil || task.State != store.StateNeedsDecision {
		t.Fatalf("offline Signal did not persist state: %#v, %v", task, err)
	}
	notices, err := db.UndeliveredNotices(context.Background(), project.ID)
	if err != nil || len(notices) != 1 {
		t.Fatalf("offline Signal did not queue its Notice: %#v, %v", notices, err)
	}
}

func TestContextPrintsOnlyForRecordedPane(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "posse")
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "research", Title: "Worker context", MergeMode: "local", PaneID: "w1:p2"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	adapter := herdr.NewFake()
	adapter.SnapshotValue.Panes = []herdr.Pane{{PaneID: "w1:p1", Agent: "claude", AgentStatus: "running"}}
	service := testService(home, adapter)
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Chdir(repo)
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if code := cli.Run([]string{"_context"}); code != 0 {
		t.Fatalf("context failed: %s", errorsOut)
	}
	if got, want := output.String(), "role: lead\nproject: shop\nnext: Run `posse lead` to read the Lead protocol and continue\n"; got != want {
		t.Fatalf("Lead context = %q, want %q", got, want)
	}
	output.Reset()
	t.Setenv("HERDR_PANE_ID", "w1:p2")
	if code := cli.Run([]string{"_context"}); code != 0 {
		t.Fatalf("Worker context failed: %s", errorsOut)
	}
	if got, want := output.String(), "role: worker\nproject: shop\ntask: t1\nstate: spawning\nnext: Run `posse brief` to read your launch Brief and continue\n"; got != want {
		t.Fatalf("Worker context = %q, want %q", got, want)
	}
	output.Reset()
	t.Setenv("HERDR_PANE_ID", "w9:p9")
	if code := cli.Run([]string{"_context"}); code != 0 || output.Len() != 0 {
		t.Fatalf("unrecorded pane received context: code=%d output=%s", code, output)
	}
}

func TestConfigSchemaRunsThroughCLIInToonAndRejectsJSON(t *testing.T) {
	service := testService(t.TempDir(), nil)
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	if code := cli.Run([]string{"config", "schema"}); code != 0 {
		t.Fatalf("config schema TOON exit=%d stdout=%q stderr=%q", code, output, errorsOut)
	}
	if strings.Contains(output.String(), "kinds.<kind>") {
		t.Fatalf("default schema exposed kind internals: %s", output)
	}
	output.Reset()
	if code := cli.Run([]string{"config", "schema", "--all"}); code != 0 || !strings.Contains(output.String(), "kinds.<kind>.notice_delivery") || !strings.Contains(output.String(), "claude: watch") || !strings.Contains(output.String(), "codex: codex-queue") {
		t.Fatalf("config schema --all exit=%d stdout=%q stderr=%q", code, output, errorsOut)
	}
	output.Reset()
	if code := cli.Run([]string{"config", "schema", "--json"}); code != 2 || !strings.Contains(output.String(), "TOON") {
		t.Fatalf("config schema JSON override exit=%d stdout=%q stderr=%q", code, output, errorsOut)
	}
	output.Reset()
	if code := cli.Run([]string{"config", "schema"}); code != 0 {
		t.Fatalf("config schema TOON exit=%d stdout=%q stderr=%q", code, output, errorsOut)
	}
	var decoded struct {
		Keys []struct {
			Key      string          `json:"key"`
			Default  json.RawMessage `json:"default"`
			UserOnly bool            `json:"user_only"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(decodeCLIJSON(t, output.String()), &decoded); err != nil {
		t.Fatalf("config schema TOON invalid: %v: %s", err, output)
	}
	for _, row := range decoded.Keys {
		if strings.HasPrefix(row.Key, "kinds.") || row.Key == "identity.worker.display_prefix" {
			t.Fatalf("default JSON schema exposed hidden or removed key %s", row.Key)
		}
	}
	output.Reset()
	if code := cli.Run([]string{"config", "schema", "--all", "--json"}); code != 2 || !strings.Contains(output.String(), "TOON") {
		t.Fatalf("config schema --all JSON override exit=%d stdout=%q stderr=%q", code, output, errorsOut)
	}
	output.Reset()
	if code := cli.Run([]string{"config", "schema", "--all"}); code != 0 {
		t.Fatalf("config schema --all TOON exit=%d stdout=%q stderr=%q", code, output, errorsOut)
	}
	if err := json.Unmarshal(decodeCLIJSON(t, output.String()), &decoded); err != nil {
		t.Fatalf("config schema --all TOON invalid: %v: %s", err, output)
	}
	userOnly := map[string]bool{}
	for _, row := range decoded.Keys {
		userOnly[row.Key] = row.UserOnly
	}
	for key, want := range map[string]bool{"review_loop.max_rounds": true, "gate_loop.max_fix_rounds": false, "defaults.gate": false, "ci_loop.max_fix_rounds": true, "pool.setup": true, "kinds.<kind>.lead_auto_approve": true, "autonomy.yolo": true, "autonomy.review": true, "autonomy.merge": true, "defaults.merge_mode": false} {
		if userOnly[key] != want {
			t.Fatalf("config schema user_only for %s = %v, want %v", key, userOnly[key], want)
		}
	}
	for _, row := range decoded.Keys {
		if row.Key != "kinds.<kind>.notice_delivery" {
			continue
		}
		var defaults map[string]string
		if err := json.Unmarshal(row.Default, &defaults); err != nil || defaults["claude"] != "watch" || defaults["pi"] != "pi-extension" || defaults["opencode"] != "opencode-plugin" {
			t.Fatalf("notice_delivery JSON default = %s, %v", row.Default, err)
		}
		return
	}
	t.Fatal("config schema JSON omitted notice_delivery")
}

func TestContextSuppressesDatabaseErrors(t *testing.T) {
	for name, contents := range map[string][]byte{"corrupt": []byte("not a sqlite database"), "missing tables": nil} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.WriteFile(filepath.Join(home, "posse.db"), contents, 0o600); err != nil {
				t.Fatal(err)
			}
			service := testService(home, nil)
			output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
			cli := service.CLI()
			cli.Out, cli.ErrOut = output, errorsOut
			t.Setenv("HERDR_PANE_ID", "pane-with-no-context")
			if code := cli.Run([]string{"_context"}); code != 0 || output.Len() != 0 || errorsOut.Len() != 0 {
				t.Fatalf("_context leaked a database error: code=%d output=%q stderr=%q", code, output, errorsOut)
			}
		})
	}
}

func TestContextDoesNotCallRecordedButMissingLeadLive(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateProject(context.Background(), "shop", repo, "main"); err != nil {
		t.Fatal(err)
	}
	project, err := db.ProjectByRoot(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, nil)
	output := &bytes.Buffer{}
	cli := service.CLI()
	cli.Out = output
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if code := cli.Run([]string{"_context"}); code != 0 || output.Len() != 0 {
		t.Fatalf("_context claimed an unverified Lead: code=%d output=%s", code, output)
	}
}

func TestRecoverRebuildIsUserOnlyAndFindsOrphanedSandboxes(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	worktree := filepath.Join(root, "orphan-sandbox")
	gitTest(t, repo, "worktree", "add", "-b", "posse/t2", worktree, "main")
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	taskID, err := db.CreateTask(context.Background(), project.ID, store.Task{Seq: 1, Type: "research", Title: "Saved", MergeMode: "local"})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Transition(context.Background(), taskID, store.StateSpawning, store.StateWorking, "cli", "started"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	output, errorsOut := &bytes.Buffer{}, &bytes.Buffer{}
	cli := service.CLI()
	cli.Out, cli.ErrOut = output, errorsOut
	t.Chdir(repo)
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if code := cli.Run([]string{"recover", "--rebuild"}); code != 1 || !strings.Contains(output.String()+errorsOut.String(), "user_only") {
		t.Fatalf("non-User rebuild was allowed: code=%d out=%s err=%s", code, output, errorsOut)
	}
	output.Reset()
	errorsOut.Reset()
	t.Setenv("HERDR_PANE_ID", "")
	if code := cli.Run([]string{"recover", "--rebuild"}); code != 0 || !strings.Contains(output.String(), "rebuilt_tasks: 2") {
		t.Fatalf("User rebuild failed: code=%d out=%s err=%s", code, output, errorsOut)
	}
	db, err = store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	projects, err := db.Projects(context.Background())
	if err != nil || len(projects) != 1 {
		t.Fatalf("rebuilt projects = %#v, %v", projects, err)
	}
	original, err := db.Task(context.Background(), project.ID, "t1")
	if err != nil || original.State != store.StateWorking {
		t.Fatalf("snapshot Task was not restored: %#v, %v", original, err)
	}
	orphan, err := db.Task(context.Background(), project.ID, "t2")
	if err != nil || orphan.State != store.StateLost || orphan.Branch != "posse/t2" || filepath.Clean(orphan.WorktreePath) != filepath.Clean(worktree) {
		t.Fatalf("orphaned Sandbox was not recovered: %#v, %v", orphan, err)
	}
}

func TestConfigSetUpProjectsIsUserOnlyAndNamesRegisteredProjects(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	initRepo(t, repo)
	home := filepath.Join(root, "posse")
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	project, err := db.CreateProject(context.Background(), "shop", repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetProjectLead(context.Background(), project.ID, "w1", "w1:p1", "posse:shop:lead"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateProject(context.Background(), "cafe", filepath.Join(root, "cafe"), "main"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	service := testService(home, herdr.NewFake())
	t.Chdir(repo)
	globalPath := filepath.Join(home, "config.toml")

	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if code, output := runCLI(t, service, "config", "set", "up.projects", `["shop"]`); code != 1 || !strings.Contains(output, "user_only") {
		t.Fatalf("Lead set up.projects without the User's approval: code=%d output=%s", code, output)
	}
	t.Setenv("HERDR_PANE_ID", "")
	if code, output := runCLI(t, service, "config", "set", "up.projects", `["shop", "ghost"]`); code != 1 || !strings.Contains(output, "project_unknown") || !strings.Contains(output, "ghost") {
		t.Fatalf("up.projects accepted an unknown Project: code=%d output=%s", code, output)
	}
	if _, err := os.Stat(globalPath); !os.IsNotExist(err) {
		t.Fatalf("refused up.projects left config behind: %v", err)
	}
	if code, output := runCLI(t, service, "config", "set", "up.projects", `["shop"]`, "--project", "shop"); code != 1 || !strings.Contains(output, "up is valid only in the User config") {
		t.Fatalf("a Project config accepted up.projects: code=%d output=%s", code, output)
	}
	if code, output := runCLI(t, service, "config", "set", "up.projects", `["shop", "cafe"]`); code != 0 {
		t.Fatalf("User could not set up.projects: code=%d output=%s", code, output)
	}
	cfg, err := config.Load(home, "")
	if err != nil || !equalStrings(cfg.Up.Projects, []string{"shop", "cafe"}) {
		t.Fatalf("up.projects = %#v, %v", cfg.Up.Projects, err)
	}
}

func TestConfigDeprecatedWorkerPrefixIsRejectedAndLegacyConfigWarns(t *testing.T) {
	f := newStartFixture(t)
	path := filepath.Join(f.home, "config.toml")
	if err := os.WriteFile(path, []byte("[identity.worker]\ndisplay_prefix = \"worker\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output := runCLI(t, f.service, "config", "set", "identity.worker.display_prefix", "worker")
	if code != 1 || !strings.Contains(output, "deprecated and has no effect") {
		t.Fatalf("config set deprecated key: code=%d output=%s", code, output)
	}
	code, output = runCLI(t, f.service, "config", "show", "--json")
	if code != 0 || !strings.Contains(output, "identity.worker.display_prefix was removed") || strings.Contains(output, `"display_prefix"`) {
		t.Fatalf("config show legacy key: code=%d output=%s", code, output)
	}
}

func TestConfigLegacyForgeMigration(t *testing.T) {
	f := newStartFixture(t)
	userPath := config.ConfigPath(f.home, "")
	projectPath := config.ConfigPath(f.home, f.project.Name)
	if err := os.MkdirAll(filepath.Dir(projectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, text := range map[string]string{userPath: "[defaults]\nforge = 'github'\n", projectPath: "forge = 'gitlab'\n"} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, output := runCLI(t, f.service, "config", "show", "--effective", "--all", "--project", f.project.Name, "--json")
	if code != 0 || !strings.Contains(output, userPath+": defaults.forge") || !strings.Contains(output, projectPath+": forge") || !strings.Contains(output, "repositories.<repository>.forge") || strings.Contains(output, `"forge":`) {
		t.Fatalf("config show legacy forge: code=%d output=%s", code, output)
	}
	code, output = runCLI(t, f.service, "config", "set", "defaults.forge", "auto", "--project", f.project.Name)
	if code != 1 || !strings.Contains(output, "repositories.<repository>.forge") {
		t.Fatalf("config set legacy forge: code=%d output=%s", code, output)
	}
	for _, project := range []string{f.project.Name, ""} {
		args := []string{"config", "unset", "defaults.forge"}
		if project != "" {
			args = append(args, "--project", project)
		}
		if code, output := runCLI(t, f.service, args...); code != 0 {
			t.Fatalf("config unset legacy forge (%q): code=%d output=%s", project, code, output)
		}
	}
	cfg, err := config.LoadReadOnly(f.home, f.project.Name)
	if err != nil || cfg.Defaults.LegacyForge != "" || len(cfg.Warnings) != 0 {
		t.Fatalf("legacy forge after unset = %q, warnings = %v, err = %v", cfg.Defaults.LegacyForge, cfg.Warnings, err)
	}
}

func TestConfigShowHidesHarnessInternalsUnlessAll(t *testing.T) {
	f := newStartFixture(t)
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte("[kinds.claude]\ninterrupt_keys = [\"ctrl+c\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"config", "show", "--json"},
		{"config", "show", "--effective", "--json"},
	} {
		code, output := runCLI(t, f.service, args...)
		if code != 0 {
			t.Fatalf("%v: code=%d output=%s", args, code, output)
		}
		if strings.Contains(output, `"kinds"`) {
			t.Fatalf("default config show exposed kinds for %v: %s", args, output)
		}
		withAll := append(append([]string(nil), args...), "--all")
		code, output = runCLI(t, f.service, withAll...)
		if code != 0 || !strings.Contains(output, `"kinds"`) || !strings.Contains(output, "interrupt_keys") {
			t.Fatalf("config show --all %v: code=%d output=%s", args, code, output)
		}
	}
}

func TestConfigShowEffectiveListsDispatchRulesWithSourceAndPrecedence(t *testing.T) {
	f := newStartFixture(t)
	global := "[profiles.img]\nkind = \"claude\"\n[profiles.deep]\nkind = \"claude\"\n[[dispatch]]\nwhen = \"Task requires generating images\"\nuse = \"img\"\n[dispatch.default]\nuse = \"deep\"\n"
	if err := os.WriteFile(filepath.Join(f.home, "config.toml"), []byte(global), 0o600); err != nil {
		t.Fatal(err)
	}
	project := config.ConfigPath(f.home, f.project.Name)
	if err := os.MkdirAll(filepath.Dir(project), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(project, []byte("[[dispatch]]\ntype = \"change\"\nuse = \"deep\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, output := runCLI(t, f.service, "config", "show", "--effective", "--project", f.project.Name, "--json")
	if code != 0 {
		t.Fatalf("config show --effective code=%d output=%s", code, output)
	}
	var result struct {
		Rules      []map[string]string `json:"dispatch_rules"`
		Precedence []string            `json:"dispatch_precedence"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	want := []map[string]string{
		{"use": "deep", "type": "change", "when": "", "source": "project", "precedence": "default for type=change"},
		{"use": "img", "type": "any", "when": "Task requires generating images", "source": "global", "precedence": "conditional: listed for the Lead to choose"},
		{"use": "deep", "type": "dispatch.default", "when": "", "source": "global", "precedence": "default when no unconditional rule applies"},
	}
	if len(result.Rules) != len(want) {
		t.Fatalf("dispatch_rules = %#v", result.Rules)
	}
	for i := range want {
		for key, value := range want[i] {
			if result.Rules[i][key] != value {
				t.Fatalf("dispatch_rules[%d].%s = %q, want %q; rows=%#v", i, key, result.Rules[i][key], value, result.Rules)
			}
		}
	}
	if len(result.Precedence) == 0 || !strings.Contains(strings.Join(result.Precedence, "\n"), "never evaluates `when`") {
		t.Fatalf("dispatch_precedence = %#v", result.Precedence)
	}
}
