package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	"github.com/thanhbinh1905/posse/internal/store"
)

// privateTmpPrefix tries bwrap once and returns the shell text that runs a command
// with directory as its /tmp. visible lists paths the Worker must reach.
func privateTmpPrefix(directory string, visible, mounts []string) (prefix, failure string) {
	const failed = "/tmp is read-only in Workers: %s. %s, then relaunch the Worker"
	for _, path := range visible {
		if pathWithin("/tmp", path) {
			return "exec ", fmt.Sprintf(failed, "a private /tmp would hide "+path, "Move it out of /tmp")
		}
	}
	// Ubuntu's AppArmor profile lets only this path create the namespace.
	bwrap := "/usr/bin/bwrap"
	if _, err := os.Stat(bwrap); err != nil {
		bwrap = "bwrap"
	}
	command := append([]string{bwrap, "--dev-bind", "/", "/", "--bind", directory, "/tmp"}, mounts...)
	if output, err := execgroup.Command(bwrap, append(command[1:], "--", "true")...).CombinedOutput(); err != nil {
		return "exec ", fmt.Sprintf(failed, strings.TrimSpace(fmt.Sprint(err, " ", string(output))), "Install the bubblewrap package and allow bwrap to create user namespaces")
	}
	prefix = fmt.Sprintf(privateTmpScript, shellQuote(directory))
	for _, argument := range command {
		prefix += shellQuote(argument) + " "
	}
	return prefix + `${posse_agent:+--bind-try "$posse_agent" "$posse_agent"} -- `, ""
}

// bwrap must outlive a harness that handles the same signal, because it leads
// the pane's process group. confine.Exec restores the defaults.
// Herdr sets SSH_AUTH_SOCK to a symlink to the agent's socket. A socket in /tmp
// gets a mount point, unless the Worker left a symlink or a directory there.
const privateTmpScript = `trap '' HUP INT TERM
posse_agent=$(readlink -f -- "$SSH_AUTH_SOCK" 2>/dev/null)
[ -S "$posse_agent" ] || posse_agent=
case "$SSH_AUTH_SOCK $posse_agent" in /tmp/*" /"* | *" /tmp/"*) export SSH_AUTH_SOCK="$posse_agent" ;; esac
posse_mount=%s/${posse_agent#/tmp/}
case $posse_agent in /tmp/*) { [ "$(readlink -m -- "$posse_mount")" = "$posse_mount" ] && mkdir -p -- "${posse_mount%%/*}" && touch -- "$posse_mount" && [ -f "$posse_mount" ]; } 2>/dev/null || posse_agent= ;;
*) posse_agent= ;; esac
exec `

// privateTmpLaunch adds what needs the private /tmp. npx loses npm_config_cache, so ~/.npm is that cache.
func privateTmpLaunch(policy *confine.Policy, userHome, scratch, taskHome, tmpDir, npmCache string, visible, mounts []string) (string, map[string]string, error) {
	targets := []string{filepath.Join(userHome, ".chrome-devtools-axi"), filepath.Join(userHome, ".config", "google-chrome"), filepath.Join(userHome, ".npm")}
	for i, source := range []string{filepath.Join(scratch, "chrome-devtools-axi"), filepath.Join(scratch, "google-chrome"), npmCache} {
		if err := ensurePrivateDirectory(source); err != nil {
			return "", nil, err
		}
		mounts = append(mounts, "--bind", source, targets[i])
	}
	prefix, failure := privateTmpPrefix(tmpDir, visible, mounts)
	env := map[string]string{privateTmpError: failure}
	env["CHROME_DEVTOOLS_AXI_CHROME_ARGS"], env["CHROME_DEVTOOLS_AXI_SESSION"] = userEnvironment("CHROME_DEVTOOLS_AXI_CHROME_ARGS"), userEnvironment("CHROME_DEVTOOLS_AXI_SESSION") // a reused pane keeps old values
	if failure == "" {
		policy.PrivateTmp = tmpDir
		policy.Writable = append(policy.Writable, targets...)
		env["CHROME_DEVTOOLS_AXI_CHROME_ARGS"] = strings.TrimSpace(env["CHROME_DEVTOOLS_AXI_CHROME_ARGS"] + " --no-sandbox") // bwrap denies Chrome its own sandbox
		env["CHROME_DEVTOOLS_AXI_SESSION"] = fmt.Sprintf("posse-%x", sha256.Sum256([]byte(taskHome)))[:18]
	}
	return prefix, env, nil
}

// privateTmpPreflight lets strict refuse before Posse changes the Task.
func (s *Service) privateTmpPreflight(home string, project store.Project, mode string) error {
	if mode != "strict" || !s.confinesWorkers(mode) {
		return nil
	}
	posse, _ := os.Executable()
	if _, failure := privateTmpPrefix(home, []string{home, project.Root, posse, os.Getenv("GOMODCACHE")}, nil); failure != "" {
		return cli.Fail("landlock_unavailable", failure)
	}
	return nil
}

const privateTmpError = "POSSE_PRIVATE_TMP_ERROR" // requirePrivateTmp removes it

// requirePrivateTmp checks the result of workerLaunchEnvironment. Without a
// private /tmp, strict refuses the launch and auto raises one Notice.
func requirePrivateTmp(ctx context.Context, db *store.DB, projectID int64, mode string, env map[string]string, launchErr error) error {
	failure := env[privateTmpError]
	delete(env, privateTmpError)
	if _, err := confine.ABI(); err != nil || failure == "" {
		return launchErr
	} else if mode == "strict" {
		return cli.Fail("landlock_unavailable", failure)
	}
	_, _ = db.RaiseNotice(ctx, store.Notice{ProjectID: projectID, Kind: "private_tmp_unavailable", Summary: failure, DataJSON: `{}`, CreatedAt: currentTime()}, "private_tmp_unavailable")
	return nil
}

var sshConfigPattern = regexp.MustCompile(`Reading configuration data (\S+)`)

// sshConfigMounts mounts User-owned copies over root's ssh configuration, which
// the namespace shows as owned by nobody and ssh then refuses.
func sshConfigMounts(copies string) (mounts []string) {
	output, _ := execgroup.Command("ssh", "-vG", "localhost").CombinedOutput()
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
func (s *Service) refuseTmpPaths(home, root, mode, kind, brief string) error {
	for _, match := range tmpPathPattern.FindAllStringSubmatch(brief, -1) {
		path := strings.TrimRight(match[1], ".:/")
		if _, err := os.Stat(path); path == "/tmp" || err != nil || !s.confinesHarness(mode, kind) {
			continue
		}
		if _, failure := privateTmpPrefix(home, []string{home, root}, nil); failure == "" {
			return cli.Fail("brief_invalid", "The Brief names "+path+", but the Worker has its own /tmp and cannot read it", "Move the file out of /tmp and name the new path")
		}
	}
	return nil
}
