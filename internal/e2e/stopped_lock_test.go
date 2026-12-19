//go:build e2e

package e2e

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
)

func TestProjectCommandDoesNotWaitForeverForStoppedLockOwner(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"sandbox"} {
		t.Run(kind, func(t *testing.T) {
			f := newPRLifecycleFixtureWithLead(t, true)
			defer f.db.Close()
			path := f.db.Path + ".mount-lock"
			// STOP only after acquisition, removing the original test's timing
			// window. The child retains the same kernel lock as a paused Watch.
			owner := newE2ELockOwner("lock-owner", path, f.env)
			ready, err := owner.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := owner.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				_ = syscall.Kill(owner.Process.Pid, syscall.SIGCONT)
				_ = owner.Process.Kill()
				_ = owner.Wait()
			}()
			locked := make(chan bool, 1)
			go func() { locked <- bufio.NewScanner(ready).Scan() }()
			select {
			case ok := <-locked:
				if !ok {
					t.Fatal("owner did not acquire lock")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("lock setup timed out")
			}
			if err := syscall.Kill(owner.Process.Pid, syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			wakeArgs := []string{}
			brief := filepath.Join(f.root, "contended-start.md")
			contents := "---\ntype: change\ntitle: contended Sandbox start\ndone_when: the change is ready\n---\nCreate a Task after the Sandbox-state lock is available.\n"
			if err := os.WriteFile(brief, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			wakeArgs = append(wakeArgs, "start", "--brief", brief, "--name", "contended-start")
			wake := exec.CommandContext(ctx, f.binary, wakeArgs...)
			wake.WaitDelay = time.Second
			wake.Dir, wake.Env = f.repo, f.leadEnv
			started := time.Now()
			output, err := wake.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatalf("CLI wake waited indefinitely for stopped lock owner: %s", time.Since(started))
			}
			decoded, decodeErr := axi.DecodeCLIOutput(string(output))
			failure, _ := decoded.(map[string]any)
			if err == nil || decodeErr != nil || failure["code"] != "store_busy" || failure["retryable"] != true {
				t.Fatalf("stopped owner failure = %s, %v; want retryable store_busy", output, err)
			}
			if elapsed := time.Since(started); elapsed > 30*time.Second {
				t.Fatalf("lock wait exceeded bound: %s", elapsed)
			}
			if err := owner.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := owner.Wait(); err == nil {
				t.Fatal("expected killed owner")
			}
			// Kernel release on exit, not deleting the file, enables retry.
			runPosse(t, f.binary, f.repo, f.leadEnv)
		})
	}
}
