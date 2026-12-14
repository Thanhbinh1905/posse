package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execgroup"
	"github.com/thanhbinh1905/posse/internal/store"
)

func (s *Service) recordWatchMaintenanceFailure(ctx context.Context, db *store.DB, project store.Project, cause error) error {
	if store.IsOnlyBusy(cause) {
		return nil
	}
	summary := "Watch maintenance failed (retryable): " + truncate(normalizeCommandError(cause).Error(), 200)
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notices WHERE project_id=? AND kind='pr_watch_failing' AND summary=? AND acked_at IS NULL)`, project.ID, summary).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "pr_watch_failing", Summary: summary, DataJSON: `{}`}); err != nil {
		return err
	}
	return s.regenerateProjects(ctx, db)
}

const (
	memberPRPollPhase       = "pr_poll"
	memberCheckoutSyncPhase = "checkout_sync"
)

func (s *Service) deliverQueuedMessagesAfterPRPoll(ctx context.Context, db *store.DB, project store.Project) error {
	if s.Herdr == nil {
		return nil
	}
	queued, err := db.HasQueuedMessages(ctx, project.ID)
	if err != nil || !queued {
		return err
	}
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return fmt.Errorf("worker instruction delivery snapshot: %w", err)
	}
	if err := s.deliverQueuedMessages(ctx, db, project, snapshot); err != nil {
		return fmt.Errorf("worker instruction delivery after PR polling: %w", err)
	}
	return nil
}

func (s *Service) recordMemberWatchFailure(ctx context.Context, db *store.DB, project store.Project, repo, phase string, cause error) error {
	failure := truncate(normalizeCommandError(cause).Error(), 240)
	writeErr := db.RecordMemberWatchError(ctx, project.ID, repo, phase, failure, time.Now().UnixMilli())
	if store.IsOnlyBusy(cause) {
		return writeErr
	}
	noticeErr := s.recordWatchMaintenanceFailure(ctx, db, project, fmt.Errorf("member %s %s: %w", repo, phase, cause))
	return errors.Join(writeErr, noticeErr)
}

func (s *Service) startWorkspacePRPolls(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	now := time.Now()
	projectClaim, err := db.ClaimPRPoll(ctx, project.ID, now, parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute), false)
	if err != nil || projectClaim == "" {
		return err
	}
	defer releaseProjectPRPollWithRetry(db, project.ID, projectClaim)
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return err
	}
	interval := parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute)
	var failures []error
	for _, target := range targets {
		repo := target.Name
		key := fmt.Sprintf("pr:%d:%s", project.ID, repo)
		memberCtx, started := s.beginMaintenanceContext(key, ctx)
		if !started {
			continue
		}
		token, err := db.ClaimMemberPRPoll(memberCtx, project.ID, repo, now, interval, false)
		if err != nil {
			s.endMaintenance(key)
			if errors.Is(err, context.Canceled) {
				continue
			}
			memberErr := fmt.Errorf("member %s PR polling claim: %w", repo, err)
			_ = db.RecordMemberWatchError(context.Background(), project.ID, repo, memberPRPollPhase, truncate(normalizeCommandError(memberErr).Error(), 240), now.UnixMilli())
			failures = append(failures, memberErr)
			continue
		}
		if token == "" {
			s.endMaintenance(key)
			continue
		}
		go func(repo, key, token string, memberCtx context.Context) {
			defer s.endMaintenance(key)
			mergedMember := false
			onMerged := func() {
				mergedMember = true
				s.startMergedMemberSync(ctx, db, project, repo)
			}
			pollErr := s.pollWorkspacePullRequestsForRepo(memberCtx, db, project, cfg, false, onMerged, repo, false, false, token)
			if deliveryErr := s.deliverQueuedMessagesAfterPRPoll(memberCtx, db, project); deliveryErr != nil {
				pollErr = errors.Join(pollErr, deliveryErr)
			}
			if decisionErr := s.raiseNoticeDecisions(memberCtx, db, project); decisionErr != nil {
				pollErr = errors.Join(pollErr, fmt.Errorf("PR watch Decisions: %w", decisionErr))
			}
			if mergedMember {
				s.startMergedTaskTeardown(ctx, db, project, cfg)
			}
			if pollErr != nil && !errors.Is(pollErr, context.Canceled) {
				_ = s.recordMemberWatchFailure(context.Background(), db, project, repo, "PR polling", pollErr)
			}
		}(repo, key, token, memberCtx)
	}
	return errors.Join(failures...)
}

func (s *Service) startWorkspaceCheckoutSync(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) error {
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return err
	}
	now := time.Now()
	interval := parseDurationOr(cfg.Defaults.PRPoll, 2*time.Minute)
	var failures []error
	for _, target := range targets {
		state, err := db.ProjectRepoWatchState(ctx, project.ID, target.Name)
		if err != nil {
			memberErr := fmt.Errorf("member %s checkout sync state: %w", target.Name, err)
			_ = db.RecordMemberWatchError(context.Background(), project.ID, target.Name, memberCheckoutSyncPhase, truncate(normalizeCommandError(memberErr).Error(), 240), now.UnixMilli())
			failures = append(failures, memberErr)
			continue
		}
		if !store.ProjectWatchInterval(state.CheckoutCheckedAt, interval, now) {
			continue
		}
		target := target
		key := workspaceCheckoutMaintenanceKey(project.ID, target.Name)
		memberCtx, started := s.beginMaintenanceContext(key, ctx)
		if !started {
			continue
		}
		go func() {
			defer s.endMaintenance(key)
			result, syncErr := s.syncRepository(memberCtx, db, project, target, now, false)
			if syncErr == nil && result.Status != "skipped" {
				reason := result.Reason
				if reason == "" && result.Err != nil {
					reason = truncate(strings.TrimSpace(result.Err.Error()), 240)
				}
				syncErr = db.RecordRepoCheckout(memberCtx, project.ID, target.Name, now.UnixMilli(), result.Status, reason)
			}
			if syncErr == nil && result.Status != "skipped" {
				syncErr = db.RecordCheckoutAttempt(memberCtx, project.ID, now.UnixMilli())
			}
			if syncErr != nil && !errors.Is(syncErr, context.Canceled) {
				_ = s.recordMemberWatchFailure(context.Background(), db, project, target.Name, "checkout sync", syncErr)
			} else if syncErr == nil && result.Err != nil && (result.Status == "fetch_failed" || result.Status == "no_origin") {
				_ = db.RecordMemberWatchError(context.Background(), project.ID, target.Name, memberCheckoutSyncPhase, truncate(normalizeCommandError(result.Err).Error(), 240), now.UnixMilli())
			} else if syncErr == nil && result.Status != "skipped" {
				_ = db.ClearMemberWatchError(context.Background(), project.ID, target.Name, memberCheckoutSyncPhase)
			}
		}()
	}
	return errors.Join(failures...)
}

func workspaceCheckoutMaintenanceKey(projectID int64, repo string) string {
	return fmt.Sprintf("checkout:%d:%s", projectID, repo)
}

func (s *Service) startMergedMemberSync(ctx context.Context, db *store.DB, project store.Project, repo string) {
	key := workspaceCheckoutMaintenanceKey(project.ID, repo)
	memberCtx, started := s.beginMaintenanceContext(key, ctx)
	if !started {
		return
	}
	go func() {
		defer s.endMaintenance(key)
		var result projectSyncResult
		target, err := projectTarget(memberCtx, db, project, repo)
		if err == nil {
			now := time.Now()
			result, err = s.syncRepository(memberCtx, db, project, target, now, true)
			if err == nil && result.Status != "skipped" {
				reason := result.Reason
				if reason == "" && result.Err != nil {
					reason = truncate(strings.TrimSpace(result.Err.Error()), 240)
				}
				err = db.RecordRepoCheckout(memberCtx, project.ID, repo, now.UnixMilli(), result.Status, reason)
			}
		}
		if err == nil && result.Status != "skipped" {
			err = db.RecordCheckoutAttempt(memberCtx, project.ID, time.Now().UnixMilli())
		}
		if err != nil && !store.IsBusy(err) && !errors.Is(err, context.Canceled) {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("member %s merged checkout sync: %w", repo, err))
		}
	}()
}

func (s *Service) startMergedTaskTeardown(ctx context.Context, db *store.DB, project store.Project, cfg config.Config) {
	key := fmt.Sprintf("teardown:%d", project.ID)
	maintenanceCtx, started := s.beginMaintenanceContext(key, ctx)
	if !started {
		return
	}
	go func() {
		defer s.endMaintenance(key)
		if err := s.autoTeardownMergedTasks(maintenanceCtx, db, project, cfg); err != nil && !store.IsBusy(err) && !errors.Is(err, context.Canceled) {
			_ = s.recordWatchMaintenanceFailure(context.Background(), db, project, fmt.Errorf("merged Task Teardown: %w", err))
		}
	}()
}

func (s *Service) maintainProjectWatch(ctx context.Context, db *store.DB, project store.Project) error {
	if ctx.Err() == nil {
		if err := db.PersistStaleSnapshots(ctx, project.ID); err != nil {
			return fmt.Errorf("refresh stale snapshots: %w", err)
		}
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	s.startHomeMaintenance(ctx, db, project, home, duration(cfg.Retention.TaskArtifacts))
	defer func() {
		// Detached goroutines stop once ctx is done; wait so none writes under
		// the posse home after the caller has torn it down.
		if ctx.Err() != nil {
			s.waitForWatchMaintenance(4 * time.Second)
		}
	}()
	if project.IsWorkspace() {
		var failures []error
		if err := s.autoTeardownMergedTasks(ctx, db, project, cfg); err != nil {
			failures = append(failures, fmt.Errorf("merged Task Teardown: %w", err))
		}
		if err := s.startWorkspacePRPolls(ctx, db, project, cfg); err != nil {
			failures = append(failures, fmt.Errorf("PR polling: %w", err))
		}
		if err := s.startWorkspaceCheckoutSync(ctx, db, project, cfg); err != nil {
			failures = append(failures, fmt.Errorf("checkout sync: %w", err))
		}
		_, _ = s.availableUpdate(ctx, db, &project)
		return errors.Join(failures...)
	}
	var failures []error
	mergedTasks := make(chan struct{}, 1)
	pollResult := make(chan error, 1)
	go func() {
		pollResult <- s.pollProjectPullRequestsWithMergedCallback(ctx, db, project, cfg, false, func() {
			select {
			case mergedTasks <- struct{}{}:
			default:
			}
		})
	}()
	checkoutResult := make(chan error, 1)
	go func() {
		_, err := s.syncProjectRoot(ctx, db, project, cfg, false)
		if err != nil {
			err = fmt.Errorf("checkout sync: %w", err)
		}
		checkoutResult <- err
	}()
	runTeardown := func() {
		if err := s.autoTeardownMergedTasks(ctx, db, project, cfg); err != nil {
			failures = append(failures, fmt.Errorf("merged Task Teardown: %w", err))
		}
	}
	runTeardown()
	pollPending, checkoutPending := true, true
	for pollPending || checkoutPending {
		select {
		case <-mergedTasks:
			runTeardown()
		case err := <-pollResult:
			pollPending = false
			pollResult = nil
			if err != nil {
				failures = append(failures, fmt.Errorf("PR polling: %w", err))
			}
			if deliveryErr := s.deliverQueuedMessagesAfterPRPoll(ctx, db, project); deliveryErr != nil {
				failures = append(failures, deliveryErr)
			}
		case err := <-checkoutResult:
			checkoutPending = false
			checkoutResult = nil
			if err != nil {
				failures = append(failures, err)
			}
		}
	}
	select {
	case <-mergedTasks:
		runTeardown()
	default:
	}
	if s.Herdr != nil {
		// A Teardown still running after the bounded wait is routine after a
		// merge; the next poll observes its outcome, so it is not a failure.
		if err := waitForActiveTeardowns(ctx, db, project.ID); err != nil && !isTeardownInProgress(err) {
			failures = append(failures, fmt.Errorf("active Task Teardown: %w", err))
		}
	}
	if err := s.raiseNoticeDecisions(ctx, db, project); err != nil {
		failures = append(failures, fmt.Errorf("PR watch Decisions: %w", err))
	}
	_, _ = s.availableUpdate(ctx, db, &project)
	return errors.Join(failures...)
}

func (s *Service) projectShow(ctx *axi.Context, args []string) error {
	if len(args) > 1 {
		return axi.Usage("project show takes at most one Project name")
	}
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	var project store.Project
	if len(args) == 1 {
		project, err = s.projectByName(ctx.Context, db, args[0])
	} else {
		project, err = s.projectForCWD(ctx.Context, db)
	}
	if err != nil {
		return err
	}
	var cfg config.Config
	if project.IsWorkspace() {
		cfg, err = s.prepareProjectObservation(store.WithDeferrableWrites(ctx.Context), db, project)
	} else {
		cfg, err = s.prepareProjectInspection(store.WithDeferrableWrites(ctx.Context), db, project)
	}
	err = deferObservationContention(ctx, err, "Project observations were deferred; showing the last recorded state.")
	if err != nil {
		return err
	}
	if project.IsWorkspace() {
		repos, err := s.projectRepoRows(ctx.Context, db, project, cfg)
		if err != nil {
			return err
		}
		return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "kind", Value: project.Kind}, {Key: "root", Value: project.Root}, {Key: "status", Value: project.Status}, {Key: "capabilities", Value: projectCapabilities(project.Kind)}, {Key: "repos", Value: repos}, {Key: "nested_repositories", Value: discoverNestedRepositories(ctx.Context, project.Root).object()}, {Key: "autonomy", Value: map[string]any{"review": defaultValue(cfg.Autonomy.Review, "ask"), "merge": defaultValue(cfg.Autonomy.Merge, "ask")}}, {Key: "lead", Value: s.leadStatus(ctx.Context, project)}, {Key: "help", Value: []any{"Run `posse config set repositories.<repo>.delivery pr --project " + project.Name + "` to change one member's delivery", "Run `posse config set repositories.<repo>.target_branch <branch> --project " + project.Name + "` to set one member's PR/MR target", "Run `posse project scan` after adding or removing a member repository"}}})
	}
	if project.IsDirectory() {
		return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "kind", Value: project.Kind}, {Key: "root", Value: project.Root}, {Key: "status", Value: project.Status}, {Key: "capabilities", Value: projectCapabilities(project.Kind)}, {Key: "nested_repositories", Value: discoverNestedRepositories(ctx.Context, project.Root).object()}, {Key: "autonomy", Value: map[string]any{"review": defaultValue(cfg.Autonomy.Review, "ask"), "merge": defaultValue(cfg.Autonomy.Merge, "ask")}}, {Key: "lead", Value: s.leadStatus(ctx.Context, project)}, {Key: "help", Value: []any{"This Directory Project supports exploration and planning only; Posse runs no Tasks here", "After explicit User approval, run `posse project init --user-approved \"<User's words>\"` to enable Tasks, or add repositories inside it and run `posse project scan`"}}})
	}
	targetBranch, _ := configTargetBranch(cfg, "", project.DefaultBranch)
	return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "root", Value: project.Root}, {Key: "default_branch", Value: project.DefaultBranch}, {Key: "target_branch", Value: targetBranch}, {Key: "status", Value: project.Status}, {Key: "capabilities", Value: projectCapabilities(project.Kind)}, {Key: "delivery", Value: projectMergeMode(ctx.Context, project, cfg)}, {Key: "autonomy", Value: map[string]any{"review": defaultValue(cfg.Autonomy.Review, "ask"), "merge": defaultValue(cfg.Autonomy.Merge, "ask")}}, {Key: "lead", Value: s.leadStatus(ctx.Context, project)}, {Key: "help", Value: []any{"Run `posse config set defaults.delivery \"local\" --project " + project.Name + "` to update Project settings", "Run `posse config set defaults.target_branch <branch> --project " + project.Name + "` to change the PR/MR target"}}})
}

func (s *Service) projectMove(ctx *axi.Context, args []string) error {
	if len(args) != 2 {
		return axi.Usage("project move requires <name> <new-root>")
	}
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectByName(ctx.Context, db, args[0])
	if err != nil {
		return err
	}
	if err := s.requireLead(ctx.Context, db, project); err != nil {
		return err
	}
	newRoot, err := resolveProjectPath(args[1])
	if err != nil {
		return axi.Failure("project_move_invalid", "new Project path does not exist", false, err.Error())
	}
	if existing, lookupErr := db.ProjectByRoot(ctx.Context, newRoot); lookupErr == nil && existing.ID != project.ID {
		return axi.Failure("project_root_taken", "another Project already uses the new root", false)
	}
	if project.IsWorkspace() {
		if _, err := gitTop(ctx.Context, newRoot); err == nil {
			return axi.Failure("project_move_invalid", "a workspace Project root cannot be inside a Git repository", false, "Pass the workspace folder that holds the member repositories")
		}
		if err := db.MoveProject(ctx.Context, project.ID, newRoot, ""); err != nil {
			return err
		}
		project.Root = newRoot
		result, err := s.rescanWorkspace(ctx.Context, db, project)
		if err != nil {
			return err
		}
		if err := s.regenerateProjects(ctx.Context, db); err != nil {
			return err
		}
		return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "root", Value: newRoot}, {Key: "added", Value: result.Added}, {Key: "missing", Value: result.Missing}, {Key: "help", Value: []any{"Run `posse project show` to inspect its members"}}})
	}
	actualRoot, err := gitTop(ctx.Context, newRoot)
	if err != nil || actualRoot != newRoot {
		return axi.Failure("project_move_invalid", "new path must be the top-level Git checkout", false, "Pass the repository root")
	}
	branch, err := defaultBranch(ctx.Context, newRoot)
	if err != nil {
		return err
	}
	if err := db.MoveProject(ctx.Context, project.ID, newRoot, branch); err != nil {
		return err
	}
	if err := s.regenerateProjects(ctx.Context, db); err != nil {
		return err
	}
	return ctx.Print(axi.Object{{Key: "project", Value: project.Name}, {Key: "root", Value: newRoot}, {Key: "default_branch", Value: branch}, {Key: "help", Value: []any{"Run `posse` from the moved checkout to inspect the Project"}}})
}

func (s *Service) regenerateProjects(ctx context.Context, db *store.DB) error {
	home, err := s.homePath()
	if err != nil || store.ConfinedHome(home) {
		return err
	}
	projects, err := db.Projects(ctx)
	if err != nil {
		return err
	}
	var out strings.Builder
	out.WriteString("<!-- generated by posse; edit config.toml instead -->\n\n")
	for _, project := range projects {
		out.WriteString("## " + project.Name + "\n\n")
		if _, err := os.Stat(project.Root); err != nil {
			fmt.Fprintf(&out, "- Error: Project path is unavailable: %s\n\n", project.Root)
			continue
		}
		cfg, err := config.Load(home, project.Name)
		if err != nil {
			fmt.Fprintf(&out, "- Error: %s\n\n", err)
			continue
		}
		tasks, err := db.OpenTaskSummaries(ctx, project.ID)
		if err != nil {
			fmt.Fprintf(&out, "- Error: %s\n\n", err)
			continue
		}
		openNotices, err := db.OpenNoticeCount(ctx, project.ID)
		if err != nil {
			fmt.Fprintf(&out, "- Error: %s\n\n", err)
			continue
		}
		fmt.Fprintf(&out, "- Path: `%s`\n- Kind: %s\n- Merge Mode: %s\n- Autonomy: review=%s merge=%s\n- Lead: %s\n", project.Root, project.Kind, projectMergeMode(ctx, project, cfg), defaultValue(cfg.Autonomy.Review, "ask"), defaultValue(cfg.Autonomy.Merge, "ask"), s.leadStatus(ctx, project))
		if project.IsDirectory() {
			out.WriteString("- Admission: Directory Project without Git; exploration and planning only, no Tasks\n")
		}
		if len(tasks) == 0 {
			out.WriteString("- Open Tasks: none\n")
		} else {
			out.WriteString("- Open Tasks:\n")
			for _, task := range tasks {
				fmt.Fprintf(&out, "  - %s/%s (%s) [%s] %s\n", project.Name, taskIDString(task.Seq), taskDisplayName(task), task.State, task.Title)
			}
		}
		if openNotices == 0 {
			out.WriteString("- Open Notices: none\n")
		} else {
			fmt.Fprintf(&out, "- Open Notices: %d\n", openNotices)
		}
		fmt.Fprintf(&out, "- Last activity: %s\n\n", time.UnixMilli(project.LastActivityAt).Local().Format(time.RFC3339))
	}
	return writeFile(filepath.Join(home, "projects.md"), []byte(out.String()))
}

func jsonRaw(data []byte) any {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return string(data)
	}
	return value
}

func commandOutput(ctx context.Context, cwd string, command string) (string, error) {
	process := execgroup.CommandContext(ctx, "/bin/sh", "-c", command)
	process.Dir = cwd
	output, err := process.CombinedOutput()
	if ctx.Err() != nil {
		return string(output), ctx.Err()
	}
	return string(output), err
}
