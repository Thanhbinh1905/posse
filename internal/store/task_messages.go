package store

import "context"

// PauseOnDelivery makes the Task's declaration paused when the message is
// delivered. The next delivered message or launch ends the pause.
func (db *DB) PauseOnDelivery(ctx context.Context, messageID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET pause=1 WHERE id=?`, messageID)
	return err
}

// AbandonSubmittingMessagesForTeardown terminalizes uncertain submissions once
// Teardown has custody of the Task and no Worker can receive them.
func (db *DB) AbandonSubmittingMessagesForTeardown(ctx context.Context, taskID int64) error {
	_, err := db.ExecContext(ctx, `UPDATE messages SET status='abandoned_at_teardown',claim_token='',claimed_at=0 WHERE task_id=? AND status='submitting'`, taskID)
	return err
}
