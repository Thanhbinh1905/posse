package app

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
)

// up offers a release before upCore can register a Project or start a Lead.
// An existing Agent's turn is never allowed to install from inside its pane.
func (s *Service) up(ctx *axi.Context, args []string) error {
	parsed, err := parseUpArgs(args)
	if err != nil {
		return err
	}
	if len(parsed.Positionals) > 0 {
		return axi.Usage("up does not take positional arguments")
	}
	if parsed.Setup {
		return s.setUpLead(ctx, parsed)
	}
	if parsed.Reopened || s.herdrContext == nil || !s.herdrContext() {
		return s.upCore(ctx, parsed)
	}
	checkCtx, cancel := context.WithTimeout(ctx.Context, time.Second)
	defer cancel()
	if err := s.refreshUpdateCache(checkCtx); err != nil {
		fmt.Fprintln(ctx.ErrOut, "Could not check for a Posse update:", err)
	}
	known, updateErr := s.offerUpUpdate(ctx, args)
	if updateErr != nil && !known {
		return updateErr
	}
	if updateErr != nil {
		fmt.Fprintln(ctx.ErrOut, updateErr)
		if failure, ok := errors.AsType[*axi.Error](updateErr); ok {
			fmt.Fprintln(ctx.ErrOut, failure.Code+":", strings.Join(failure.Help, "\n"))
		}
	}
	err = s.upCore(ctx, parsed)
	if !known || updateErr != nil {
		return err
	}
	if err == nil {
		_, _ = fmt.Fprintln(ctx.ErrOut, "A newer posse release is available. "+updateInstallHelp+".")
		return nil
	}
	if structured, ok := errors.AsType[*axi.Error](err); ok {
		updated := *structured
		updated.Help = append(append([]string(nil), structured.Help...), updateInstallHelp)
		return &updated
	}
	return err
}

func (s *Service) offerUpUpdate(ctx *axi.Context, args []string) (bool, error) {
	cache, known := s.readUpdateCache()
	release := cache.Release
	devBuild := s.currentVersion() == "dev"
	if !known || (!devBuild && !newerVersion(s.currentVersion(), release.Tag)) || cache.Declined == release.Tag {
		return false, nil
	}
	home, err := s.homePath()
	if err != nil {
		return true, err
	}
	if err := s.requireUserUpdateCaller(ctx.Context, home); ctx.JSON || err != nil {
		return !cli.Is(err, "migration_failed") && !devBuild, nil
	}
	if devBuild {
		if s.updateConfirm == nil && (!isatty.IsTerminal(os.Stdin.Fd()) || !isatty.IsTerminal(os.Stdout.Fd())) {
			return false, nil
		}
		compareCtx, cancel := context.WithTimeout(ctx.Context, time.Second)
		status, err := s.compareReleaseToBuild(compareCtx, release.Tag)
		cancel()
		if err != nil || status != "identical" && status != "ahead" {
			return false, nil
		}
	}
	confirm := s.updateConfirm
	if confirm == nil {
		confirm = terminalUpdateConfirm
	}
	question := fmt.Sprintf("Posse %s is available (you have %s).\n  https://github.com/Thanhbinh1905/posse/releases/tag/%s\nUpdate now, then open the Lead?", release.Tag, s.currentVersion(), release.Tag)
	yes, interactive, err := confirm(ctx.ErrOut, question)
	if err != nil {
		return true, err
	}
	if !interactive || !yes {
		if interactive {
			cache.Declined = release.Tag
			if err := writeUpdateCache(home, cache); err != nil {
				return true, err
			}
		}
		return true, nil
	}
	var installed updateInstallResult
	if err := s.installRelease(ctx.Context, release, &installed); err != nil {
		return installed.binary == "", err
	}
	reexec := s.reexecUpdate
	if reexec == nil {
		reexec = syscall.Exec
	}
	// Exec retains the shell's cwd, stdio, and environment. Keep the original
	// arguments verbatim, including --yes (which never consented to this update).
	argv := append([]string{installed.binary, "up"}, args...)
	if err := reexec(installed.binary, argv, os.Environ()); err != nil {
		return false, fmt.Errorf("re-exec updated posse: %w", err)
	}
	return false, cli.Fail("update_failed", "updated posse unexpectedly returned without starting up")
}

func terminalUpdateConfirm(out io.Writer, question string) (bool, bool, error) {
	if !isatty.IsTerminal(os.Stdin.Fd()) || !isatty.IsTerminal(os.Stdout.Fd()) {
		return false, false, nil
	}
	if _, err := fmt.Fprint(out, question+" [Y/n] "); err != nil {
		return false, true, err
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err == io.EOF {
		return false, false, nil
	}
	if err != nil {
		return false, true, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "" || answer == "y" || answer == "yes", true, nil
}
