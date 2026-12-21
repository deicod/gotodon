-- +goose Up
CREATE TABLE inbound_quote_requests (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    activity_uri varchar(255) NOT NULL UNIQUE,
    requester_id bigint NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
    target_status_id bigint NOT NULL REFERENCES statuses(id) ON DELETE CASCADE,
    instrument_uri text NOT NULL,
    quote_id bigint REFERENCES quotes(id) ON DELETE CASCADE,
    response_queued boolean NOT NULL DEFAULT false
);

CREATE INDEX inbound_quote_requests_requester_idx ON inbound_quote_requests (requester_id);
CREATE INDEX inbound_quote_requests_target_idx ON inbound_quote_requests (target_status_id);
CREATE INDEX inbound_quote_requests_quote_idx ON inbound_quote_requests (quote_id) WHERE quote_id IS NOT NULL;

-- +goose Down
DROP TABLE inbound_quote_requests;
