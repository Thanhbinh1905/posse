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
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/runtime"
	"github.com/thanhbinh1905/posse/internal/sessionref"
	"github.com/thanhbinh1905/posse/internal/store"
)

const delayedNoticeAlertAfter = time.Minute

type pluginEvent struct {
	Event string         `json:"event"`
	Data  map[string]any `json:"data"`
}

func (s *Service) ingest(ctx *axi.Context, args []string) error {
	if len(args) != 0 {
		return axi.Usage("_ingest does not take arguments")
	}
	if err := s.ingestEvent(ctx.Context); err != nil {
		if db, _, dbErr := s.openDB(); dbErr == nil {
			_ = db.AddEvent(context.Background(), "posse.ingest.error", os.Getenv("HERDR_PANE_ID"), marshalJSON(map[string]string{"error": err.Error()}), currentTime())
			_ = db.Close()
		}
		return ctx.Print(axi.Object{{Key: "ingested", Value: false}, {Key: "error", Value: err.Error()}, {Key: "help", Value: []any{"Run `posse doctor` to inspect Herdr and plugin setup"}}})
	}
	return ctx.Print(axi.Object{{Key: "ingested", Value: true}, {Key: "help", Value: []any{"Return control to Herdr after event processing"}}})
}

func (s *Service) RunIngest(args []string) int {
	ctx := &axi.Context{Context: context.Background(), Out: os.Stdout, ErrOut: os.Stderr}
	if err := s.ingest(ctx, args); err != nil {
		return 0
	}
	return 0
}

func (s *Service) ingestEvent(ctx context.Context) error {
	raw := os.Getenv("HERDR_PLUGIN_EVENT_JSON")
	var event pluginEvent
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			return fmt.Errorf("decode Herdr plugin event: %w", err)
		}
	}
	if event.Event == "" {
		event.Event = os.Getenv("HERDR_PLUGIN_EVENT")
	}
	if event.Event == "" {
		return fmt.Errorf("missing Herdr plugin event")
	}
	paneID := valueString(event.Data, "pane_id")
	if paneID == "" {
		paneID = os.Getenv("HERDR_PANE_ID")
	}
	db, _, err := s.openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.AddEvent(ctx, event.Event, paneID, raw, currentTime()); err != nil {
		return err
	}
	if err := db.ReleaseExpiredDeliveryClaims(ctx, currentTime()-deliveryClaimTimeout.Milliseconds()); err != nil {
		return err
	}
	projects, worker, err := s.ingestProjects(ctx, db, event, paneID)
	if err != nil || len(projects) == 0 {
		return err
	}
	focusEvent := eventIs(event.Event, "pane.focused")
	var failures []error
	for _, project := range projects {
		home, err := s.homePath()
		if err != nil {
			if focusEvent {
				failures = append(failures, err)
				continue
			}
			return err
		}
		watchState, stateErr := db.WatchRuntime(ctx, project.ID)
		if stateErr != nil {
			fmt.Fprintf(os.Stderr, "Watch supervision for %s failed: %v\n", project.Name, stateErr)
		} else if !watchRuntimeProcessHealthy(home, project.ID, watchState) {
			watchCtx, cancelWatch := context.WithTimeout(ctx, watchRuntimeRepairBudget)
			if err := s.ensureWatchRuntime(watchCtx, db, home, project); err != nil {
				fmt.Fprintf(os.Stderr, "Watch supervision for %s failed: %v\n", project.Name, err)
			}
			cancelWatch()
		}
		cfg, err := config.Load(home, project.Name)
		if err != nil {
			if focusEvent {
				failures = append(failures, err)
				continue
			}
			return err
		}
		var eventNotices []store.Notice
		if worker && eventIs(event.Event, "pane.agent_status_changed") {
			status := valueString(event.Data, "agent_status")
			if status == "working" {
				task, taskErr := db.TaskByPane(ctx, paneID)
				if taskErr != nil && !store.IsNotFound(taskErr) {
					return taskErr
				}
				if taskErr == nil && task.State == store.StateWorking {
					if err := db.MarkModelErrorTurnStarted(ctx, task.ID, int64(task.Launches), currentTime()); err != nil {
						return err
					}
				}
				if taskErr == nil && (task.State == store.StateDone || task.State == store.StateMerging) && !project.IsDown() {
					server, err := db.ProjectServerStartedAt(ctx, project.ID)
					if err != nil {
						return err
					}
					resumed, err := runtime.ObserveCompletedWorkerTurnStart(ctx, db, task, paneID, server, time.Now())
					if err != nil {
						return err
					}
					if resumed != nil {
						eventNotices = append(eventNotices, *resumed)
					}
				}
			}
			if status == "idle" || status == "done" {
				paneSnapshot, snapshotErr := s.snapshot(ctx)
				if snapshotErr == nil && !project.IsDown() {
					recordedGeneration, generationErr := db.ProjectServerStartedAt(ctx, project.ID)
					if generationErr != nil {
						return generationErr
					}
					if recordedGeneration == "" || paneSnapshot.ServerStartedAt == "" || recordedGeneration == paneSnapshot.ServerStartedAt {
						task, taskErr := db.TaskByPane(ctx, paneID)
						if taskErr != nil && !store.IsNotFound(taskErr) {
							return taskErr
						}
						if taskErr == nil && task.State == store.StateWorking {
							pane, found := findAppPane(paneSnapshot.Panes, task.PaneID, task.PaneLabel)
							if found && (pane.AgentStatus == "idle" || pane.AgentStatus == "done") {
								eventNotices, err = s.handleModelErrorTurnEnd(ctx, db, project, task, pane)
								if err != nil {
									return err
								}
							}
						}
					}
				}
			}
		}
		result, err := s.reconcileProject(ctx, db, project, cfg, false)
		if errors.Is(err, errRecoveryHeld) || errors.Is(err, errRecoveryDeferred) {
			continue
		}
		if err != nil {
			if focusEvent {
				failures = append(failures, err)
				continue
			}
			return err
		}
		result.Notices = append(result.Notices, eventNotices...)
		if err := s.reconcileTaskPanes(ctx, db, project, result.Snapshot); err != nil {
			if focusEvent {
				failures = append(failures, err)
				continue
			}
			return err
		}
		if err := s.reconcileIntents(ctx, db, project, cfg, result.Snapshot); err != nil {
			if focusEvent {
				failures = append(failures, err)
				continue
			}
			return err
		}
		messageNoticeRaised, err := s.raiseExpiredMessageDeliveryNotices(ctx, db, project)
		if err != nil {
			if focusEvent {
				failures = append(failures, err)
				continue
			}
			return err
		}
		status := valueString(event.Data, "agent_status")
		if focusEvent || worker && eventIs(event.Event, "pane.agent_status_changed") && (status == "idle" || status == "done" || status == "working") {
			if err := s.deliverQueuedMessagesWithConfig(ctx, db, project, result.Snapshot, cfg); err != nil {
				if focusEvent {
					failures = append(failures, err)
					continue
				}
				return err
			}
		}
		leadIdle := paneID != "" && paneID == project.LeadPaneID && (status == "idle" || status == "done")
		if leadIdle || focusEvent || len(result.Notices) > 0 || messageNoticeRaised {
			if err := s.deliverNoticesWithSnapshot(ctx, db, project, &result.Snapshot); err != nil {
				if focusEvent {
					failures = append(failures, err)
					continue
				}
				return err
			}
		}
	}
	return errors.Join(failures...)
}

func (s *Service) ingestProjects(ctx context.Context, db *store.DB, event pluginEvent, paneID string) ([]store.Project, bool, error) {
	if event.Event == "workspace.closed" || event.Event == "workspace_closed" {
		closedID := valueString(event.Data, "workspace_id")
		projects, err := db.Projects(ctx)
		if err != nil {
			return nil, false, err
		}
		for _, project := range projects {
			if project.HerdrWorkspaceID == closedID {
				return []store.Project{project}, false, nil
			}
			tasks, err := db.LiveTasks(ctx, project.ID)
			if err != nil {
				return nil, false, err
			}
			for _, task := range tasks {
				if task.HerdrWorkspaceID == closedID {
					return []store.Project{project}, true, nil
				}
			}
		}
		return nil, false, nil
	}
	if eventIs(event.Event, "pane.focused") {
		projects, err := db.Projects(ctx)
		if err != nil {
			return nil, false, err
		}
		pending := make([]store.Project, 0, len(projects))
		for _, project := range projects {
			notices, err := db.UndeliveredNotices(ctx, project.ID)
			if err != nil {
				return nil, false, err
			}
			messages, err := db.HasQueuedMessages(ctx, project.ID)
			if err != nil {
				return nil, false, err
			}
			tasks, err := db.SpawningLaunchTasks(ctx, project.ID)
			if err != nil {
				return nil, false, err
			}
			launchPending := false
			for _, task := range tasks {
				if task.State == store.StateSpawning && task.PaneID != "" {
					launchPending = true
					break
				}
			}
			if len(notices) > 0 || messages || launchPending {
				pending = append(pending, project)
			}
		}
		return pending, false, nil
	}
	if paneID != "" {
		if task, err := db.TaskByPane(ctx, paneID); err == nil {
			project, err := db.ProjectByID(ctx, task.ProjectID)
			return []store.Project{project}, true, err
		} else if !store.IsNotFound(err) {
			return nil, false, err
		}
		if project, err := db.ProjectByLeadPane(ctx, paneID); err == nil {
			return []store.Project{project}, false, nil
		} else if !store.IsNotFound(err) {
			return nil, false, err
		}
	}
	return nil, false, nil
}

func (s *Service) deliverNotices(ctx context.Context, db *store.DB, project store.Project) error {
	return s.deliverNoticesWithSnapshot(ctx, db, project, nil)
}

func (s *Service) deliverNoticesWithSnapshot(ctx context.Context, db *store.DB, project store.Project, suppliedSnapshot *herdr.Snapshot) error {
	if project.IsParked() {
		return nil
	}
	if suppliedSnapshot == nil {
		var err error
		snapshot, err := s.snapshot(ctx)
		if err != nil {
			return err
		}
		suppliedSnapshot = &snapshot
	}
	snapshot := *suppliedSnapshot
	if project.HerdrWorkspaceID != "" {
		workspaceFound := false
		for _, workspace := range snapshot.Workspaces {
			if workspace.WorkspaceID == project.HerdrWorkspaceID {
				workspaceFound = true
				break
			}
		}
		if !workspaceFound {
			for _, pane := range snapshot.Panes {
				if pane.WorkspaceID == project.HerdrWorkspaceID {
					workspaceFound = true
					break
				}
			}
		}
		if !workspaceFound {
			return nil
		}
	}
	if err := s.raiseNoticeDecisions(ctx, db, project); err != nil {
		return err
	}
	if err := db.ReleaseExpiredDeliveryClaims(ctx, currentTime()-deliveryClaimTimeout.Milliseconds()); err != nil {
		return err
	}
	if _, err := s.raiseExpiredMessageDeliveryNotices(ctx, db, project); err != nil {
		return err
	}
	if err := raiseDelayedNoticeAlert(ctx, db, project); err != nil {
		return err
	}
	notices, err := db.UndeliveredNotices(ctx, project.ID)
	if err != nil {
		return err
	}
	if len(notices) == 0 {
		lastNotification, err := db.LastNoticeNotification(ctx, project.ID)
		if err != nil || lastNotification == 0 {
			return err
		}
		if project.HerdrWorkspaceID != "" {
			if _, err := s.herdrCall(ctx, "workspace.report_metadata", map[string]any{"workspace_id": project.HerdrWorkspaceID, "source": "posse", "tokens": map[string]string{"posse": ""}}); err != nil {
				return err
			}
		}
		return db.RecordNoticeNotification(ctx, project.ID, 0)
	}
	lastNotification, err := db.LastNoticeNotification(ctx, project.ID)
	if err != nil {
		return err
	}
	if len(snapshot.Panes) == 0 {
		snapshot, err = s.snapshot(ctx)
		if err != nil {
			return err
		}
	}
	lead, found := findAppPane(snapshot.Panes, project.LeadPaneID, project.LeadLabel)
	delivery := ""
	if found && lead.Agent != "" {
		delivery = s.leadNoticeDelivery(project, lead.Agent)
		if lead.Tokens["posse_attached"] == "true" && extensionOwnsNotices(delivery) {
			delivery = config.NoticeDeliveryPrompt
		}
	}
	// An extension or plugin can be lost while its Lead keeps running, for
	// example when Herdr resumes the Lead without Posse's launch arguments.
	monitorsReceiver := extensionOwnsNotices(delivery) || lead.Agent == "claude" && delivery == config.NoticeDeliveryWatch
	idleLead := lead.AgentStatus == "idle" || lead.AgentStatus == "done"
	if monitorsReceiver && (idleLead || lead.Agent == "claude") && oldestNoticeAge(notices) >= leadReceiverGrace {
		missing, err := s.leadReceiverMissing(ctx, db, project, lead)
		if err != nil {
			return err
		}
		if missing {
			if err := raiseLeadReceiverMissing(ctx, db, project, lead.Agent); err != nil {
				return err
			}
			if notices, err = db.UndeliveredNotices(ctx, project.ID); err != nil {
				return err
			}
			delivery = config.NoticeDeliveryPrompt
		}
	}
	s.dispatchNoticeCommand(ctx, db, project, notices)
	// Lead watch plugins acknowledge these without involving the Lead. Do
	// not display a Herdr notification for a batch that needs no turn.
	if found && lead.Agent != "" && extensionOwnsNotices(delivery) {
		home, err := s.homePath()
		if err != nil {
			return err
		}
		cfg, err := config.Load(home, project.Name)
		if err != nil {
			return configError(err)
		}
		if cfg.Lowkey.Lead && onlyQuietPiNotices(notices) {
			return nil
		}
	}
	if lastNotification == 0 || time.Since(time.UnixMilli(lastNotification)) >= 20*time.Second {
		_, notifyErr := s.herdrCall(ctx, "notification.show", map[string]any{"title": fmt.Sprintf("Posse: %d new notices", len(notices)), "body": project.Name})
		if notifyErr != nil {
			return notifyErr
		}
		if err := db.RecordNoticeNotification(ctx, project.ID, currentTime()); err != nil {
			return err
		}
		if project.HerdrWorkspaceID != "" {
			if _, err := s.herdrCall(ctx, "workspace.report_metadata", map[string]any{"workspace_id": project.HerdrWorkspaceID, "source": "posse", "tokens": map[string]string{"posse": fmt.Sprint(len(notices))}}); err != nil {
				return err
			}
		}
	}
	if !found || lead.Agent == "" {
		return nil
	}
	home, err := s.homePath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return configError(err)
	}
	// Lead plugins own their watch and quiet routine ack. A typed fallback
	// could race them and expose a lowkey Notice in the conversation.
	if extensionOwnsNotices(delivery) {
		return nil
	}
	prompt := noticeWakeMessage(ctx, db, notices, cfg.Lowkey.Lead)
	if session := agentSessionID(lead.Agent, string(lead.AgentSession)); session != "" && delivery == config.NoticeDeliveryCodexQueue {
		delivered, err := s.deliverNoticeBatch(ctx, db, project, notices, func() error {
			return queueCodexPrompt(ctx, project.Root, session, prompt)
		})
		if delivered || err == nil {
			return err
		}
		// A failed queue leaves the Notices undelivered for the typed prompt below.
	}
	if (lead.AgentStatus == "idle" || lead.AgentStatus == "done") && !lead.Focused && snapshot.FocusedPaneID != lead.PaneID {
		if delivery == config.NoticeDeliveryWatch {
			processes, err := systemWatchProcesses(home)
			if err != nil {
				return err
			}
			if liveLeadWatch(project, processes) {
				return nil
			}
		}
		_, err := s.deliverNoticeBatch(ctx, db, project, notices, func() error {
			if lead.Agent == "claude" {
				if err := recordClaudeNotice(home, project.Name, notices, prompt); err != nil {
					return err
				}
			}
			return s.safePrompt(ctx, lead.PaneID, prompt)
		})
		return err
	}
	return nil
}

// Record only Posse-produced deliveries. A text prefix alone cannot authenticate
// a User prompt, so the Claude renderer requires a matching record as well.
func recordClaudeNotice(home, project string, notices []store.Notice, prompt string) error {
	parts := make([]string, 0, len(notices))
	for _, notice := range notices {
		parts = append(parts, fmt.Sprint(notice.ID))
	}
	dir := claudeNoticeDirectory(home, project)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return writeFile(filepath.Join(dir, strings.Join(parts, ",")+".txt"), []byte(prompt))
}

func extensionOwnsNotices(delivery string) bool {
	return delivery == config.NoticeDeliveryPiExtension || delivery == config.NoticeDeliveryOpenCodePlugin
}

// leadReceiverGrace is how long a Notice may wait for an idle Lead's extension
// before Posse treats the extension's receiver as missing.
var leadReceiverGrace = 90 * time.Second

// leadAckGrace is how long a Lead's acknowledgement of a delivered Notice
// counts as receiver liveness. A one-shot handoff Watch exits after each
// batch, so no process is registered during the gap while the Lead handles
// that batch.
var leadAckGrace = leadReceiverGrace

// recentLeadAck reports whether the Lead acknowledged a Notice it had
// actually received within the grace window. An ack of a Notice that was
// never delivered does not prove a receiver is present.
func recentLeadAck(notices []store.Notice) bool {
	for i := range notices {
		notice := &notices[i]
		// Watch plugins acknowledge routine batches without the Lead, so an
		// ack only proves liveness when the Notice needed a Lead decision.
		if notice.DeliveredAt == 0 || notice.AckedAt == 0 || !noticeNeedsUser(*notice, "ask") {
			continue
		}
		if currentTime()-notice.AckedAt < leadAckGrace.Milliseconds() {
			return true
		}
	}
	return false
}

var leadReceiverLive = func(home string, project store.Project) (bool, error) {
	processes, err := systemWatchProcesses(home)
	if err != nil {
		return false, err
	}
	return liveLeadWatch(project, processes), nil
}

func (s *Service) leadReceiverMissing(ctx context.Context, db *store.DB, project store.Project, lead herdr.Pane) (bool, error) {
	delivery := s.leadNoticeDelivery(project, lead.Agent)
	monitorsReceiver := extensionOwnsNotices(delivery) || lead.Agent == "claude" && delivery == config.NoticeDeliveryWatch
	if lead.Tokens["posse_attached"] == "true" || !monitorsReceiver {
		return false, nil
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		return false, err
	}
	if recentLeadAck(notices) {
		return false, nil
	}
	home, err := s.homePath()
	if err != nil {
		return false, err
	}
	live, err := leadReceiverLive(home, project)
	return !live, err
}

func raiseDelayedNoticeAlert(ctx context.Context, db *store.DB, project store.Project) error {
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		return err
	}
	var overdue []int64
	var currentAlert *store.Notice
	alertSummaries := make(map[string]bool)
	for i := range notices {
		notice := &notices[i]
		if notice.Kind == "notice_delivery_delayed" {
			alertSummaries[notice.Summary] = true
			if notice.AckedAt == 0 {
				currentAlert = notice
			}
			continue
		}
		if !noticeNeedsUser(*notice, "ask") || notice.AckedAt != 0 {
			continue
		}
		if currentTime()-notice.CreatedAt >= delayedNoticeAlertAfter.Milliseconds() {
			overdue = append(overdue, notice.ID)
		}
	}
	if recentLeadAck(notices) || len(overdue) == 0 {
		if currentAlert != nil {
			_, err = db.AckNotices(ctx, project.ID, []string{fmt.Sprint(currentAlert.ID)})
		}
		return err
	}
	ids := make([]string, len(overdue))
	for i, id := range overdue {
		ids[i] = fmt.Sprint(id)
	}
	summary := "User-actionable Notices remain undelivered or unacknowledged after one minute: " + strings.Join(ids, ", ")
	if currentAlert != nil || alertSummaries[summary] {
		return nil
	}
	_, err = db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "notice_delivery_delayed", Summary: summary, DataJSON: marshalJSON(map[string]any{"notice_ids": overdue})})
	return err
}

func (s *Service) monitorLeadReceiver(ctx context.Context, db *store.DB, project store.Project) error {
	snapshot, err := s.snapshot(ctx)
	if err != nil {
		return err
	}
	lead, found := findAppPane(snapshot.Panes, project.LeadPaneID, project.LeadLabel)
	if !found || lead.Agent == "" {
		return nil
	}
	open, err := db.Notices(ctx, project.ID, true)
	if err != nil {
		return err
	}
	var pendingActionable []store.Notice
	for _, notice := range open {
		if noticeNeedsUser(notice, "ask") && notice.DeliveredAt == 0 {
			pendingActionable = append(pendingActionable, notice)
		}
	}
	monitorsReceiver := extensionOwnsNotices(s.leadNoticeDelivery(project, lead.Agent)) || lead.Agent == "claude"
	missing, err := s.leadReceiverMissing(ctx, db, project, lead)
	if err != nil {
		return err
	}
	if missing {
		idleLead := lead.AgentStatus == "idle" || lead.AgentStatus == "done"
		if monitorsReceiver && (idleLead || lead.Agent == "claude") && oldestNoticeAge(pendingActionable) >= leadReceiverGrace {
			return raiseLeadReceiverMissing(ctx, db, project, lead.Agent)
		}
		return nil
	}
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		return err
	}
	var ids []string
	latestReceiverEvent := ""
	for _, notice := range notices {
		if notice.Kind == "lead_receiver_missing" || notice.Kind == "lead_receiver_recovered" {
			latestReceiverEvent = notice.Kind
		}
		if notice.Kind == "lead_receiver_missing" && notice.AckedAt == 0 {
			ids = append(ids, fmt.Sprint(notice.ID))
		}
	}
	if len(ids) > 0 {
		if _, err := db.AckNotices(ctx, project.ID, ids); err != nil {
			return err
		}
	}
	if latestReceiverEvent == "lead_receiver_missing" {
		id, createErr := db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "lead_receiver_recovered", Summary: "The Lead Notice receiver recovered"})
		if createErr != nil {
			return createErr
		}
		_, err = db.AckNotices(ctx, project.ID, []string{fmt.Sprint(id)})
	}
	return err
}

func oldestNoticeAge(notices []store.Notice) time.Duration {
	oldest := int64(0)
	for _, notice := range notices {
		if oldest == 0 || notice.CreatedAt < oldest {
			oldest = notice.CreatedAt
		}
	}
	if oldest == 0 {
		return 0
	}
	return time.Duration(currentTime()-oldest) * time.Millisecond
}

func raiseLeadReceiverMissing(ctx context.Context, db *store.DB, project store.Project, agent string) error {
	notices, err := db.Notices(ctx, project.ID, false)
	if err != nil {
		return err
	}
	for i := len(notices) - 1; i >= 0; i-- {
		if notices[i].Kind == "lead_receiver_missing" {
			return nil
		}
		if notices[i].Kind == "lead_receiver_recovered" {
			break
		}
	}
	summary := "Run `posse setup`, then `/reload` in the " + project.Name + " Lead pane: its Notice receiver is missing, so Notices are typed while it is idle."
	if sessionref.NormalizeKind(agent) == "claude" {
		summary = "Restart the `posse watch --handoff` background command in the " + project.Name + " Lead session: its Notice receiver is missing."
	}
	if sessionref.NormalizeKind(agent) == "opencode" {
		summary = "Quit OpenCode in the " + project.Name + " Lead pane and run `posse up` there: its Notice receiver is missing, so Notices are typed while it is idle."
	}
	_, err = db.CreateNotice(ctx, store.Notice{ProjectID: project.ID, Kind: "lead_receiver_missing", Summary: summary})
	return err
}

func onlyQuietPiNotices(notices []store.Notice) bool {
	for _, notice := range notices {
		if notice.Kind != "pr_opened" {
			return false
		}
	}
	return len(notices) > 0
}

// deliverNoticeBatch claims the Notices, sends them with send, and marks them
// delivered. A pane_focused refusal rolls the claim back without an error.
func (s *Service) deliverNoticeBatch(ctx context.Context, db *store.DB, project store.Project, notices []store.Notice, send func() error) (bool, error) {
	token, err := newDeliveryClaimToken()
	if err != nil {
		return false, err
	}
	ids := noticeIDs(notices)
	claimed, err := db.ClaimNoticeBatch(ctx, project.ID, ids, token, currentTime())
	if err != nil || !claimed {
		return false, err
	}
	if err := send(); err != nil {
		rollbackErr := db.RollbackNoticeClaim(ctx, project.ID, ids, token)
		if failure, ok := err.(*axi.Error); !ok || failure.Code != "pane_focused" {
			return false, errors.Join(err, rollbackErr)
		}
		return false, rollbackErr
	}
	if err := db.MarkClaimedNoticesDelivered(ctx, project.ID, ids, token, currentTime()); err != nil {
		return false, err
	}
	if project.HerdrWorkspaceID != "" {
		if _, err := s.herdrCall(ctx, "workspace.report_metadata", map[string]any{"workspace_id": project.HerdrWorkspaceID, "source": "posse", "tokens": map[string]string{"posse": ""}}); err != nil {
			return true, err
		}
	}
	return true, db.RecordNoticeNotification(ctx, project.ID, 0)
}

// leadNoticeDelivery returns the Notice delivery mode of the Lead's running
// kind, or prompt when the config cannot be read.
func (s *Service) leadNoticeDelivery(project store.Project, kind string) string {
	home, err := s.homePath()
	if err != nil {
		return config.NoticeDeliveryPrompt
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return config.NoticeDeliveryPrompt
	}
	return noticeDelivery(cfg.Kinds[kind])
}

func (s *Service) deliverQueuedMessages(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot) error {
	home, err := s.homePath()
	if err != nil {
		return err
	}
	cfg, err := config.Load(home, project.Name)
	if err != nil {
		return err
	}
	return s.deliverQueuedMessagesWithConfig(ctx, db, project, snapshot, cfg)
}

func (s *Service) deliverQueuedMessagesWithConfig(ctx context.Context, db *store.DB, project store.Project, snapshot herdr.Snapshot, cfg config.Config) error {
	if err := db.ReleaseExpiredDeliveryClaims(ctx, currentTime()-deliveryClaimTimeout.Milliseconds()); err != nil {
		return err
	}
	if _, err := s.raiseExpiredMessageDeliveryNotices(ctx, db, project); err != nil {
		return err
	}
	taskIDs, err := db.QueuedMessageTaskIDs(ctx, project.ID)
	if err != nil {
		return err
	}
	for _, taskID := range taskIDs {
		active, err := db.HasDeliveryInProgress(ctx, taskID, currentTime()-deliveryClaimTimeout.Milliseconds())
		if err != nil {
			return err
		}
		if active {
			continue
		}
		if relaunching, err := relaunchInProgress(ctx, db, taskID); err != nil {
			return err
		} else if relaunching {
			continue
		}
		message, err := db.OldestQueuedMessage(ctx, taskID)
		if err == store.ErrNotFound {
			continue
		}
		if err != nil {
			return err
		}
		task, err := db.TaskByID(ctx, project.ID, taskID)
		if err != nil {
			return err
		}
		if (task.State == store.StateDone && task.Type != "change") || task.State == store.StateFailed || task.State == store.StateLost {
			continue
		}
		pane, found := findAppPane(snapshot.Panes, task.PaneID, task.PaneLabel)
		if !found {
			continue
		}
		pane, _, err = s.piCompactingPane(ctx, pane)
		if err != nil {
			return err
		}
		if message.WaitForIdle && canSteerPane(task, pane, snapshot, cfg, false) {
			message, err = db.OldestSteerableQueuedMessage(ctx, task.ID)
			if store.IsNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
		}
		if queuedMessageReason(task, message, pane, snapshot, cfg, false) != "" {
			continue
		}
		if _, _, err := s.deliverClaimedMessage(ctx, db, task, message, pane.PaneID, cfg, false); err != nil {
			return err
		}
	}
	return nil
}

// relaunchInProgress reports a live relaunch of the Task. Its new agent can
// look idle before the relaunch prompt is typed, and a message typed then would
// interleave with that prompt.
func relaunchInProgress(ctx context.Context, db *store.DB, taskID int64) (bool, error) {
	intent, err := db.IntentByTask(ctx, taskID)
	if store.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return intent.Command == "relaunch" && intentProcessAlive(intent), nil
}

func noticeIDs(notices []store.Notice) []int64 {
	ids := make([]int64, len(notices))
	for i, notice := range notices {
		ids[i] = notice.ID
	}
	return ids
}

func noticeRows(ctx context.Context, db *store.DB, notices []store.Notice) []noticeSummary {
	rows := make([]noticeSummary, 0, len(notices))
	for _, notice := range notices {
		rows = append(rows, noticeSummary{ID: notice.ID, Task: noticeTaskID(ctx, db, notice.ProjectID, notice.TaskID), Name: noticeTaskName(ctx, db, notice.ProjectID, notice.TaskID), Kind: notice.Kind, Summary: notice.Summary})
	}
	return rows
}

func eventIs(value, expected string) bool {
	switch value {
	case "pane_agent_status_changed":
		return expected == "pane.agent_status_changed"
	case "pane_exited":
		return expected == "pane.exited"
	case "pane_closed":
		return expected == "pane.closed"
	case "pane_focused":
		return expected == "pane.focused"
	default:
		return value == expected
	}
}

func valueString(values map[string]any, key string) string {
	value, _ := values[key].(string)
	return value
}

func marshalJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(data)
}
