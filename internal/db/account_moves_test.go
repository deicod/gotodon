package db

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func TestAccountMoveQueue(t *testing.T) {
	conn := openMigratedDB(t)
	ctx := t.Context()
	q := New(conn)
	account := func(username string, domain any) int64 {
		t.Helper()
		var id int64
		if err := conn.QueryRow(ctx, "INSERT INTO accounts (username, domain) VALUES ($1, $2) RETURNING id", username, domain).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	source := account("source", "old.example")
	target := account("target", "new.example")
	follower := account("follower", nil)
	other := account("other", nil)
	remote := account("remote", "remote.example")
	targetID := pgtype.Int8{Int64: target, Valid: true}
	migration, err := q.CreateAccountMigration(ctx, CreateAccountMigrationParams{AccountID: source, TargetAccountID: targetID})
	if err != nil {
		t.Fatal(err)
	}
	for _, followerID := range []int64{follower, other, remote, target} {
		if _, err := q.CreateFollow(ctx, CreateFollowParams{AccountID: followerID, TargetAccountID: source}); err != nil {
			t.Fatal(err)
		}
	}
	if err := q.EnqueueAccountMoveFollowers(ctx, EnqueueAccountMoveFollowersParams{
		MigrationID: migration.ID, SourceID: source, TargetID: target,
	}); err != nil {
		t.Fatal(err)
	}

	second, err := pgx.ConnectConfig(ctx, conn.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(ctx)
	tx, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	first, err := q.WithTx(tx).ClaimAccountMoveJob(ctx)
	if err != nil || first.FollowerID != follower {
		t.Fatalf("first claim = %+v, %v", first, err)
	}
	otherJob, err := New(second).ClaimAccountMoveJob(ctx)
	if err != nil || otherJob.FollowerID != other {
		t.Fatalf("second connection's claim = %+v, %v", otherJob, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	request, err := q.CreateAccountMoveFollowRequest(ctx, CreateAccountMoveFollowRequestParams{
		AccountID: follower, TargetAccountID: target,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := q.SetAccountMoveRequest(ctx, SetAccountMoveRequestParams{
		MigrationID: migration.ID, SourceFollowID: first.SourceFollowID, RequestID: request.ID,
		RequestUri: pgtype.Text{String: "https://local.example/follows/request", Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	if err := q.RetryAccountMoveJob(ctx, RetryAccountMoveJobParams{
		MigrationID: migration.ID, SourceFollowID: first.SourceFollowID,
		RetryAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
	}); err != nil {
		t.Fatal(err)
	}
	deferred, err := q.DeferAccountMoveForRequest(ctx, DeferAccountMoveForRequestParams{
		MigrationID: migration.ID, SourceFollowID: otherJob.SourceFollowID,
		RequestID: pgtype.Int8{Int64: request.ID, Valid: true},
	})
	if err != nil || deferred != 1 {
		t.Fatalf("dependent request deferred %d jobs: %v", deferred, err)
	}
	if job, err := q.ClaimAccountMoveJob(ctx); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("claim during backoff returned %+v, %v", job, err)
	}
}
