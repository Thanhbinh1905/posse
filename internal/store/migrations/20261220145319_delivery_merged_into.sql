-- +goose Up
ALTER TABLE deliveries ADD COLUMN merged_into TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE deliveries DROP COLUMN merged_into;
