package v1

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/deicod/gotodon/internal/db"
)

type accountStatusesStore struct {
	db.Querier
	pinned  []db.GetAccountPinnedStatusesParams
	regular []db.GetAccountStatusesParams
	err     error
}

func (s *accountStatusesStore) GetAccountPinnedStatuses(_ context.Context, params db.GetAccountPinnedStatusesParams) ([]db.Status, error) {
	s.pinned = append(s.pinned, params)
	return nil, s.err
}

func (s *accountStatusesStore) GetAccountStatuses(_ context.Context, params db.GetAccountStatusesParams) ([]db.Status, error) {
	s.regular = append(s.regular, params)
	return nil, s.err
}

func TestAccountStatusesPinnedFilter(t *testing.T) {
	for _, tt := range []struct {
		name, query string
		viewer      int64
		pinned      bool
		err         error
		status      int
	}{
		{name: "anonymous", query: "?pinned=true&limit=2", pinned: true, status: http.StatusOK},
		{name: "signed in", query: "?pinned=1&limit=2", pinned: true, viewer: 5, status: http.StatusOK},
		{name: "ordinary profile", query: "?pinned=false&limit=2", status: http.StatusOK},
		{name: "query error", query: "?pinned=true&limit=2", pinned: true, err: errors.New("query failed"), status: http.StatusInternalServerError},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &accountStatusesStore{err: tt.err}
			h := NewAccountsHandler(store, nil, nil, nil)
			req, rec := mockAccountsRequest(http.MethodGet, "/api/v1/accounts/123/statuses"+tt.query, "", tt.viewer)
			req.SetPathValue("id", "123")
			h.Statuses(rec, req)
			if rec.Code != tt.status || (tt.status == http.StatusOK && strings.TrimSpace(rec.Body.String()) != "[]") {
				t.Fatalf("response = %d %q, want status %d", rec.Code, rec.Body.String(), tt.status)
			}
			if tt.pinned {
				want := db.GetAccountPinnedStatusesParams{AccountID: 123, Limit: 2, ViewerID: pgtype.Int8{Int64: tt.viewer, Valid: tt.viewer != 0}}
				if len(store.pinned) != 1 || store.pinned[0] != want || len(store.regular) != 0 {
					t.Fatalf("pinned calls = %+v, regular calls = %+v, want pinned query %+v", store.pinned, store.regular, want)
				}
			} else if len(store.regular) != 1 || store.regular[0].AccountID != 123 || store.regular[0].Limit != 2 || len(store.pinned) != 0 {
				t.Fatalf("pinned calls = %+v, regular calls = %+v, want the ordinary account query", store.pinned, store.regular)
			}
		})
	}
}
