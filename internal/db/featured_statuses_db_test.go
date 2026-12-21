package db

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
)

func TestRemoteStatusPinQueries(t *testing.T) {
	f := newReportFixture(t)
	ctx := t.Context()
	const collection = "https://remote.example/featured"
	f.exec(`UPDATE accounts SET featured_collection_url = $1 WHERE id IN ($2, $3)`, collection, f.remote, f.alice)
	public := f.status(f.remote, 0, false)
	private := f.status(f.remote, 2, false)
	direct := f.status(f.remote, 3, false)
	deleted := f.status(f.remote, 0, true)
	boost := f.status(f.remote, 0, false)
	local := f.status(f.alice, 0, false)
	f.exec(`UPDATE statuses SET reblog_of_id = $1 WHERE id = $2`, local, boost)

	add := func(accountID, statusID int64, target string) {
		t.Helper()
		if err := f.q.AddRemoteStatusPin(ctx, AddRemoteStatusPinParams{AccountID: accountID, StatusID: statusID, CollectionUri: target}); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(target string) {
		t.Helper()
		if err := f.q.RemoveRemoteStatusPin(ctx, RemoveRemoteStatusPinParams{AccountID: f.remote, StatusID: public, CollectionUri: target}); err != nil {
			t.Fatal(err)
		}
	}
	assertPins := func(account, viewer int64, limit int32, want ...int64) {
		t.Helper()
		statuses, err := f.q.GetAccountPinnedStatuses(ctx, GetAccountPinnedStatusesParams{
			AccountID: account, ViewerID: pgtype.Int8{Int64: viewer, Valid: viewer != 0}, Limit: limit,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]int64, 0, len(statuses))
		for _, status := range statuses {
			ids = append(ids, status.ID)
		}
		if !slices.Equal(ids, want) {
			t.Fatalf("pins for account %d as viewer %d = %v, want %v", account, viewer, ids, want)
		}
	}
	add(f.remote, public, collection+"/other")
	add(f.remote, local, collection)
	add(f.alice, local, collection)
	for _, id := range []int64{direct, deleted, boost} {
		add(f.remote, id, collection)
	}
	assertPins(f.remote, f.remote, 10)
	assertPins(f.alice, 0, 10)
	var pinCount int
	if err := f.conn.QueryRow(ctx, `SELECT count(*) FROM status_pins`).Scan(&pinCount); err != nil || pinCount != 0 {
		t.Fatalf("stored pins after rejected inserts = %d, err = %v", pinCount, err)
	}

	add(f.remote, public, collection)
	add(f.remote, private, collection)
	add(f.remote, public, collection)
	remove(collection + "/other")
	assertPins(f.remote, 0, 10, public)
	assertPins(f.remote, f.alice, 10, public)
	assertPins(f.remote, f.remote, 1, private)
	f.exec(`INSERT INTO follows (account_id, target_account_id) VALUES ($1, $2)`, f.alice, f.remote)
	assertPins(f.remote, f.alice, 10, private, public)
	f.exec(`INSERT INTO blocks (account_id, target_account_id) VALUES ($1, $2)`, f.remote, f.alice)
	assertPins(f.remote, f.alice, 10)

	remove(collection)
	remove(collection)
	assertPins(f.remote, 0, 10)
	f.exec(`UPDATE accounts SET suspended_at = now() WHERE id = $1`, f.remote)
	assertPins(f.remote, f.remote, 10)
	add(f.remote, public, collection)
	if err := f.conn.QueryRow(ctx, `SELECT count(*) FROM status_pins WHERE account_id = $1`, f.remote).Scan(&pinCount); err != nil || pinCount != 1 {
		t.Fatalf("stored pins after suspension = %d, err = %v", pinCount, err)
	}
}
