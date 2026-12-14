-- +goose Up
ALTER TABLE notices ADD COLUMN claim_session TEXT NOT NULL DEFAULT '';
UPDATE notices SET acked_at = COALESCE(delivered_at, NULLIF(claimed_at, 0), created_at)
    WHERE acked_at IS NULL AND (delivered_at IS NOT NULL OR claim_token <> '');
UPDATE notices SET claim_token = '', claimed_at = 0 WHERE claim_token <> '' OR claimed_at <> 0;
DROP TABLE IF EXISTS notice_delivery_receipts;
DROP TABLE IF EXISTS notice_notifications;

-- +goose Down
CREATE TABLE IF NOT EXISTS notice_notifications (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id),
    notified_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS notice_delivery_receipts (
    delivery_id TEXT PRIMARY KEY,
    batch_id TEXT NOT NULL,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    notice_ids_json TEXT NOT NULL,
    destination TEXT NOT NULL,
    generation TEXT NOT NULL,
    state TEXT NOT NULL CHECK(state IN ('claimed','printed','accepted','rejected','uncertain')),
    owner_token TEXT NOT NULL DEFAULT '',
    claimed_at INTEGER NOT NULL DEFAULT 0,
    lease_until INTEGER NOT NULL DEFAULT 0,
    accepted_at INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE(batch_id, destination)
);
CREATE INDEX IF NOT EXISTS notice_delivery_active_destination_idx ON notice_delivery_receipts(project_id, destination, created_at, delivery_id) WHERE state IN ('claimed','printed');
CREATE INDEX IF NOT EXISTS notice_delivery_receipts_lookup_idx ON notice_delivery_receipts(project_id, destination, state, updated_at);
UPDATE notices SET claimed_at = 0 WHERE acked_at IS NULL;
ALTER TABLE notices DROP COLUMN claim_session;
