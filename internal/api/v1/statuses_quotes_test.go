package v1

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/deicod/gotodon/internal/api/middleware"
	"github.com/deicod/gotodon/internal/config"
	"github.com/deicod/gotodon/internal/db"
)

func TestStatusesHandler_ApprovedInboundQuotes(t *testing.T) {
	pool := openMigratedTestPool(t)
	ctx := t.Context()
	q := db.New(pool)
	exec := func(statement string) {
		t.Helper()
		if _, err := pool.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO accounts (id, username, domain, uri) VALUES
		(101, 'alice', NULL, 'https://local.example/users/alice'),
		(102, 'bob', 'remote.example', 'https://remote.example/users/bob'),
		(103, 'carol', NULL, 'https://local.example/users/carol')`)
	exec(`INSERT INTO statuses (id, account_id, local, visibility, text, uri) VALUES
		(201, 101, true, 0, 'Original post', 'https://local.example/users/alice/statuses/201'),
		(202, 102, false, 0, '', 'https://remote.example/users/bob/statuses/202'),
		(203, 102, false, 3, 'A direct quote', 'https://remote.example/users/bob/statuses/203'),
		(204, 102, false, 0, 'A rejected quote', 'https://remote.example/users/bob/statuses/204')`)
	for _, statusID := range []int64{202, 203} {
		if _, err := q.AcceptInboundQuote(ctx, db.AcceptInboundQuoteParams{
			TargetID:     pgtype.Int8{Int64: 201, Valid: true},
			AuthorID:     pgtype.Int8{Int64: 101, Valid: true},
			InstrumentID: statusID,
			RequesterID:  102,
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO quotes (status_id, account_id, quoted_status_id, quoted_account_id, state)
		VALUES (204, 102, 201, 101, 2)`)
	exec("INSERT INTO mentions (status_id, account_id, silent) VALUES (203, 101, true)")

	cfg := &config.Config{Instance: config.InstanceConfig{LocalDomain: "local.example"}}
	mux := http.NewServeMux()
	NewStatusesHandler(q, pool, nil, cfg, nil).RegisterRoutes(mux)
	get := func(t *testing.T, path string, viewer int64, wantCode int, result any) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if viewer != 0 {
			ctx := context.WithValue(req.Context(), middleware.ContextKeyAccountID, viewer)
			ctx = context.WithValue(ctx, middleware.ContextKeyScopes, "read:statuses")
			req = req.WithContext(ctx)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != wantCode {
			t.Fatalf("GET %s = %d, want %d: %s", path, rec.Code, wantCode, rec.Body.String())
		}
		if result != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), result); err != nil {
				t.Fatal(err)
			}
		}
	}
	assertQuote := func(t *testing.T, status Status) {
		t.Helper()
		if status.QuoteID == nil || *status.QuoteID != "201" || status.Quote == nil || status.Quote.ID != "201" {
			t.Fatalf("status %s lost its accepted quote: %+v", status.ID, status)
		}
	}
	t.Run("quoting post", func(t *testing.T) {
		var status Status
		get(t, "/api/v1/statuses/202", 0, http.StatusOK, &status)
		assertQuote(t, status)
	})
	t.Run("list filters before limiting", func(t *testing.T) {
		var statuses []Status
		get(t, "/api/v1/statuses/201/quotes?limit=1", 103, http.StatusOK, &statuses)
		if len(statuses) != 1 || statuses[0].ID != "202" {
			t.Fatalf("quotes = %+v, want the public accepted quote", statuses)
		}
		assertQuote(t, statuses[0])
	})
	t.Run("mentioned viewer sees direct quote", func(t *testing.T) {
		var statuses []Status
		get(t, "/api/v1/statuses/201/quotes", 101, http.StatusOK, &statuses)
		if len(statuses) != 2 || statuses[0].ID != "203" || statuses[1].ID != "202" {
			t.Fatalf("quotes = %+v, want the direct and public accepted quotes", statuses)
		}
		assertQuote(t, statuses[0])
	})
	t.Run("unmentioned viewer only sees public quote", func(t *testing.T) {
		var statuses []Status
		get(t, "/api/v1/statuses/201/quotes", 103, http.StatusOK, &statuses)
		if len(statuses) != 1 || statuses[0].ID != "202" {
			t.Fatalf("quotes = %+v, want the public accepted quote", statuses)
		}
	})
	t.Run("restricted quoted target", func(t *testing.T) {
		exec("UPDATE statuses SET visibility = 2 WHERE id = 201")
		get(t, "/api/v1/statuses/201/quotes", 103, http.StatusNotFound, nil)
		var status Status
		get(t, "/api/v1/statuses/202", 0, http.StatusOK, &status)
		if status.Quote != nil || status.QuoteID != nil {
			t.Fatalf("quoting post includes a restricted target: %+v", status)
		}
	})
}
