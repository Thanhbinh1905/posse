-- +goose Up
ALTER TABLE approvals ADD COLUMN actor TEXT;
ALTER TABLE approvals ADD COLUMN grant_source TEXT;
ALTER TABLE approvals ADD COLUMN config_approval_id INTEGER REFERENCES config_approvals(id);
ALTER TABLE approvals ADD COLUMN observed_config TEXT;

-- +goose Down
ALTER TABLE approvals DROP COLUMN observed_config;
ALTER TABLE approvals DROP COLUMN config_approval_id;
ALTER TABLE approvals DROP COLUMN grant_source;
ALTER TABLE approvals DROP COLUMN actor;
