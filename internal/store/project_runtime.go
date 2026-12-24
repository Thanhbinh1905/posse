package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"time"
)

type LeadAgent struct {
	Kind    string
	Session string
}

func (db *DB) ProjectLeadAgent(ctx context.Context, projectID int64) (LeadAgent, error) {
	var lead LeadAgent
	err := db.QueryRowContext(ctx, `SELECT lead_harness,lead_session FROM projects WHERE id=?`, projectID).Scan(&lead.Kind, &lead.Session)
	if IsNotFound(err) {
		return LeadAgent{}, nil
	}
	return lead, err
}

// SetProjectLeadAgent records the Lead a launch starts, replacing any earlier
// session.
func (db *DB) SetProjectLeadAgent(ctx context.Context, projectID int64, lead LeadAgent) error {
	_, err := db.ExecContext(ctx, `UPDATE projects SET lead_harness=?,lead_session=? WHERE id=?`, lead.Kind, lead.Session, projectID)
	return err
}

// ObserveProjectLeadAgent records the Lead seen running in Herdr. A missing
// session keeps the recorded one for the same kind, since harnesses report
// their session only after startup. Every reconcile observes the Lead, so an
// unchanged observation only reads: an upsert takes the write lock even when
// its WHERE skips the update. It writes only while project still has the Lead
// that the observation saw.
func (db *DB) ObserveProjectLeadAgent(ctx context.Context, project Project, lead LeadAgent) error {
	if lead.Kind == "" {
		return nil
	}
	recorded, err := db.ProjectLeadAgent(ctx, project.ID)
	if err != nil {
		return err
	}
	if recorded.Kind == lead.Kind && (lead.Session == "" || lead.Session == recorded.Session) {
		return nil
	}
	return db.withBusyTimeout(ctx, reconcileWriteBusyTimeoutMillis, func(conn *sql.Conn) error {
		result, err := conn.ExecContext(ctx, `UPDATE projects SET lead_session=CASE WHEN ?2<>'' OR ?1<>lead_harness THEN ?2 ELSE lead_session END,lead_harness=?1
 WHERE id=?3 AND lead_pane_id=?4 AND lead_launches=?5 AND (lead_harness<>?1 OR (?2<>'' AND lead_session<>?2))`, lead.Kind, lead.Session, project.ID, project.LeadPaneID, project.LeadLaunches)
		if err != nil || lead.Session == "" {
			return err
		}
		if changed, err := result.RowsAffected(); err != nil || changed == 0 {
			return err
		}
		_, err = conn.ExecContext(ctx, `INSERT INTO events(received_at,source,kind,project_id,data_json) VALUES(?,'posse','lead_session',?,json_object('session_id',?))`, time.Now().UnixMilli(), project.ID, strings.TrimSuffix(filepath.Base(lead.Session), ".jsonl"))
		return err
	})
}
