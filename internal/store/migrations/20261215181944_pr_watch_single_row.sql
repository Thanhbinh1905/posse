-- +goose Up
DELETE FROM pr_observations WHERE id NOT IN (SELECT MAX(id) FROM pr_observations GROUP BY task_id, repo);
DROP INDEX IF EXISTS pr_observations_task_latest_idx;
CREATE UNIQUE INDEX IF NOT EXISTS pr_observations_delivery ON pr_observations(task_id, repo);
DROP TABLE IF EXISTS pr_task_watch_failures;
DROP TABLE IF EXISTS member_pr_poll_state;
DROP TABLE IF EXISTS ci_reruns;
DROP TABLE IF EXISTS ci_test_failures;

-- +goose Down
DROP INDEX IF EXISTS pr_observations_delivery;
CREATE INDEX IF NOT EXISTS pr_observations_task_latest_idx ON pr_observations(task_id, id DESC);
CREATE TABLE IF NOT EXISTS pr_task_watch_failures (
    project_id INTEGER NOT NULL REFERENCES projects(id),
    task_id INTEGER NOT NULL REFERENCES tasks(id),
    repo TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL DEFAULT '',
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY(task_id, repo)
);
CREATE TABLE IF NOT EXISTS member_pr_poll_state (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    repo TEXT NOT NULL,
    pr_polled_at INTEGER NOT NULL DEFAULT 0,
    claim_until INTEGER NOT NULL DEFAULT 0,
    claim_token TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(project_id, repo)
);
CREATE TABLE IF NOT EXISTS ci_reruns (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    check_name TEXT NOT NULL,
    run_id TEXT NOT NULL DEFAULT '',
    job_id TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL CHECK (reason IN ('cancelled', 'flake', 'steward')),
    tests_json TEXT NOT NULL DEFAULT '[]',
    outcome TEXT NOT NULL DEFAULT 'pending' CHECK (outcome IN ('pending', 'passed', 'failed', 'request_failed')),
    requested_at INTEGER NOT NULL,
    settled_at INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS ci_test_failures (
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    task_id INTEGER NOT NULL,
    repo TEXT NOT NULL DEFAULT '',
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    check_name TEXT NOT NULL,
    job_id TEXT NOT NULL DEFAULT '',
    package TEXT NOT NULL,
    test TEXT NOT NULL,
    observed_at INTEGER NOT NULL,
    PRIMARY KEY (project_id, pr_url, head_sha, check_name, job_id, package, test)
);
CREATE INDEX IF NOT EXISTS ci_reruns_by_pr ON ci_reruns(task_id, repo, pr_url, head_sha);
CREATE UNIQUE INDEX IF NOT EXISTS ci_reruns_one_flake_per_head ON ci_reruns(task_id, repo, head_sha, check_name) WHERE reason = 'flake';
CREATE INDEX IF NOT EXISTS ci_test_failures_by_test ON ci_test_failures(project_id, test, observed_at);
