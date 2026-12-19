-- name: LockMoveAccounts :many
-- Lock in account ID order so concurrent moves cannot create an A-to-B-to-A
-- cycle. NO KEY UPDATE keeps the accounts usable as foreign keys.
SELECT * FROM accounts
WHERE id = ANY(@account_ids::bigint[])
ORDER BY id
FOR NO KEY UPDATE;

-- name: SetAccountMovedTo :exec
UPDATE accounts SET moved_to_account_id = $2, updated_at = now()
WHERE id = $1;

-- name: DomainSuspendsAccountMoves :one
SELECT EXISTS (
    SELECT 1 FROM domain_blocks WHERE severity = 2 AND lower(domain) = ANY(@domains::text[])
);

-- name: EnqueueAccountMoveFollowers :exec
INSERT INTO account_move_jobs (migration_id, source_follow_id, follower_id)
SELECT @migration_id, f.id, f.account_id
FROM follows f
JOIN accounts a ON a.id = f.account_id
WHERE f.target_account_id = @source_id AND a.domain IS NULL
  AND a.id <> @target_id AND a.suspended_at IS NULL AND NOT a.memorial;

-- name: ClaimAccountMoveJob :one
SELECT j.*, m.account_id AS source_id, m.target_account_id AS target_id
FROM account_move_jobs j
JOIN account_migrations m ON m.id = j.migration_id
WHERE j.run_at <= now()
ORDER BY j.run_at, j.migration_id, j.source_follow_id
LIMIT 1
FOR UPDATE OF j SKIP LOCKED;

-- name: SetAccountMoveRequest :exec
WITH request AS (
    UPDATE follow_requests SET uri = @request_uri WHERE id = @request_id
    RETURNING id
)
UPDATE account_move_jobs SET requested_follow_id = request.id
FROM request
WHERE migration_id = @migration_id AND source_follow_id = @source_follow_id;

-- name: PrepareAccountMoveFollowDelivery :exec
-- Persist the destination before sending so a cancellation can undo a
-- Follow even if the worker dies or times out during delivery.
UPDATE account_move_jobs SET refollow_target_uri = $3, refollow_inbox = $4
WHERE migration_id = $1 AND source_follow_id = $2;

-- name: MarkAccountMoveFollowDelivered :exec
UPDATE account_move_jobs SET follow_delivered = true, attempts = 0
WHERE migration_id = $1 AND source_follow_id = $2;

-- name: RetryAccountMoveJob :exec
UPDATE account_move_jobs SET attempts = attempts + 1, run_at = @retry_at
WHERE migration_id = $1 AND source_follow_id = $2;

-- name: CancelAccountMoveJobForUndo :exec
UPDATE account_move_jobs SET cancelled = true, attempts = 0, run_at = now()
WHERE migration_id = $1 AND source_follow_id = $2;

-- name: DeferAccountMoveForRequest :execrows
-- Another migration made this request. Keep the old follow until that
-- job sends it, or until it gives up and removes the unsent request.
UPDATE account_move_jobs AS waiting
SET run_at = GREATEST(now(), sending.run_at) + interval '1 second'
FROM account_move_jobs AS sending
WHERE waiting.migration_id = @migration_id AND waiting.source_follow_id = @source_follow_id
  AND sending.requested_follow_id = @request_id AND NOT sending.follow_delivered AND NOT sending.cancelled;

-- name: FinishAccountMoveJob :exec
DELETE FROM account_move_jobs WHERE migration_id = $1 AND source_follow_id = $2;

-- name: LockAccountMoveSourceFollow :one
SELECT * FROM follows
WHERE id = $1 AND account_id = $2 AND target_account_id = $3
FOR UPDATE;

-- name: AccountMoveFollowBlocked :one
SELECT (EXISTS (
    SELECT 1 FROM blocks
    WHERE (blocks.account_id = @follower_id AND blocks.target_account_id IN (@source_id, @target_id))
       OR (blocks.target_account_id = @follower_id AND blocks.account_id IN (@source_id, @target_id))
) OR EXISTS (
    SELECT 1 FROM account_domain_blocks
    WHERE account_id = @follower_id AND lower(domain) = ANY(@domains::text[])
))::boolean AS blocked;

-- name: CreateAccountMoveFollow :one
INSERT INTO follows (account_id, target_account_id, show_reblogs, notify, languages)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (account_id, target_account_id) DO NOTHING
RETURNING *;

-- name: CreateAccountMoveFollowRequest :one
INSERT INTO follow_requests (account_id, target_account_id, show_reblogs, notify, languages)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (account_id, target_account_id) DO NOTHING
RETURNING *;

-- name: GetFollowRequestForUpdate :one
SELECT * FROM follow_requests WHERE account_id = $1 AND target_account_id = $2 FOR UPDATE;

-- name: DeleteAccountMoveFollowRequest :exec
DELETE FROM follow_requests WHERE id = $1;

-- name: DeleteAcceptedAccountMoveFollow :exec
DELETE FROM follows WHERE account_id = $1 AND target_account_id = $2 AND uri = $3;

-- name: CopyAccountMoveListMemberships :exec
INSERT INTO list_accounts (list_id, account_id, follow_id, follow_request_id)
SELECT list_id, @target_id, sqlc.narg('new_follow_id'), sqlc.narg('new_request_id')
FROM list_accounts AS source WHERE source.follow_id = @source_follow_id
ON CONFLICT (account_id, list_id) DO NOTHING;
