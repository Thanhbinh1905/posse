-- +goose Up
ALTER TABLE tasks DROP COLUMN harness;
ALTER TABLE tasks DROP COLUMN model;
ALTER TABLE tasks ADD COLUMN harness TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN model TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN skills_json TEXT NOT NULL DEFAULT '[]';

UPDATE tasks SET harness=coalesce(json_extract(plan_json,'$.launch.profile.kind'),''),
    model=coalesce(json_extract(plan_json,'$.launch.configured_model'),''),
    skills_json=(SELECT json_group_array(value->>'source') FROM json_each(tasks.plan_json,'$.inputs')
        WHERE value->>'role'='skill' AND value->>'source' NOT IN ('posse','posse-setup','posse-down','posse-update','posse-better-each-day'))
WHERE json_valid(plan_json);

INSERT INTO events(received_at,source,name,kind,project_id,task_id,data_json)
SELECT s.last_at,'posse','skill','skill',t.project_id,s.task_id,json_object('skill',s.skill)
FROM task_skill_uses s JOIN tasks t ON t.id=s.task_id
WHERE NOT EXISTS (SELECT 1 FROM events e WHERE e.task_id=s.task_id AND e.kind='skill' AND json_extract(e.data_json,'$.skill')=s.skill);

-- +goose Down
ALTER TABLE tasks DROP COLUMN skills_json;
ALTER TABLE tasks DROP COLUMN model;
ALTER TABLE tasks DROP COLUMN harness;
ALTER TABLE tasks ADD COLUMN harness TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.launch.profile.kind') END) VIRTUAL;
ALTER TABLE tasks ADD COLUMN model TEXT GENERATED ALWAYS AS (CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.launch.configured_model') END) VIRTUAL;
