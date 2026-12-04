//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func runLegacyLookoutJSON(f *prLifecycleFixture, env []string, args ...string) ([]byte, error) {
	command := exec.Command(f.binary, append([]string{"lookout", "--json"}, args...)...)
	command.Dir, command.Env = f.repo, env
	return command.CombinedOutput()
}

// Running 0.14 adapters retain these argv arrays after the binary is replaced.
func Test014LeadAdapterVocabularyHandoffAndReceipt(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stopBackgroundWatch(t, f)
	for _, adapter := range []string{"pi", "opencode"} {
		t.Run(adapter, func(t *testing.T) {
			session := "retained-session"
			env := f.leadEnv
			leadKind := adapter
			if adapter == "pi" {
				env = setEnv(env, "PI_SESSION_ID", session)
			} else {
				env = setEnv(env, "OPENCODE_SESSION_ID", session)
			}
			leadAgent := store.LeadAgent{Kind: leadKind, Session: session}
			if err := f.db.SetProjectLeadAgent(context.Background(), f.project.ID, leadAgent); err != nil {
				t.Fatal(err)
			}
			if err := f.db.SetProjectLeadAgent(context.Background(), f.project.ID, store.LeadAgent{Kind: leadKind, Session: "different-session"}); err != nil {
				t.Fatal(err)
			}
			if output, err := runLegacyLookoutJSON(f, env, "--quiet-routine", "--handoff", "--destination", adapter+":"+session); err == nil || !strings.Contains(string(output), "legacy_adapter_forbidden") {
				t.Fatalf("lookout accepted a session different from the recorded Lead session: err=%v output=%s", err, output)
			}
			if err := f.db.SetProjectLeadAgent(context.Background(), f.project.ID, leadAgent); err != nil {
				t.Fatal(err)
			}
			id, err := f.db.CreateNotice(context.Background(), store.Notice{ProjectID: f.project.ID, Kind: "worker_error", Summary: "Retained adapter upgrade notice"})
			if err != nil {
				t.Fatal(err)
			}
			if output, err := runLegacyLookoutJSON(f, f.callerEnv, "--quiet-routine", "--handoff", "--destination", adapter+":"+session); err == nil || !strings.Contains(string(output), "legacy_adapter_forbidden") {
				t.Fatalf("unmarked caller used the retained lookout route: err=%v output=%s", err, output)
			}
			outputBytes, err := runLegacyLookoutJSON(f, env, "--quiet-routine", "--handoff", "--destination", adapter+":"+session)
			if err != nil {
				t.Fatalf("retained lookout handoff: %v\n%s", err, outputBytes)
			}
			output := string(outputBytes)
			var batch struct {
				Notices []struct {
					ID int64 `json:"id"`
				} `json:"notices"`
				Delivery struct {
					ID    string `json:"delivery_id"`
					Token string `json:"owner_token"`
				} `json:"delivery"`
			}
			if err := json.Unmarshal([]byte(output), &batch); err != nil {
				t.Fatalf("decode retained adapter result: %s: %v", output, err)
			}
			found := false
			for _, notice := range batch.Notices {
				if notice.ID == id {
					found = true
				}
			}
			if !found || batch.Delivery.ID == "" || batch.Delivery.Token == "" {
				t.Fatalf("retained adapter lost its Notice: %s", output)
			}
			wrongOwner := exec.Command(f.binary, "lookout", "--json", "--receipt", batch.Delivery.ID, "--receipt-outcome", "accepted", "--receipt-token", "wrong-owner")
			wrongOwner.Dir, wrongOwner.Env = f.repo, env
			if output, err := wrongOwner.CombinedOutput(); err == nil {
				t.Fatalf("compatibility path accepted the wrong receipt owner: %s", output)
			}
			before, err := f.db.NoticesByIDs(context.Background(), f.project.ID, []int64{id})
			if err != nil || len(before) != 1 || before[0].DeliveredAt != 0 {
				t.Fatalf("wrong owner changed delivery state: %#v %v", before, err)
			}
			if output, err := runLegacyLookoutJSON(f, env, "--receipt", batch.Delivery.ID, "--receipt-outcome", "accepted", "--receipt-token", batch.Delivery.Token); err != nil {
				t.Fatalf("retained lookout receipt: %v\n%s", err, output)
			}
			notices, err := f.db.NoticesByIDs(context.Background(), f.project.ID, []int64{id})
			if err != nil || len(notices) != 1 || notices[0].DeliveredAt == 0 {
				t.Fatalf("retained receipt was not settled: %#v %v", notices, err)
			}
		})
	}
}

// Exercise the actual exec boundary with the argv retained by a pre-upgrade
// observer. Adapter handoff/receipt acceptance is covered above.
func TestResidentLeadAdapterWatchRemainsCompatibleAfterUpdate(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stopBackgroundWatch(t, f)
	if err := f.db.SetProjectLeadAgent(context.Background(), f.project.ID, store.LeadAgent{Kind: "pi", Session: "retained-session"}); err != nil {
		t.Fatal(err)
	}
	noticeID, err := f.db.CreateNotice(context.Background(), store.Notice{ProjectID: f.project.ID, Kind: "task_done", Summary: "Resident adapter compatibility"})
	if err != nil {
		t.Fatal(err)
	}
	untrusted := exec.Command(f.binary, "_adapter", "watch", "--quiet-routine", "--handoff", "--destination", "pi:retained-session")
	untrusted.Dir, untrusted.Env = f.repo, f.leadEnv
	if output, err := untrusted.CombinedOutput(); err == nil || !strings.Contains(string(output), "legacy_adapter_forbidden") {
		t.Fatalf("unmarked caller used legacy adapter route: err=%v output=%s", err, output)
	}
	env := setEnv(f.leadEnv, "PI_CODING_AGENT", "1")
	env = setEnv(env, "PI_SESSION_ID", "retained-session")
	output := runPosse(t, f.binary, f.repo, env, "_adapter", "watch", "--quiet-routine", "--handoff", "--destination", "pi:retained-session")
	var batch struct {
		Notices []struct {
			ID int64 `json:"id"`
		} `json:"notices"`
		Delivery struct {
			DeliveryID string `json:"delivery_id"`
			OwnerToken string `json:"owner_token"`
		} `json:"delivery"`
	}
	if err := json.Unmarshal([]byte(output), &batch); err != nil || len(batch.Notices) != 1 || batch.Notices[0].ID != noticeID || batch.Delivery.DeliveryID == "" || batch.Delivery.OwnerToken == "" {
		t.Fatalf("resident adapter did not receive the legacy JSON batch: %s; error=%v", output, err)
	}
	runPosse(t, f.binary, f.repo, env, "_adapter", "watch", "--receipt", batch.Delivery.DeliveryID, "--receipt-token", batch.Delivery.OwnerToken, "--receipt-outcome", "accepted")
	notices, err := f.db.NoticesByIDs(context.Background(), f.project.ID, []int64{noticeID})
	if err != nil || len(notices) != 1 || notices[0].DeliveredAt == 0 {
		t.Fatalf("resident adapter receipt was not accepted: notices=%+v err=%v", notices, err)
	}
	if err := f.db.SetProjectLeadAgent(context.Background(), f.project.ID, store.LeadAgent{Kind: "opencode", Session: "retained-open-code-session"}); err != nil {
		t.Fatal(err)
	}
	noticeID, err = f.db.CreateNotice(context.Background(), store.Notice{ProjectID: f.project.ID, Kind: "task_done", Summary: "Resident OpenCode adapter compatibility"})
	if err != nil {
		t.Fatal(err)
	}
	opencodeEnv := setEnv(f.leadEnv, "OPENCODE_SESSION_ID", "retained-open-code-session")
	output = runPosse(t, f.binary, f.repo, opencodeEnv, "_adapter", "watch", "--quiet-routine", "--handoff", "--destination", "opencode:retained-open-code-session")
	batch = struct {
		Notices []struct {
			ID int64 `json:"id"`
		} `json:"notices"`
		Delivery struct {
			DeliveryID string `json:"delivery_id"`
			OwnerToken string `json:"owner_token"`
		} `json:"delivery"`
	}{}
	if err := json.Unmarshal([]byte(output), &batch); err != nil || len(batch.Notices) != 1 || batch.Notices[0].ID != noticeID || batch.Delivery.DeliveryID == "" || batch.Delivery.OwnerToken == "" {
		t.Fatalf("resident OpenCode adapter did not receive the legacy JSON batch: %s; error=%v", output, err)
	}
	runPosse(t, f.binary, f.repo, opencodeEnv, "_adapter", "watch", "--receipt", batch.Delivery.DeliveryID, "--receipt-token", batch.Delivery.OwnerToken, "--receipt-outcome", "accepted")
	notices, err = f.db.NoticesByIDs(context.Background(), f.project.ID, []int64{noticeID})
	if err != nil || len(notices) != 1 || notices[0].DeliveredAt == 0 {
		t.Fatalf("resident OpenCode adapter receipt was not accepted: notices=%+v err=%v", notices, err)
	}
}

func Test014LookoutReexecReportsReplacement(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stopBackgroundWatch(t, f)
	launcher := filepath.Join(f.root, "legacy-observer-reexec")
	if err := os.WriteFile(launcher, []byte("#!/bin/sh\nexec "+shellQuote(f.binary)+" lookout \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--poll-only"}, {"--timeout", "1"}, {"--help"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			command := exec.Command(launcher, args...)
			command.Dir, command.Env = f.repo, f.leadEnv
			output, err := command.CombinedOutput()
			exit, ok := err.(*exec.ExitError)
			if !ok || exit.ExitCode() != 2 || !strings.Contains(string(output), "posse lookout was removed; use posse watch") || strings.Contains(string(output), "internal_error") {
				t.Fatalf("legacy re-exec did not report its replacement: %v: %s", err, output)
			}
		})
	}
	if pids := watchPIDs(f.root); len(pids) != 0 {
		t.Fatalf("removed observer invocation started a Watch: %v", pids)
	}
}

func Test014ProjectShorthandConfigVocabularyUpgrade(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stopBackgroundWatch(t, f)
	path := filepath.Join(f.home, "projects", f.project.Name, "config.toml")
	for _, mode := range []string{"local", "no-mistakes"} {
		t.Run(mode, func(t *testing.T) {
			// v0.14.0 docs/spec.md Project example, plus its supported
			// auto_unsaddle shorthand and terminal value.
			original := "# Project configuration\nlanding_mode = '" + mode + "'\nauto_unsaddle = 'landed'\ngate = ['just test']\n[defaults]\nforge = 'gitlab'\n[repositories.worker]\nlanding_mode = 'local'\ntarget_branch = 'staging'\ngate = ['make test']\nforge = 'github'\n[autonomy]\nyolo = false\nreview = 'ask'\nland = 'ask'\n"
			for _, suffix := range []string{".vocabulary", ".v014"} {
				if err := os.Remove(path + suffix); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			if mode == "no-mistakes" {
				// The rename still runs; the removed value then needs the User's replacement.
				code, out := runReleaseCLI(t, f.binary, f.repo, f.leadEnv, "config", "show", "--project", f.project.Name, "--effective", "--json")
				if code != 1 || !strings.Contains(out, "config_migration_required") || !strings.Contains(out, path+": defaults.delivery: no-mistakes was removed; use pr") {
					t.Fatalf("upgraded no-mistakes shorthand did not require migration: %d %s", code, out)
				}
				if data, err := os.ReadFile(path + ".v014"); err != nil || string(data) != original {
					t.Fatalf("original spec config not preserved: %q %v", data, err)
				}
				runPosse(t, f.binary, f.repo, f.leadEnv, "config", "set", "defaults.delivery", "pr", "--project", f.project.Name)
				if code, out := runReleaseCLI(t, f.binary, f.repo, f.leadEnv, "config", "show", "--project", f.project.Name, "--effective", "--json"); code != 0 || !strings.Contains(out, `"delivery":"pr"`) {
					t.Fatalf("printed replacement did not repair the upgraded config: %d %s", code, out)
				}
				return
			}
			code, output := runReleaseCLI(t, f.binary, f.repo, f.leadEnv, "config", "show", "--project", f.project.Name, "--effective", "--json")
			if code != 0 {
				data, _ := os.ReadFile(path)
				t.Fatalf("config show failed: %s; config=%q", output, data)
			}
			var result struct {
				Effective config.Config `json:"effective"`
			}
			if err := json.Unmarshal([]byte(output), &result); err != nil {
				data, _ := os.ReadFile(path)
				t.Fatalf("decode migrated config: %v; content=%q", err, data)
			}
			if result.Effective.Defaults.Delivery != mode || result.Effective.Defaults.AutoTeardown != "merged" || result.Effective.Repositories["worker"].Delivery != "local" {
				t.Fatalf("Project shorthand changed meaning: %s", output)
			}
			if data, err := os.ReadFile(path + ".v014"); err != nil || string(data) != original {
				t.Fatalf("original spec config not preserved: %q %v", data, err)
			}
			for i := 0; i < 2; i++ {
				runPosse(t, f.binary, f.repo, f.leadEnv, "config", "show", "--project", f.project.Name, "--json")
			}
		})
	}
}

func Test015DeliveryUpgradePreservesExplicitLocalDelivery(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stopBackgroundWatch(t, f)
	globalPath := filepath.Join(f.home, "config.toml")
	projectPath := filepath.Join(f.home, "projects", f.project.Name, "config.toml")
	if err := os.MkdirAll(filepath.Dir(projectPath), 0o700); err != nil {
		t.Fatal(err)
	}
	globalOriginal := "# posse vocabulary: 1\n[defaults]\nreview = 'local' # global review\nmerge_mode = 'local' # delivery stays local\n"
	projectOriginal := "# posse vocabulary: 1\nreview = 'local' # Project shorthand\nmerge_mode = 'local'\n[repositories.api]\nreview = 'local' # member review\nmerge_mode = 'local'\n"
	if err := os.WriteFile(globalPath, []byte(globalOriginal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectPath, []byte(projectOriginal), 0o600); err != nil {
		t.Fatal(err)
	}

	output := runPosse(t, f.binary, f.repo, f.leadEnv, "config", "show", "--project", f.project.Name, "--effective", "--json")
	var result struct {
		Effective config.Config `json:"effective"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if result.Effective.Defaults.Delivery != "local" || result.Effective.Repositories["api"].Delivery != "local" {
		t.Fatalf("0.15 delivery migration changed explicit local delivery: %s", output)
	}
	for path, deliveries := range map[string]int{globalPath: 1, projectPath: 2} {
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(got), "merge_mode") || strings.Contains(string(got), "review =") || strings.Count(string(got), `delivery = "local"`) != deliveries {
			t.Errorf("migrated %s does not contain %d local deliveries: %s", path, deliveries, got)
		}
	}
	for path, want := range map[string]string{globalPath + ".v015": globalOriginal, projectPath + ".v015": projectOriginal} {
		if got, err := os.ReadFile(path); err != nil || string(got) != want {
			t.Errorf("backup %s = %q, %v; want original bytes %q", path, got, err, want)
		}
	}
	installGreenhouseAvailabilityStub(t, filepath.Join(f.root, "bin"))
	code, output := runReleaseCLI(t, f.binary, f.repo, f.env, "config", "set", "defaults.review", "full-pipeline")
	if code != 0 || !strings.Contains(output, "greenhouse") {
		t.Fatalf("legacy full-pipeline write did not translate to greenhouse delivery: code=%d output=%s", code, output)
	}
}

func Test014MalformedConfigRetainsFilenameAndErrorCode(t *testing.T) {
	f := newPRLifecycleFixture(t)
	defer f.db.Close()
	stopBackgroundWatch(t, f)
	path := filepath.Join(f.home, "projects", f.project.Name, "config.toml")
	if err := os.WriteFile(path, []byte("[defaults\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".vocabulary"); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	command := exec.Command(f.binary, "config", "show", "--project", f.project.Name)
	command.Dir, command.Env = f.repo, f.leadEnv
	output, err := command.CombinedOutput()
	var failure struct {
		Code    string   `json:"code"`
		Message string   `json:"message"`
		Help    []string `json:"help"`
	}
	decodeErr := json.Unmarshal(decodeE2ECLIOutput(t, output), &failure)
	if err == nil || decodeErr != nil || failure.Code != "config_invalid" || !strings.Contains(failure.Message, path) || !strings.Contains(strings.Join(failure.Help, " "), "Edit the named config file") {
		t.Fatalf("malformed upgrade config lost diagnostics: %v %s", err, output)
	}
}
