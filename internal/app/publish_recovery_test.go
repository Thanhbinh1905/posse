package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPushFailureHelpNamesCredentialHelper(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	initRepo(t, repo)
	pushErr := errors.New("git push: fatal: could not read Username for 'https://github.com': terminal prompts disabled")
	if !isCredentialPromptFailure(pushErr) || isCredentialPromptFailure(errors.New("non-fast-forward")) {
		t.Fatal("credential prompt failure misclassified")
	}
	help := strings.Join(pushFailureHelp(ctx, repo, pushErr), "\n")
	if !strings.Contains(help, "no credential helper") {
		t.Fatalf("missing helper hint: %s", help)
	}
	gitTest(t, repo, "config", "credential.https://github.com.helper", "!gh auth git-credential")
	help = strings.Join(pushFailureHelp(ctx, repo, pushErr), "\n")
	if !strings.Contains(help, "!gh auth git-credential") || !strings.Contains(help, "gh auth status") {
		t.Fatalf("help does not name the helper: %s", help)
	}
	if got := pushFailureHelp(ctx, repo, errors.New("non-fast-forward")); len(got) != 1 {
		t.Fatalf("unrelated failure gained credential help: %v", got)
	}
}

func TestPushWithCredentialRetryRecoversFromTransientHelperFailure(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	remote := filepath.Join(root, "remote.git")
	initRepo(t, repo)
	gitTest(t, root, "init", "--bare", "-q", remote)
	gitTest(t, repo, "remote", "add", "origin", remote)
	// The hook fails the first push the way git reports a helper that returned nothing.
	counter := filepath.Join(root, "attempts")
	hook := "#!/bin/sh\nn=$(cat '" + counter + "' 2>/dev/null || echo 0)\necho $((n+1)) > '" + counter + "'\n[ \"$n\" -ge 1 ] || { echo \"fatal: could not read Username for 'https://github.com'\" >&2; exit 1; }\n"
	if err := os.WriteFile(filepath.Join(remote, "hooks", "pre-receive"), []byte(hook), 0o700); err != nil {
		t.Fatal(err)
	}
	previous := pushCredentialRetryDelay
	pushCredentialRetryDelay = time.Millisecond
	t.Cleanup(func() { pushCredentialRetryDelay = previous })
	if err := pushWithCredentialRetry(ctx, repo, "refs/heads/main:refs/heads/main"); err != nil {
		t.Fatalf("push did not recover: %v", err)
	}
}
