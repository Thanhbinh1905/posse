//go:build e2e

package e2e

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

// noMistakesRemovalFixture is a plain User shell, outside any Herdr pane, with
// a freshly built posse installed outside /tmp and one registered Project.
type noMistakesRemovalFixture struct {
	binary, home, repo string
	env                []string
}

func newNoMistakesRemovalFixture(t *testing.T) noMistakesRemovalFixture {
	t.Helper()
	root := newFixtureRootAt(t, "/var/tmp", fixturePrefix("no-mistakes-removal-"))
	binary := filepath.Join(root, "installed", "posse")
	build := exec.Command("go", "build", "-ldflags", "-X main.version=v98.0.0", "-o", binary, "./cmd/posse")
	build.Dir = moduleRoot(t)
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build posse: %v\n%s", err, output)
	}
	home := filepath.Join(root, "posse")
	env := isolatedE2EEnv(t, root)
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	herdrBinary, err := exec.LookPath("herdr")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(herdrBinary, filepath.Join(binDir, "herdr")); err != nil {
		t.Fatal(err)
	}
	env = setEnv(env, "POSSE_HOME", home)
	env = setEnv(env, "PATH", binDir+":/usr/bin:/bin")
	// A successful update runs setup, which needs the isolated Herdr config.
	if _, err := herdr.WriteIsolatedConfig(root); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"home", "claude", "codex"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	repo := filepath.Join(root, "shop")
	initRepository(t, repo, filepath.Join(root, "origin.git"), env)
	db, err := store.Open(home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.CreateProject(context.Background(), "shop", repo, "main"); err != nil {
		t.Fatal(err)
	}
	return noMistakesRemovalFixture{binary: binary, home: home, repo: repo, env: env}
}

func (f noMistakesRemovalFixture) run(t *testing.T, args ...string) (int, string) {
	t.Helper()
	return runReleaseCLI(t, f.binary, f.repo, f.env, args...)
}

// The removal error names the file, the key and the replacement V14 already
// recommended; applying the printed command repairs config.
func TestNoMistakesConfigNamesFileKeyAndReplacement(t *testing.T) {
	f := newNoMistakesRemovalFixture(t)
	path := filepath.Join(f.home, "config.toml")
	for _, tc := range []struct {
		config, key, replacement string
	}{
		{"delivery = 'no-mistakes'\n", "delivery", "pr"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, args := range [][]string{{"config", "show", "--effective"}, {"status"}} {
				code, output := f.run(t, args...)
				if code != 1 || !strings.Contains(output, "config_invalid") ||
					!strings.Contains(output, path+": "+tc.key+": no-mistakes was removed; use "+tc.replacement) ||
					!strings.Contains(output, "posse config set "+tc.key+" "+tc.replacement) {
					t.Fatalf("posse %s did not name the file, key and replacement: %d %s", strings.Join(args, " "), code, output)
				}
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != tc.config {
				t.Fatalf("refusal changed the selected value: %q %v", data, err)
			}
			if code, output := f.run(t, "config", "set", tc.key, "no-mistakes"); code != 1 || !strings.Contains(output, "config_invalid") {
				t.Fatalf("config set accepted no-mistakes: %d %s", code, output)
			}
			runPosse(t, f.binary, f.repo, f.env, "config", "set", tc.key, tc.replacement)
			if code, output := f.run(t, "config", "show", "--effective"); code != 0 {
				t.Fatalf("printed replacement did not repair config: %d %s", code, output)
			}
		})
	}
}
