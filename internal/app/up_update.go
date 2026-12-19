package app

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/mattn/go-isatty"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
)

// up offers a release before upCore can register a Project or start a Lead.
// An existing Agent's turn is never allowed to install from inside its pane.
func (s *Service) up(ctx *axi.Context, args []string) error {
	if len(args) == 1 && args[0] == "--instructions" {
		return s.leadInstructions(ctx)
	}
	parsed, err := parseUpArgs(args)
	if err != nil {
		return err
	}
	if len(parsed.Positionals) > 0 {
		return axi.Usage("up does not take positional arguments")
	}
	if s.herdrContext == nil || !s.herdrContext() {
		return s.upAndStartDaemon(ctx, parsed)
	}
	known, err := s.offerUpUpdate(ctx, args)
	if err != nil {
		return err
	}
	err = retryBusy(ctx.Context, commandContentionAttempts, commandContentionDelay, func() error {
		return s.upAndStartDaemon(ctx, parsed)
	})
	if err == nil && !systemdUserManagerReachable(ctx.Context) {
		_, _ = fmt.Fprintln(ctx.ErrOut, taskScopeDegradedNotice)
	}
	if !known {
		return err
	}
	if err == nil {
		_, _ = fmt.Fprintln(ctx.ErrOut, "A newer posse release is available. "+updateInstallHelp+".")
		return nil
	}
	var structured *axi.Error
	if errors.As(err, &structured) {
		updated := *structured
		updated.Help = append(append([]string(nil), structured.Help...), updateInstallHelp)
		return &updated
	}
	return err
}

func (s *Service) upAndStartDaemon(ctx *axi.Context, args upArgs) error {
	upErr := s.upCore(ctx, args)
	var structured *axi.Error
	if upErr != nil && (!errors.As(upErr, &structured) || structured.Code != "lead_exists") {
		return upErr
	}
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := s.startDaemon(ctx.Context, db); err != nil {
		return err
	}
	return upErr
}

func (s *Service) offerUpUpdate(ctx *axi.Context, args []string) (bool, error) {
	if s.currentVersion() == "dev" {
		return false, nil
	}
	release, known := s.readCachedRelease()
	if !known || !newerVersion(s.currentVersion(), release.Tag) {
		return false, nil
	}
	home, err := s.homePath()
	if err != nil {
		return true, err
	}
	if ctx.JSON || s.requireUserUpdateCaller(ctx.Context, home) != nil {
		return true, nil
	}
	confirm := s.updateConfirm
	if confirm == nil {
		confirm = terminalUpdateConfirm
	}
	summary := clipRunes(strings.Join(strings.Fields(release.Body), " "), 240)
	question := fmt.Sprintf("Posse %s is available (current %s). %s\nUpdate before starting the Lead?", release.Tag, s.currentVersion(), summary)
	yes, interactive, err := confirm(ctx.ErrOut, question)
	if err != nil {
		return true, err
	}
	if !interactive || !yes {
		return true, nil
	}
	var installed updateInstallResult
	if err := s.installRelease(ctx.Context, release, false, &installed); err != nil {
		return true, err
	}
	reexec := s.reexecUpdate
	if reexec == nil {
		reexec = syscall.Exec
	}
	// Exec retains the shell's cwd, stdio, and environment. Keep the original
	// arguments verbatim, including --yes (which never consented to this update).
	argv := append([]string{installed.binary, "up"}, args...)
	if err := reexec(installed.binary, argv, os.Environ()); err != nil {
		return true, fmt.Errorf("re-exec updated posse: %w", err)
	}
	return true, cli.Fail("update_failed", "updated posse unexpectedly returned without starting up")
}

func terminalUpdateConfirm(out io.Writer, question string) (bool, bool, error) {
	if !isatty.IsTerminal(os.Stdin.Fd()) || !isatty.IsTerminal(os.Stdout.Fd()) {
		return false, false, nil
	}
	if _, err := fmt.Fprint(out, question+" [y/N] "); err != nil {
		return false, true, err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && err != io.EOF {
		return false, true, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", true, nil
}
