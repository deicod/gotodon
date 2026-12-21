package db

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestAcceptInboundQuoteRequiresMatchingPendingQuote(t *testing.T) {
	conn := openMigratedDB(t)
	ctx := t.Context()
	q := New(conn)
	readID := func(query string, args ...any) int64 {
		t.Helper()
		var id int64
		if err := conn.QueryRow(ctx, query, args...).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	author := readID(`INSERT INTO accounts (username, uri)
		VALUES ('alice', 'https://local.example/users/alice') RETURNING id`)
	requester := readID(`INSERT INTO accounts (username, domain, uri)
		VALUES ('bob', 'remote.example', 'https://remote.example/users/bob') RETURNING id`)
	target := readID(`INSERT INTO statuses (account_id, text, local)
		VALUES ($1, 'Target', true) RETURNING id`, author)
	otherTarget := readID(`INSERT INTO statuses (account_id, text, local)
		VALUES ($1, 'Other target', true) RETURNING id`, author)
	instrument := readID(`INSERT INTO statuses (account_id, text, local)
		VALUES ($1, 'Quoting post', false) RETURNING id`, requester)
	quoteID := readID(`INSERT INTO quotes (status_id, account_id, quoted_status_id, quoted_account_id)
		VALUES ($1, $2, $3, $4) RETURNING id`, instrument, requester, target, author)
	args := AcceptInboundQuoteParams{
		TargetID:     pgtype.Int8{Int64: otherTarget, Valid: true},
		AuthorID:     pgtype.Int8{Int64: author, Valid: true},
		RequestUri:   pgtype.Text{String: "https://remote.example/quote_requests/1", Valid: true},
		InstrumentID: instrument,
		RequesterID:  requester,
	}
	if _, err := q.AcceptInboundQuote(ctx, args); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("mismatched target: %v", err)
	}
	args.TargetID.Int64 = target
	args.RequesterID = author
	if _, err := q.AcceptInboundQuote(ctx, args); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("mismatched author: %v", err)
	}
	args.RequesterID = requester
	quote, err := q.AcceptInboundQuote(ctx, args)
	if err != nil || quote.ID != quoteID || quote.State != 1 || quote.ActivityUri != args.RequestUri {
		t.Fatalf("matching pending quote = %+v, %v", quote, err)
	}
	if _, err := q.UpdateQuoteState(ctx, UpdateQuoteStateParams{ID: quoteID, State: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.AcceptInboundQuote(ctx, args); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("revoked quote: %v", err)
	}
}
