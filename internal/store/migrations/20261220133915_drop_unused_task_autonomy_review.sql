-- +goose Up
ALTER TABLE tasks DROP COLUMN autonomy_review;

-- +goose Down
ALTER TABLE tasks ADD COLUMN autonomy_review TEXT NOT NULL DEFAULT 'ask';
