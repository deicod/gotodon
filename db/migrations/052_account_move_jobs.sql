-- +goose Up
CREATE TABLE account_move_jobs (
    migration_id bigint NOT NULL REFERENCES account_migrations(id) ON DELETE CASCADE,
    source_follow_id bigint NOT NULL,
    follower_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    requested_follow_id bigint,
    refollow_target_uri text NOT NULL DEFAULT '',
    refollow_inbox text NOT NULL DEFAULT '',
    follow_delivered boolean NOT NULL DEFAULT false,
    cancelled boolean NOT NULL DEFAULT false,
    attempts integer NOT NULL DEFAULT 0,
    run_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (migration_id, source_follow_id)
);

CREATE INDEX index_account_move_jobs_on_run_at ON account_move_jobs (run_at, migration_id, source_follow_id);
CREATE INDEX index_account_move_jobs_on_follower_id ON account_move_jobs (follower_id);
CREATE INDEX index_account_move_jobs_on_undelivered_request
    ON account_move_jobs (requested_follow_id)
    WHERE requested_follow_id IS NOT NULL AND NOT follow_delivered AND NOT cancelled;

-- +goose Down
DROP TABLE account_move_jobs;
