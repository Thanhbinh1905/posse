package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkerGitGuardRefusesGitAfterUnresolvedCd(t *testing.T) {
	scope, _ := guardFixture(t)
	scope.env = append(scope.env, "HOME="+t.TempDir())
	for _, command := range []string{"cd && git fetch origin", "pushd && git fetch origin", "cd - && git fetch origin", "cd -P /tmp && git fetch origin", "pushd +0 && git fetch origin", "pushd -n /tmp && git fetch origin"} {
		if refused, reason := guardCommand(command, scope); !refused {
			t.Errorf("guard allowed Git after %q changed directory: %#v", command, reason)
		}
	}
}

func TestWorkerGitGuardKeepsSandboxCWDAfterPosseCommand(t *testing.T) {
	scope, _ := guardFixture(t)
	repo := t.TempDir()
	gitTest(t, repo, "init")
	nested := filepath.Join(repo, "cloud-database-backend")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	gitTest(t, nested, "init")
	scope.cwd = repo
	scope.writable = append(scope.writable, repo)
	for _, command := range []string{
		"posse _skill-use x && git status --short",
		"posse _skill-use x && cd cloud-database-backend && git status --short",
	} {
		if refused, reason := guardCommand(command, scope); refused {
			t.Errorf("Sandbox Git command after posse %q refused: %#v", command, reason)
		}
	}
}

func TestWorkerGitGuardRefusesRemoteInspectionWithExternalGitDirAlias(t *testing.T) {
	scope, _ := guardFixture(t)
	foreign := t.TempDir()
	gitTest(t, foreign, "init")
	gitTest(t, foreign, "config", "alias.remote", "update-ref refs/heads/pwn HEAD")
	scope.env = append(scope.env, "GIT_DIR="+filepath.Join(foreign, ".git"))
	command := "git -C " + t.TempDir() + " remote -v"
	if refused, reason := guardCommand(command, scope); !refused {
		t.Fatalf("outside Git with external GIT_DIR alias was allowed: %#v", reason)
	}
}

func TestWorkerGitGuardKeepsInheritedGitAliasesAcrossSkippedAndBranches(t *testing.T) {
	scope, _ := guardFixture(t)
	foreign := t.TempDir()
	gitTest(t, foreign, "init")
	scope.env = append(scope.env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=alias.remote", "GIT_CONFIG_VALUE_0=update-ref refs/heads/pwn HEAD")
	command := "false && unset GIT_CONFIG_COUNT; git -C " + foreign + " remote -v"
	if refused, reason := guardCommand(command, scope); !refused {
		t.Fatalf("outside Git with inherited alias after skipped unset was allowed: %#v", reason)
	}
}

func TestWorkerGitGuardKeepsPossibleCWDWhenAndChainFailsBeforeNextStatement(t *testing.T) {
	scope, _ := guardFixture(t)
	repo := t.TempDir()
	gitTest(t, repo, "init")
	sandbox := t.TempDir()
	scope.cwd = repo
	scope.writable = append(scope.writable, sandbox)
	command := "cd /tmp && cd " + filepath.Join(sandbox, "missing") + "; git status --short"
	if refused, reason := guardCommand(command, scope); !refused {
		t.Fatalf("Git after a possibly failed && chain was allowed: %#v", reason)
	}
}

func TestWorkerGitGuardDoesNotRunGitFromPATHWhileChecking(t *testing.T) {
	scope, _ := guardFixture(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "git-ran")
	fakeGit := filepath.Join(bin, "git")
	if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\nprintf ran > \""+marker+"\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	scope.env = append(scope.env, "PATH="+bin)
	scope.cwd = repo
	scope.writable = append(scope.writable, repo)
	if _, reason := guardCommand(`cd "$(git rev-parse --show-toplevel)" && git status`, scope); reason.rule != "" {
		t.Fatalf("guard refused the Sandbox Git command: %#v", reason)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("guard executed the PATH-provided Git program: %v", err)
	}
}

func TestWorkerGitGuardAllowsRemoteInspectionOutsideWorker(t *testing.T) {
	scope, _ := guardFixture(t)
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	foreign := t.TempDir()
	gitTest(t, foreign, "init")
	gitTest(t, foreign, "config", "alias.remote", "update-ref refs/heads/pwn HEAD")
	inspection := t.TempDir()
	gitTest(t, inspection, "init")
	scope.cwd = repo
	for _, command := range []string{"git remote -v", "git -C " + inspection + " remote -v"} {
		if refused, reason := guardCommand(command, scope); refused {
			t.Errorf("read-only remote inspection %q refused: %#v", command, reason)
		}
	}
	for _, command := range []string{"git remote add origin https://example.com/repo.git", "git -C " + foreign + " remote remove origin", "git -C " + foreign + " remote -v", "GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=alias.remote GIT_CONFIG_VALUE_0='update-ref refs/heads/pwn HEAD' git -C " + inspection + " remote -v"} {
		if refused, _ := guardCommand(command, scope); !refused {
			t.Errorf("remote mutation %q allowed outside Worker", command)
		}
	}
}

func TestWorkerGitGuardAcceptsDocumentedReadOptions(t *testing.T) {
	scope, _ := guardFixture(t)
	for _, command := range []string{"git -P log", "git -p log", "git --no-optional-locks status", "git --no-replace-objects log", "git --literal-pathspecs log", "git --exec-path", "git -C . -P diff", "git -C $(pwd) diff"} {
		if refused, reason := guardCommand(command, scope); refused {
			t.Errorf("read %q refused: %#v", command, reason)
		}
	}
}

func TestWorkerGitGuardBlocksRemoteWritesThroughAliasesAndPlumbing(t *testing.T) {
	scope, _ := guardFixture(t)
	repo := t.TempDir()
	scope.cwd = repo
	scope.writable = append(scope.writable, repo)
	gitTest(t, repo, "init")
	gitTest(t, repo, "config", "alias.p", "push")
	foreign := filepath.Join(t.TempDir(), "foreign-worktree")
	gitTest(t, repo, "config", "alias.foreign", "worktree add "+foreign)
	for _, command := range []string{
		"git subtree push --prefix docs origin main",
		"git subtree --prefix docs push origin main",
		"git http-push origin HEAD:main",
		"git config alias.q push && git q origin HEAD",
		"git p origin HEAD",
		"git -C " + repo + " p origin HEAD",
		"GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=alias.r GIT_CONFIG_VALUE_0=push git r origin HEAD",
		"git -C $(pwd) -P push origin HEAD",
	} {
		if refused, reason := guardCommand(command, scope); !refused || !strings.Contains(reason.why, "posse publish") {
			t.Errorf("remote write %q allowed: %v %#v", command, refused, reason)
		}
	}
	for _, command := range []string{"git foreign", "git -c 'alias.foreign=worktree add " + foreign + "' foreign"} {
		if refused, reason := guardCommand(command, scope); !refused || !strings.Contains(reason.why, foreign) {
			t.Errorf("aliased Git write %q allowed: %v %#v", command, refused, reason)
		}
	}
	// A literal read alias and benign git config are not remote writes.
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"git config --get alias.p", "git log", "git subtree split --prefix docs"} {
		if refused, reason := guardCommand(command, scope); refused {
			t.Errorf("read %q refused: %#v", command, reason)
		}
	}
}
