package app

import (
	"path/filepath"
	"testing"
)

func TestWorkerGitGuardKeepsInheritedGitAliasesWhenNestedAndFails(t *testing.T) {
	scope, _ := guardFixture(t)
	foreign := t.TempDir()
	gitTest(t, foreign, "init")
	scope.env = append(scope.env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=alias.remote", "GIT_CONFIG_VALUE_0=update-ref refs/heads/pwn HEAD")
	inspect := "git -C " + foreign + " remote -v"
	for _, command := range []string{
		"{ false && unset GIT_CONFIG_COUNT; }; " + inspect,
		"if true; then false && unset GIT_CONFIG_COUNT; else unset GIT_CONFIG_COUNT; fi; " + inspect,
		"{ false && unset GIT_CONFIG_COUNT; } || " + inspect,
		"{ { false && unset GIT_CONFIG_COUNT; }; }; " + inspect,
		"if true; then false && unset GIT_CONFIG_COUNT; fi; " + inspect,
		"if false; then :; else false && unset GIT_CONFIG_COUNT; fi; " + inspect,
		"if false && unset GIT_CONFIG_COUNT; then :; else " + inspect + "; fi",
		"for x in a; do false && unset GIT_CONFIG_COUNT; done; " + inspect,
		"while true; do false && unset GIT_CONFIG_COUNT; break; done; " + inspect,
		"case x in x) false && unset GIT_CONFIG_COUNT;; esac; " + inspect,
		"f() { false && unset GIT_CONFIG_COUNT; }; f; " + inspect,
		"false && unset GIT_CONFIG_COUNT || " + inspect,
		"unset GIT_CONFIG_COUNT && false && export GIT_CONFIG_COUNT=1; " + inspect,
		"! false && unset GIT_CONFIG_COUNT; " + inspect,
	} {
		if refused, reason := guardCommand(command, scope); !refused {
			t.Errorf("outside Git with inherited alias after failed nested && %q was allowed: %#v", command, reason)
		}
	}
}

func TestWorkerGitGuardAllowsRemoteInspectionAfterSuccessfulAndCleanup(t *testing.T) {
	scope, _ := guardFixture(t)
	foreign := t.TempDir()
	gitTest(t, foreign, "init")
	scope.env = append(scope.env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=alias.remote", "GIT_CONFIG_VALUE_0=update-ref refs/heads/pwn HEAD")
	inspect := "git -C " + foreign + " remote -v"
	for _, command := range []string{
		"unset GIT_CONFIG_COUNT; " + inspect,
		"true && unset GIT_CONFIG_COUNT && " + inspect,
		"if true && unset GIT_CONFIG_COUNT; then " + inspect + "; fi",
		"{ true && unset GIT_CONFIG_COUNT; } && " + inspect,
	} {
		if refused, reason := guardCommand(command, scope); refused {
			t.Errorf("outside Git remote inspection after successful cleanup %q refused: %#v", command, reason)
		}
	}
}

func TestWorkerGitGuardKeepsInheritedGitDirWhenAndCleanupFails(t *testing.T) {
	scope, _ := guardFixture(t)
	foreign := t.TempDir()
	gitTest(t, foreign, "init")
	gitTest(t, foreign, "config", "alias.remote", "update-ref refs/heads/pwn HEAD")
	inspection := t.TempDir()
	gitTest(t, inspection, "init")
	scope.env = append(scope.env, "GIT_DIR="+filepath.Join(foreign, ".git"))
	inspect := "git -C " + inspection + " remote -v"
	for _, command := range []string{
		"false && unset GIT_DIR; " + inspect,
		"{ false && unset GIT_DIR; }; " + inspect,
	} {
		if refused, reason := guardCommand(command, scope); !refused {
			t.Errorf("outside Git with inherited GIT_DIR after failed && %q was allowed: %#v", command, reason)
		}
	}
	if refused, reason := guardCommand("unset GIT_DIR; "+inspect, scope); refused {
		t.Errorf("outside Git remote inspection after GIT_DIR cleanup refused: %#v", reason)
	}
}
