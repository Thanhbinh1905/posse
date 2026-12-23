package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/store"
)

// privateTmpPrefix returns the shell text that runs a command under bwrap with
// directory as its /tmp, after one trial run, or without one on an error.
// visible lists paths the Worker must reach.
func privateTmpPrefix(directory string, visible, mounts []string) (string, error) {
	const failed = "/tmp is read-only in Workers: %s. %s, then relaunch the Worker"
	for _, path := range visible {
		if pathWithin("/tmp", path) {
			return "exec ", fmt.Errorf(failed, "a private /tmp would hide "+path, "Move it out of /tmp")
		}
	}
	// Ubuntu's AppArmor profile lets only this path create the namespace.
	bwrap := "/usr/bin/bwrap"
	if _, err := os.Stat(bwrap); err != nil {
		bwrap = "bwrap"
	}
	command := append([]string{bwrap, "--dev-bind", "/", "/", "--bind", directory, "/tmp"}, mounts...)
	if output, err := exec.Command(bwrap, append(command[1:], "--", "true")...).CombinedOutput(); err != nil {
		return "exec ", fmt.Errorf(failed, strings.TrimSpace(fmt.Sprint(err, " ", string(output))), "Install the bubblewrap package and allow bwrap to create user namespaces")
	}
	// bwrap must outlive a harness that handles the same signal, because it
	// leads the pane's process group. confine.Exec restores the defaults.
	prefix := "trap '' HUP INT TERM\ncase $SSH_AUTH_SOCK in /tmp/*) posse_agent=$SSH_AUTH_SOCK ;; *) posse_agent= ;; esac\nexec "
	for _, argument := range command {
		prefix += shellQuote(argument) + " "
	}
	agent := shellQuote(filepath.Join(filepath.Dir(directory), "ssh", "agent"))
	return prefix + `${posse_agent:+--bind-try "$posse_agent" ` + agent + ` --setenv SSH_AUTH_SOCK ` + agent + `} -- `, nil
}

// privateTmpRequired reports a missing private /tmp: strict refuses, auto raises one Notice.
func (s *Service) privateTmpRequired(ctx context.Context, db *store.DB, home string, project store.Project, mode string) error {
	if _, err := confine.ABI(); err != nil || !s.confinesWorkers(mode) {
		return nil
	}
	posse, _ := os.Executable()
	_, err := privateTmpPrefix(home, []string{home, project.Root, posse, os.Getenv("GOMODCACHE")}, nil)
	if err != nil && mode == "strict" {
		return cli.Fail("landlock_unavailable", err.Error())
	} else if err != nil {
		_, _ = db.RaiseNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "private_tmp_unavailable", Summary: err.Error(), DataJSON: `{}`, CreatedAt: currentTime()}, "private_tmp_unavailable")
	}
	return nil
}

var sshConfigPattern = regexp.MustCompile(`Reading configuration data (\S+)`)

// sshConfigMounts mounts User-owned copies over root's ssh configuration, which
// the namespace shows as owned by nobody and ssh then refuses.
func sshConfigMounts(copies string) []string {
	output, _ := exec.Command("ssh", "-vG", "localhost").CombinedOutput()
	var mounts []string
	for _, match := range sshConfigPattern.FindAllStringSubmatch(string(output), -1) {
		path, err := filepath.EvalSymlinks(match[1])
		if err != nil || unix.Access(path, unix.W_OK) == nil {
			continue
		}
		target := filepath.Join(copies, strconv.Itoa(len(mounts)))
		if data, err := readRegularFile(path, false); err == nil && replaceFile(target, data, 0o400) == nil {
			mounts = append(mounts, "--ro-bind", target, path)
		}
	}
	return mounts
}

var tmpPathPattern = regexp.MustCompile("(?:^|[\\s\"'`(=:])(/tmp/[^\\s\"'`<>|;,()*]+)")

// refuseTmpPaths refuses a Brief that names a file the private /tmp would hide.
func (s *Service) refuseTmpPaths(home, mode, brief string) error {
	for _, match := range tmpPathPattern.FindAllStringSubmatch(brief, -1) {
		path := strings.TrimRight(match[1], ".:/")
		if _, err := os.Stat(path); err != nil || !s.confinesWorkers(mode) {
			continue
		}
		if _, err := privateTmpPrefix(home, []string{home}, nil); err == nil {
			return cli.Fail("brief_invalid", "The Brief names "+path+", but the Worker has its own /tmp and cannot read it", "Move the file out of /tmp and name the new path")
		}
	}
	return nil
}
