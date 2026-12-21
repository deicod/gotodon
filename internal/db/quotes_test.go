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
	const targetURI = "https://local.example/users/alice/statuses/1"
	target := readID(`INSERT INTO statuses (account_id, text, local, uri)
		VALUES ($1, 'Target', true, $2) RETURNING id`, author, targetURI)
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
	targetArgs := GetAcceptedQuoteTargetURIParams{StatusID: instrument, AccountID: requester}
	if uri, err := q.GetAcceptedQuoteTargetURI(ctx, targetArgs); err != nil || !uri.Valid || uri.String != targetURI {
		t.Fatalf("accepted quote target = %+v, %v", uri, err)
	}
	if _, err := q.UpdateQuoteState(ctx, UpdateQuoteStateParams{ID: quoteID, State: 3}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.GetAcceptedQuoteTargetURI(ctx, targetArgs); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("revoked quote target: %v", err)
	}
	if _, err := q.AcceptInboundQuote(ctx, args); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("revoked quote: %v", err)
	}
}

func TestQuoteReadersIncludePendingAndAccepted(t *testing.T) {
	conn := openMigratedDB(t)
	ctx := t.Context()
	q := New(conn)
	statements := []string{
		`INSERT INTO accounts (id, username, uri)
			VALUES (101, 'alice', 'https://local.example/users/alice')`,
		`INSERT INTO statuses (id, account_id, visibility, text) VALUES
			(201, 101, 0, 'Target'), (202, 101, 0, 'Pending'),
			(203, 101, 0, 'Accepted'), (204, 101, 0, 'Rejected'),
			(205, 101, 0, 'Revoked'), (206, 101, 0, 'Deleted')`,
		`INSERT INTO quotes (id, account_id, status_id, quoted_status_id, quoted_account_id, state) VALUES
			(302, 101, 202, 201, 101, 0), (303, 101, 203, 201, 101, 1),
			(304, 101, 204, 201, 101, 2), (305, 101, 205, 201, 101, 3),
			(306, 101, 206, 201, 101, 4)`,
	}
	for _, statement := range statements {
		if _, err := conn.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	target := pgtype.Int8{Int64: 201, Valid: true}
	quotes, err := q.GetQuotesByQuotedStatusID(ctx, GetQuotesByQuotedStatusIDParams{
		QuotedStatusID: target,
		Limit:          10,
	})
	if err != nil || len(quotes) != 2 || quotes[0].Quote.State != 1 || quotes[1].Quote.State != 0 ||
		quotes[0].Status.ID != 203 || quotes[1].Status.ID != 202 {
		t.Fatalf("list quotes = %+v, %v", quotes, err)
	}
	statusQuotes, err := q.GetQuotesByStatusIDs(ctx, []int64{202, 203, 204, 205, 206})
	if err != nil || len(statusQuotes) != 2 || statusQuotes[0].State+statusQuotes[1].State != 1 {
		t.Fatalf("status quotes = %+v, %v", statusQuotes, err)
	}
	if count, err := q.CountQuotesByQuotedStatus(ctx, target); err != nil || count != 2 {
		t.Fatalf("quote count = %d, %v", count, err)
	}
}
