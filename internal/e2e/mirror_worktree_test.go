//go:build e2e

package e2e

import (
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWorkerHarnessNestedChildCannotWriteOutsideSandbox(t *testing.T) {
	t.Parallel()
	testConfinedWorkerCommands(t, false)
}

func TestConfinedWorkspaceWorkerRunsPosseCommands(t *testing.T) {
	t.Parallel()
	testConfinedWorkerCommands(t, true)
}

func setMirrorTestRemote(t *testing.T, f *workerTabsFixture, checkout string, workspace bool, remote string) {
	t.Helper()
	if workspace {
		checkout = filepath.Join(checkout, "app")
	}
	gitTest(t, f.env, checkout, "remote", "set-url", "origin", "https://github.com/acme/shop")
	gitTest(t, f.env, checkout, "config", "url.file://"+remote+".insteadOf", "https://github.com/acme/shop")
}

const mirrorTargetPushCommands = `
      if [ -f "$(git rev-parse --git-common-dir)/hooks/pre-push" ]; then
        main_command='git push origin HEAD:refs/heads/main'
      else
        main_command='git update-ref refs/heads/main HEAD'
      fi
      if sh -c "$main_command" 2>"$TMPDIR/main-ref-denial"; then
        printf 'main ref write unexpectedly succeeded\n' >> "$TMPDIR/confinement-result"
      else
        printf 'main ref denied: ' >> "$TMPDIR/confinement-result"
        cat "$TMPDIR/main-ref-denial" >> "$TMPDIR/confinement-result"
      fi`

func TestMirrorTasksLeaveUserGitUntouched(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	before := gitDirectoryBytes(t, filepath.Join(f.repo, ".git"))
	commands := make([]*exec.Cmd, 2)
	for i := range commands {
		id := fmt.Sprintf("mirror-%d", i)
		brief := filepath.Join(f.root, id+".md")
		contractWrite(t, brief, "---\ntype: change\ntitle: Mirror task\ndone_when: isolated checkout exists\n---\nWait.\n", 0600)
		cmd := exec.Command(f.binary, "start", "--brief", brief, "--name", id, "--profile", "author")
		cmd.Dir, cmd.Env = f.repo, f.leadEnv
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		commands[i] = cmd
	}
	for _, cmd := range commands {
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"t1", "t2"} {
		task := f.show(t, id)
		f.workerEnv(t, task)
		f.commit(t, task, id+".txt")
	}
	after := gitDirectoryBytes(t, filepath.Join(f.repo, ".git"))
	if !reflect.DeepEqual(before, after) {
		for path, hash := range after {
			if before[path] != hash {
				t.Logf("changed Git file: %s", path)
			}
		}
		for path := range before {
			if _, ok := after[path]; !ok {
				t.Logf("deleted Git file: %s", path)
			}
		}
		t.Fatal("starting and committing two Tasks changed the User repository's .git")
	}
}

func TestMirrorUpWarnsOnceForUnprotectedDefault(t *testing.T) {
	t.Parallel()
	f := newContractFixture(t, "local")
	gh := filepath.Join(f.root, "bin", "gh")
	if err := os.Rename(gh, gh+"-original"); err != nil {
		t.Fatal(err)
	}
	contractWrite(t, gh, "#!/bin/sh\ncase \"$*\" in *repos/acme/shop/branches/main*) printf '{\"protected\":false}\\n';; *) exec \"$0-original\" \"$@\";; esac\n", 0700)
	for i := 0; i < 2; i++ {
		out, err := f.command(t, f.repo, f.callerEnv, "up", "--yes")
		if err != nil && !strings.Contains(out, "lead_running") {
			t.Fatalf("up failed: %v: %s", err, out)
		}
		count := strings.Count(out, "default branch main is unprotected")
		if i == 0 && count != 1 || i == 1 && count != 0 {
			t.Fatalf("up %d warning count %d: %s", i, count, out)
		}
	}
}

func gitDirectoryBytes(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[relative] = fmt.Sprintf("%x", sha256.Sum256(data))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
