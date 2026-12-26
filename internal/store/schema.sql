-- One row per runner. See docs/adr/0001-job-state-machine.md.
-- Timestamps are Unix milliseconds.
CREATE TABLE IF NOT EXISTS runners (
    name             TEXT    PRIMARY KEY,
    state            TEXT    NOT NULL CHECK (state IN ('pending', 'idle', 'busy', 'done', 'failed')),
    reason           TEXT    NOT NULL DEFAULT ''
                             CHECK (reason IN ('', 'start_error', 'timeout', 'orphaned', 'exited_without_job')),
    github_runner_id INTEGER,
    job_id           TEXT,
    repo             TEXT,
    workflow         TEXT,
    created_at       INTEGER NOT NULL,
    started_at       INTEGER, -- given a job, by GitHub's clock
    finished_at      INTEGER, -- job finished, by GitHub's clock, or marked failed
    updated_at       INTEGER NOT NULL,
    CHECK ((state = 'failed') = (reason <> ''))
) STRICT;

CREATE INDEX IF NOT EXISTS runners_live ON runners (created_at)
    WHERE state IN ('pending', 'idle', 'busy');
