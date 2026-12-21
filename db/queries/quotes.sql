-- Quotes queries
-- name: GetQuote :one
SELECT * FROM quotes WHERE id = $1;

-- name: GetQuoteByStatusID :one
SELECT * FROM quotes WHERE status_id = $1;

-- name: GetAcceptedQuoteTargetURI :one
SELECT target.uri FROM quotes q
JOIN statuses target ON target.id = q.quoted_status_id
WHERE q.status_id = sqlc.arg('status_id') AND q.account_id = sqlc.arg('account_id')
  AND q.state = 1 AND target.deleted_at IS NULL AND target.reblog_of_id IS NULL;

-- name: GetQuotesByQuotedStatusID :many
SELECT sqlc.embed(q), sqlc.embed(s) FROM quotes q
JOIN statuses s ON s.id = q.status_id
JOIN accounts a ON a.id = s.account_id
LEFT JOIN accounts viewer ON viewer.id = sqlc.narg('viewer_id') AND viewer.suspended_at IS NULL
WHERE q.quoted_status_id = sqlc.arg('quoted_status_id') AND q.state IN (0, 1)
  AND s.deleted_at IS NULL AND a.suspended_at IS NULL
  AND (viewer.id IS NULL OR NOT EXISTS (
    SELECT 1 FROM blocks b WHERE b.account_id = a.id AND b.target_account_id = viewer.id
  ))
  AND (viewer.domain IS NULL OR NOT EXISTS (
    SELECT 1 FROM account_domain_blocks b WHERE b.account_id = a.id AND b.domain = viewer.domain
  ))
  AND (
    s.visibility IN (0, 1) OR s.account_id = viewer.id OR
    (s.visibility = 2 AND EXISTS (
      SELECT 1 FROM follows f WHERE f.account_id = viewer.id AND f.target_account_id = a.id
    )) OR
    (s.visibility IN (2, 3, 4) AND EXISTS (
      SELECT 1 FROM mentions m WHERE m.status_id = s.id AND m.account_id = viewer.id
    ))
  )
ORDER BY q.id DESC
LIMIT sqlc.arg('limit') OFFSET sqlc.arg('offset');

-- name: CreateQuote :one
INSERT INTO quotes (
    account_id, status_id, quoted_status_id, quoted_account_id, 
    state, approval_uri, activity_uri, legacy
) VALUES (
    $1, $2, $3, $4, $5, $6, $7, $8
) RETURNING *;

-- name: UpdateQuoteState :one
UPDATE quotes SET state = $2, updated_at = now()
WHERE id = $1
RETURNING *;

-- name: DeleteQuote :exec
DELETE FROM quotes WHERE id = $1;

-- name: GetQuoteByActivityURI :one
SELECT * FROM quotes WHERE activity_uri = $1;

-- name: CountQuotesByQuotedStatus :one
SELECT COUNT(*) FROM quotes WHERE quoted_status_id = $1 AND state IN (0, 1);

-- name: GetQuotesByStatusIDs :many
SELECT * FROM quotes WHERE status_id = ANY(@status_ids::bigint[]) AND state IN (0, 1);

-- name: GetVisibleQuoteStatuses :many
SELECT s.* FROM statuses s
JOIN accounts a ON a.id = s.account_id
LEFT JOIN accounts viewer ON viewer.id = sqlc.narg('viewer_id') AND viewer.suspended_at IS NULL
WHERE s.id = ANY(sqlc.arg('status_ids')::bigint[])
  AND s.deleted_at IS NULL AND a.suspended_at IS NULL
  AND (viewer.id IS NULL OR NOT EXISTS (
    SELECT 1 FROM blocks b WHERE b.account_id = a.id AND b.target_account_id = viewer.id
  ))
  AND (viewer.domain IS NULL OR NOT EXISTS (
    SELECT 1 FROM account_domain_blocks b WHERE b.account_id = a.id AND b.domain = viewer.domain
  ))
  AND (
    s.visibility IN (0, 1) OR s.account_id = viewer.id OR
    (s.visibility = 2 AND EXISTS (
      SELECT 1 FROM follows f WHERE f.account_id = viewer.id AND f.target_account_id = a.id
    )) OR
    (s.visibility IN (2, 3, 4) AND EXISTS (
      SELECT 1 FROM mentions m WHERE m.status_id = s.id AND m.account_id = viewer.id
    ))
  );

-- name: GetInboundQuoteRequest :one
SELECT * FROM inbound_quote_requests WHERE activity_uri = $1;

-- name: GetInboundQuoteRequestForUpdate :one
SELECT * FROM inbound_quote_requests WHERE id = $1 FOR UPDATE;

-- name: CreateInboundQuoteRequest :one
INSERT INTO inbound_quote_requests (activity_uri, requester_id, target_status_id, instrument_uri)
VALUES ($1, $2, $3, $4)
ON CONFLICT (activity_uri) DO NOTHING
RETURNING *;

-- name: SetInboundQuoteRequestQuote :one
UPDATE inbound_quote_requests SET quote_id = $2 WHERE id = $1 RETURNING *;

-- name: MarkInboundQuoteResponseQueued :exec
UPDATE inbound_quote_requests SET response_queued = true WHERE id = $1;

-- name: LockStatusForQuoteDecision :one
SELECT * FROM statuses WHERE id = $1 AND deleted_at IS NULL FOR NO KEY UPDATE;

-- name: InboundQuoteBlocked :one
SELECT EXISTS (
    SELECT 1 FROM blocks b WHERE b.account_id = @author_id::bigint AND b.target_account_id = @requester_id::bigint
) OR EXISTS (
    SELECT 1 FROM account_domain_blocks b WHERE b.account_id = @author_id::bigint AND lower(b.domain) = @domain::text
) OR EXISTS (
    SELECT 1 FROM domain_blocks b WHERE b.severity = 2 AND lower(b.domain) = ANY(@domains::text[])
) AS blocked;

-- name: AcceptInboundQuote :one
INSERT INTO quotes (account_id, status_id, quoted_status_id, quoted_account_id, state, activity_uri)
SELECT s.account_id, s.id, sqlc.arg(target_id), sqlc.arg(author_id), 1, sqlc.arg(request_uri)
FROM statuses s
WHERE s.id = sqlc.arg(instrument_id) AND s.account_id = sqlc.arg(requester_id)
  AND s.local IS NOT TRUE AND s.reblog_of_id IS NULL AND s.deleted_at IS NULL
ON CONFLICT (status_id) DO UPDATE
SET state = EXCLUDED.state, activity_uri = COALESCE(quotes.activity_uri, EXCLUDED.activity_uri),
    legacy = false, updated_at = now()
WHERE quotes.state = 0 AND quotes.account_id = EXCLUDED.account_id
  AND quotes.quoted_status_id = EXCLUDED.quoted_status_id AND quotes.quoted_account_id = EXCLUDED.quoted_account_id
  AND quotes.approval_uri IS NULL
RETURNING quotes.*;

