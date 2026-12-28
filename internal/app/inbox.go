package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"golang.org/x/sys/unix"
)

// inboxFallbackAfter is how long a Notice stays unclaimed before the daemon
// types the fallback prompt into an idle, unfocused Lead pane.
const inboxFallbackAfter = 30 * time.Second

const inboxPollInterval = 250 * time.Millisecond

// inbox is `posse inbox [--wait]`: it claims every unclaimed Notice of the
// Project and prints the batch. Without --wait the output enters the Lead's
// conversation as the command's result, so the batch counts as seen at once.
func (s *Service) inbox(ctx *axi.Context, args []string) error {
	parsed, err := parseArgs("inbox", args, map[string]flagSpec{"wait": {boolean: true}, "hook": {boolean: true}})
	if err != nil {
		return err
	}
	if len(parsed.Positionals) != 0 {
		return axi.Usage("inbox does not take positional arguments")
	}
	// --hook waits as a Claude Code asyncRewake hook, where exit 2 wakes the Lead with the output.
	hook, parent := parsed.Bool("hook"), os.Getppid()
	wait := hook || parsed.Bool("wait")
	stopped := make(chan os.Signal, 1)
	if wait {
		// Notify would re-enable a signal that nohup or a shell's & set to ignored.
		for _, stop := range []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP} {
			if !signal.Ignored(stop) {
				signal.Notify(stopped, stop)
			}
		}
		defer signal.Stop(stopped)
	}
	db, home, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	databaseChanged := watchFile(db.Path)
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if err := s.requireLead(ctx.Context, db, project); err != nil {
		// A new agent's SessionStart hook runs before it becomes the Lead; its
		// Stop hook starts the waiter again.
		if hook && cli.Is(err, "lead_only") {
			return nil
		}
		return err
	}
	if hook {
		lock, err := acquireFileLockWithin(ctx.Context, filepath.Join(home, "projects", project.Name, "inbox-hook.lock"), 0)
		if errors.Is(err, store.ErrBusy) {
			return nil
		} else if err != nil {
			return err
		}
		defer lock.Close()
	}
	for {
		// A killed Claude Code cannot receive what its orphaned hook claims.
		if hook && os.Getppid() != parent {
			return nil
		}
		if wait && databaseChanged() {
			return cli.Fail("database_changed", "posse.db was replaced", "Run `posse inbox --wait` again").WithRetry(true)
		}
		notices, err := db.ClaimInbox(ctx.Context, project.ID, "lead", !wait)
		if err != nil && !store.IsBusy(err) {
			return err
		}
		if len(notices) > 0 || !wait && err == nil {
			result := axi.Object{{Key: "project", Value: project.Name}, {Key: "notices", Value: noticeRows(ctx.Context, db, notices)}}
			if !wait && len(notices) == 0 {
				previous, readAt, err := db.LastReadInbox(ctx.Context, project.ID)
				if err != nil {
					return err
				}
				if len(previous) > 0 {
					result = append(result, axi.Field{Key: "already_read_at", Value: time.UnixMilli(readAt).UTC().Format(time.RFC3339)})
					result = append(result, axi.Field{Key: "already_read", Value: noticeRows(ctx.Context, db, previous)})
				}
			}
			err = ctx.Print(append(result, axi.Field{Key: "help", Value: []any{
				"Handle each Notice and tell the User the outcome",
				"Run `posse status <task>` for Task details",
			}}))
			if hook && err == nil {
				return &axi.Error{ExitCode: 2, Reported: true}
			}
			return err
		}
		if current, err := db.ProjectByID(ctx.Context, project.ID); err == nil && !projectUp(current) {
			return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "notices", Value: []any{}}, {Key: "state", Value: "project_down"}})
		}
		// Checked only between claims, so a claimed batch is always printed.
		select {
		case <-ctx.Context.Done():
			return ctx.Context.Err()
		case received := <-stopped:
			return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "notices", Value: []any{}}, {Key: "state", Value: "waiter stopped: received " + unix.SignalName(received.(syscall.Signal))}, {Key: "help", Value: []any{
				"Run `posse inbox --wait` again unless you stopped it on purpose",
			}}})
		case <-time.After(inboxPollInterval):
		}
	}
}

// wakeLead runs each daemon tick for a Project that is up. Claude Code, Pi
// and OpenCode Leads claim their own Notices through `posse inbox --wait`;
// the daemon claims a Codex Lead's Notices and queues them into its thread.
// Any Lead that leaves Notices unclaimed gets one typed prompt per batch.
func (s *Service) wakeLead(ctx context.Context, db *store.DB, project store.Project, state *watchPassState) (wakeErr error) {
	count, newest, oldest, err := db.UnclaimedInbox(ctx, project.ID)
	if err != nil || count == 0 {
		return err
	}
	lead, err := db.ProjectLeadAgent(ctx, project.ID)
	if err != nil {
		return err
	}
	session := ""
	if lead.Kind == "codex" && s.leadNoticeDelivery(project, "codex") == config.NoticeDeliveryCodexQueue {
		if session, err = db.LeadSession(ctx, project.ID, "codex"); err != nil {
			return err
		}
		if session == "" {
			session = lead.Session
		}
	}
	if session != "" {
		notices, err := db.ClaimInbox(ctx, project.ID, "codex:"+session, false)
		if err != nil || len(notices) == 0 {
			return err
		}
		batch, err := axi.Encode(axi.Object{{Key: "project", Value: project.Name}, {Key: "notices", Value: noticeRows(ctx, db, notices)}})
		if err == nil {
			err = queueCodexPrompt(ctx, project.Root, session, "[posse] Notices:\n"+batch)
		}
		if err == nil {
			return nil
		}
		err = errors.Join(err, db.ReleaseInbox(ctx, project.ID, "lead"))
		defer func() { wakeErr = errors.Join(err, wakeErr) }()
	}
	if newest <= state.promptedThrough || time.Since(time.UnixMilli(oldest)) < inboxFallbackAfter || project.LeadPaneID == "" {
		return nil
	}
	if idle, err := db.LeadIdle(ctx, project.ID); err != nil || !idle {
		return err
	}
	if s.leadPaneIsShell(ctx, project.LeadPaneID) {
		return nil
	}
	if err := s.safePrompt(ctx, project.LeadPaneID, fmt.Sprintf("[posse] %d items: run posse inbox", count)); err != nil {
		if cli.Is(err, "pane_focused") {
			return nil
		}
		return err
	}
	state.promptedThrough = newest
	return nil
}
