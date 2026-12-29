// Package daemon runs the one Posse daemon of a Posse home: its lock, its
// systemd --user unit and its ticker.
package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	Interval     = 2 * time.Second
	startTimeout = 10 * time.Second
	stopTimeout  = 30 * time.Second
	passRequest  = "daemon-pass.request"
	passDone     = "daemon-pass.done"
)

func lockPath(home string) string { return filepath.Join(home, "daemon.lock") }

func Unit(home string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(home)))
	return "posse-daemon-" + hex.EncodeToString(sum[:6]) + ".service"
}

// Lock takes the daemon lock of home. It returns nil when another daemon
// holds it. The lock is a POSIX record lock, so Running can name its holder
// without taking it.
func Lock(home string) (*os.File, error) {
	file, err := os.OpenFile(lockPath(home), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(file.Fd(), syscall.F_SETLK, &lock); err != nil {
		file.Close()
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return nil, nil
		}
		return nil, err
	}
	return file, nil
}

// Running returns the PID of the daemon holding the lock of home, or 0.
func Running(home string) int {
	pid, _ := holder(home)
	return pid
}

func holder(home string) (int, error) {
	file, err := os.Open(lockPath(home))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer file.Close()
	lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	if err := syscall.FcntlFlock(file.Fd(), syscall.F_GETLK, &lock); err != nil || lock.Type == syscall.F_UNLCK {
		return 0, err
	}
	return int(lock.Pid), nil
}

func systemdAvailable(ctx context.Context) bool {
	if os.Getenv("POSSE_TEST_HERDR") == "1" && os.Getenv("POSSE_TEST_DISABLE_SYSTEMD_WATCH") == "1" {
		return false
	}
	return exec.CommandContext(ctx, "systemctl", "--user", "show-environment").Run() == nil
}

// Start starts the daemon of home from binary unless one runs, and waits
// until it holds its lock. A systemd --user unit restarts it after a crash;
// without a user manager it runs in its own session and nothing restarts it.
func Start(ctx context.Context, home, binary string) error {
	if Running(home) > 0 {
		return nil
	}
	env := environment(os.Environ(), home)
	if systemdAvailable(ctx) {
		unit := Unit(home)
		args := []string{"--user", "--quiet", "--collect", "--unit", unit, "-p", "Restart=on-failure", "-p", "RestartSec=100ms", "-p", "WorkingDirectory=" + home}
		for _, entry := range env {
			args = append(args, "--setenv="+entry)
		}
		args = append(args, "--", binary, "_daemon")
		if output, err := exec.CommandContext(ctx, "systemd-run", args...).CombinedOutput(); err != nil {
			// A unit waiting out RestartSec after a crash still exists.
			if startErr := exec.CommandContext(ctx, "systemctl", "--user", "start", unit).Run(); startErr != nil {
				return fmt.Errorf("start Posse daemon unit: %w: %s", err, strings.TrimSpace(string(output)))
			}
		}
	} else {
		log, err := os.OpenFile(filepath.Join(home, "daemon.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		defer log.Close()
		command := exec.Command(binary, "_daemon")
		command.Dir, command.Env, command.Stdout, command.Stderr = home, env, log, log
		command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := command.Start(); err != nil {
			return fmt.Errorf("start Posse daemon: %w", err)
		}
		go func() { _ = command.Wait() }()
	}
	return waitUntil(ctx, startTimeout, func() bool { return Running(home) > 0 }, "the Posse daemon did not take its lock")
}

func Stop(ctx context.Context, home string) error { return Replace(ctx, home, "") }

// Replace stops the lock holder and starts its replacement only if one ran.
func Replace(ctx context.Context, home, binary string) error {
	pid, err := holder(home)
	if err != nil || pid == 0 {
		return err
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("stop Posse daemon %d: %w", pid, err)
	}
	err = waitUntil(ctx, stopTimeout, func() bool {
		pid, err := holder(home)
		return err == nil && pid == 0
	}, "the Posse daemon is still running")
	if err != nil || binary == "" {
		return err
	}
	return Start(ctx, home, binary)
}

func waitUntil(ctx context.Context, limit time.Duration, done func() bool, failure string) error {
	deadline := time.Now().Add(limit)
	for !done() {
		if time.Now().After(deadline) {
			return errors.New(failure)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return nil
}

func environment(parent []string, home string) []string {
	env := []string{"POSSE_HOME=" + home}
	for _, entry := range parent {
		key, _, found := strings.Cut(entry, "=")
		if !found || key == "" || key == "POSSE_HOME" || key == "PWD" || strings.HasPrefix(key, "POSSE_TASK") || strings.HasPrefix(key, "POSSE_INTENT_") || strings.HasPrefix(key, "HERDR_PLUGIN_") || strings.HasPrefix(key, "GIT_") {
			continue
		}
		switch key {
		case "POSSE_WORKER_HOME", "HERDR_PANE_ID", "HERDR_WORKSPACE_ID", "HERDR_TAB_ID":
			continue
		}
		env = append(env, entry)
	}
	return env
}

// Run calls pass once per Interval, and at once with requested set when
// RequestPass asks, until pass reports that no Project is up or ctx ends. A
// changed file ends the loop with an error so systemd restarts the unit.
func Run(ctx context.Context, home string, changed func() bool, pass func(ctx context.Context, requested bool) (bool, error), logf func(string, ...any)) error {
	request := filepath.Join(home, passRequest)
	served := readToken(filepath.Join(home, passDone))
	var next time.Time
	for !changed() {
		token := readToken(request)
		if token == served && time.Now().Before(next) {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(100 * time.Millisecond):
				continue
			}
		}
		up, err := pass(ctx, token != served)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			logf("daemon pass failed: %v", err)
		}
		if token != served {
			if err := os.WriteFile(filepath.Join(home, passDone), []byte(token+"\n"), 0o600); err != nil {
				logf("record daemon pass: %v", err)
			}
			served = token
		}
		if !up {
			return nil
		}
		next = time.Now().Add(Interval)
	}
	return errors.New("posse executable or database was replaced")
}

func readToken(path string) string {
	contents, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(contents))
}

// RequestPass asks the running daemon of home for one whole pass and waits
// until a pass that started after the request ends.
func RequestPass(ctx context.Context, home string, limit time.Duration) error {
	if Running(home) == 0 {
		return errors.New("no Posse daemon is running")
	}
	token := strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := os.WriteFile(filepath.Join(home, passRequest), []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	done := func() bool { return readToken(filepath.Join(home, passDone)) == token }
	if err := waitUntil(ctx, limit, func() bool { return done() || Running(home) == 0 }, "the Posse daemon did not finish a pass"); err != nil {
		return err
	}
	if !done() {
		return errors.New("the Posse daemon exited before it finished a pass")
	}
	return nil
}
