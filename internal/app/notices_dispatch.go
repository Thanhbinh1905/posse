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
	"github.com/thanhbinh1905/posse/internal/sessionref"
	"github.com/thanhbinh1905/posse/internal/store"
)

const delayedNoticeAlertAfter = time.Minute

func (s *Service) deliverNotices(ctx context.Context, db *store.DB, project store.Project) error {
	return s.deliverNoticesWithSnapshot(ctx, db, project, nil)
}

func (s *Service) deliverNoticesWithSnapshot(ctx context.Context, db *store.DB, project store.Project, suppliedSnapshot *herdr.Snapshot) error {
	if project.IsParked() || s.confinedWorker() {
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
	recentAcceptance, err := recentLeadHandoffAcceptanceTime(ctx, db, project)
	if err != nil {
		return err
	}
	if monitorsReceiver && (idleLead || lead.Agent == "claude") && oldestNoticeAgeBefore(notices, recentAcceptance) >= leadReceiverGrace {
		missing, err := s.leadReceiverMissing(project, lead)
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

var leadReceiverLive = func(home string, project store.Project) (bool, error) {
	processes, err := systemWatchProcesses(home)
	if err != nil {
		return false, err
	}
	return liveLeadWatch(project, processes), nil
}

func (s *Service) leadReceiverMissing(project store.Project, lead herdr.Pane) (bool, error) {
	delivery := s.leadNoticeDelivery(project, lead.Agent)
	monitorsReceiver := extensionOwnsNotices(delivery) || lead.Agent == "claude" && delivery == config.NoticeDeliveryWatch
	if lead.Tokens["posse_attached"] == "true" || !monitorsReceiver {
		return false, nil
	}
	home, err := s.homePath()
	if err != nil {
		return false, err
	}
	live, err := leadReceiverLive(home, project)
	return !live, err
}

func recentLeadHandoffAcceptanceTime(ctx context.Context, db *store.DB, project store.Project) (int64, error) {
	cutoff := currentTime() - leadReceiverGrace.Milliseconds()
	return db.RecentAcceptedNoticeDelivery(ctx, project.ID, cutoff)
}

func raiseDelayedNoticeAlert(ctx context.Context, db *store.DB, project store.Project) error {
	acceptedAt, err := recentLeadHandoffAcceptanceTime(ctx, db, project)
	if err != nil {
		return err
	}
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
		if !noticeNeedsUser(*notice, "ask") || notice.AckedAt != 0 || notice.CreatedAt >= acceptedAt && acceptedAt > 0 {
			continue
		}
		if currentTime()-notice.CreatedAt >= delayedNoticeAlertAfter.Milliseconds() {
			overdue = append(overdue, notice.ID)
		}
	}
	if len(overdue) == 0 {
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
	acceptedAt, err := recentLeadHandoffAcceptanceTime(ctx, db, project)
	if err != nil {
		return err
	}
	var pendingActionable []store.Notice
	for _, notice := range open {
		if noticeNeedsUser(notice, "ask") && notice.DeliveredAt == 0 && (acceptedAt == 0 || notice.CreatedAt < acceptedAt) {
			pendingActionable = append(pendingActionable, notice)
		}
	}
	monitorsReceiver := extensionOwnsNotices(s.leadNoticeDelivery(project, lead.Agent)) || lead.Agent == "claude"
	missing, err := s.leadReceiverMissing(project, lead)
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
	return oldestNoticeAgeBefore(notices, 0)
}

func oldestNoticeAgeBefore(notices []store.Notice, before int64) time.Duration {
	oldest := int64(0)
	for _, notice := range notices {
		if before > 0 && notice.CreatedAt >= before {
			continue
		}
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

func marshalJSON(value any) string {
	data, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	return string(data)
}
