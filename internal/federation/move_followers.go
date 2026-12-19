package federation

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/deicod/gotodon/internal/db"
	"github.com/deicod/gotodon/pkg/activitypub"
	"github.com/deicod/gotodon/pkg/safehttp"
)

const maxMoveDeliveryAttempts = 12

// MoveFollowerWorker processes the durable follower jobs in PostgreSQL.
// Each transaction takes one job, leaving other instances free to run jobs too.
type MoveFollowerWorker struct {
	db          moveDB
	localDomain string
	deliver     ActivityDelivery
	enqueue     DeliveryEnqueuer
}

func NewMoveFollowerWorker(database moveDB, localDomain string, deliver ActivityDelivery, enqueue DeliveryEnqueuer) *MoveFollowerWorker {
	return &MoveFollowerWorker{db: database, localDomain: localDomain, deliver: deliver, enqueue: enqueue}
}

func (w *MoveFollowerWorker) Run(ctx context.Context, logger *slog.Logger) {
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		worked, err := w.processNext(ctx, logger)
		delay := time.Second
		if err != nil && ctx.Err() == nil {
			logger.Error("Account move job failed", "error", err)
		}
		if worked && err == nil {
			delay = 100 * time.Millisecond
		}
		timer.Reset(delay)
	}
}

func (w *MoveFollowerWorker) processNext(ctx context.Context, logger *slog.Logger) (bool, error) {
	var worked bool
	err := pgx.BeginFunc(ctx, w.db, func(tx pgx.Tx) error {
		q := db.New(tx)
		job, err := q.ClaimAccountMoveJob(ctx)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		worked = true
		return w.processJob(ctx, q, logger, job)
	})
	return worked, err
}

func (w *MoveFollowerWorker) processJob(ctx context.Context, q *db.Queries, logger *slog.Logger, job db.ClaimAccountMoveJobRow) error {
	cancel := func() error { return cancelMoveFollow(ctx, q, job) }
	if !job.TargetID.Valid {
		return cancel()
	}

	follower, err := q.GetAccountByIDAllowSuspended(ctx, job.FollowerID)
	if err != nil {
		return err
	}
	source, err := q.GetAccountByIDAllowSuspended(ctx, job.SourceID)
	if err != nil {
		return err
	}
	target, err := q.GetAccountByIDAllowSuspended(ctx, job.TargetID.Int64)
	if errors.Is(err, pgx.ErrNoRows) {
		return cancel()
	}
	if err != nil {
		return err
	}
	if follower.Domain.Valid || follower.SuspendedAt.Valid || follower.Memorial || follower.ID == target.ID ||
		!source.Domain.Valid || source.SuspendedAt.Valid || source.Memorial || source.MovedToAccountID != job.TargetID ||
		target.SuspendedAt.Valid || target.Memorial || target.MovedToAccountID.Valid || target.Protocol != 1 {
		return cancel()
	}
	if err := checkMoveDomains(ctx, q, source.Domain.String, target.Domain.String); err != nil {
		if errors.Is(err, errMoveDomainSuspended) {
			return cancel()
		}
		return err
	}
	blocked, err := q.AccountMoveFollowBlocked(ctx, db.AccountMoveFollowBlockedParams{
		FollowerID: follower.ID, SourceID: source.ID, TargetID: target.ID, Domains: domainBlockVariants(target.Domain.String),
	})
	if err != nil {
		return err
	}
	if blocked {
		return cancel()
	}

	// Check the original relationship by its ID. An unfollow or an entirely
	// new follow made after the Move must not trigger the queued refollow.
	old, err := q.LockAccountMoveSourceFollow(ctx, db.LockAccountMoveSourceFollowParams{
		ID: job.SourceFollowID, AccountID: follower.ID, TargetAccountID: source.ID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return cancel()
	}
	if err != nil {
		return err
	}

	localActor, _, keyErr := ensureLocalActor(w.localDomain, follower)
	if target.Domain.Valid && (keyErr != nil || moveURIHost(target.InboxUrl) == "") {
		return cancel()
	}

	// The network send must not hold the request row lock: a server can
	// Accept the Follow as soon as it receives it.
	if job.RequestedFollowID.Valid && !job.FollowDelivered {
		return w.deliverRefollow(ctx, q, logger, job, localActor, target)
	}
	return w.finishRefollow(ctx, q, logger, job, old, localActor, source, target)
}

func (w *MoveFollowerWorker) deliverRefollow(ctx context.Context, q *db.Queries, logger *slog.Logger, job db.ClaimAccountMoveJobRow, follower, target db.Account) error {
	request, err := q.GetFollowRequest(ctx, db.GetFollowRequestParams{AccountID: follower.ID, TargetAccountID: target.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if request.ID == job.RequestedFollowID.Int64 {
		follow := activitypub.CreateFollowActivity(follower.Uri, target.Uri)
		follow.ID = followActivityID(w.localDomain, request.ID)
		if err := w.deliver(ctx, follower, target.InboxUrl, follow); err != nil {
			return retryMoveFollow(ctx, q, logger, job, err)
		}
	}
	// A request already acted on is resolved against the current relationship
	// in the next transaction. The activity ID is stable across delivery retries.
	return q.MarkAccountMoveFollowDelivered(ctx, db.MarkAccountMoveFollowDeliveredParams{
		MigrationID: job.MigrationID, SourceFollowID: job.SourceFollowID,
	})
}

func (w *MoveFollowerWorker) finishRefollow(ctx context.Context, q *db.Queries, logger *slog.Logger, job db.ClaimAccountMoveJobRow, old db.Follow, follower, source, target db.Account) error {
	request, err := q.GetFollowRequestForUpdate(ctx, db.GetFollowRequestForUpdateParams{
		AccountID: old.AccountID, TargetAccountID: target.ID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	follow, err := q.GetFollow(ctx, db.GetFollowParams{AccountID: old.AccountID, TargetAccountID: target.ID})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if follow.ID == 0 && request.ID != 0 && !job.RequestedFollowID.Valid {
		deferred, err := q.DeferAccountMoveForRequest(ctx, db.DeferAccountMoveForRequestParams{
			MigrationID: job.MigrationID, SourceFollowID: job.SourceFollowID,
			RequestID: pgtype.Int8{Int64: request.ID, Valid: true},
		})
		if err != nil || deferred != 0 {
			return err
		}
	}

	if follow.ID == 0 && request.ID == 0 {
		switch {
		case job.RequestedFollowID.Valid:
			// A target rejected the request, or the follower withdrew it.
			return cancelMoveFollow(ctx, q, job)
		case !target.Domain.Valid:
			// The local target explicitly authorized this migration.
			follow, err = q.CreateAccountMoveFollow(ctx, db.CreateAccountMoveFollowParams{
				AccountID: old.AccountID, TargetAccountID: target.ID, ShowReblogs: old.ShowReblogs, Notify: old.Notify, Languages: old.Languages,
			})
		default:
			request, err = q.CreateAccountMoveFollowRequest(ctx, db.CreateAccountMoveFollowRequestParams{
				AccountID: old.AccountID, TargetAccountID: target.ID, ShowReblogs: old.ShowReblogs, Notify: old.Notify, Languages: old.Languages,
			})
			if err == nil {
				return q.SetAccountMoveRequest(ctx, db.SetAccountMoveRequestParams{
					MigrationID: job.MigrationID, SourceFollowID: job.SourceFollowID,
					RequestedFollowID: pgtype.Int8{Int64: request.ID, Valid: true},
				})
			}
		}
		if errors.Is(err, pgx.ErrNoRows) {
			// A concurrent follow or request won; read it on the next pass.
			return nil
		}
		if err != nil {
			return err
		}
	}
	if inbox := actorMoveInbox(source); inbox != "" && follower.Uri != "" && follower.PrivateKey.String != "" {
		reference := followActivityID(w.localDomain, old.ID)
		if old.Uri.Valid && old.Uri.String != "" {
			reference = old.Uri.String
		}
		undo := &activitypub.Activity{
			Context: activitypub.DefaultContext(), Type: activitypub.TypeUndo, ID: followActivityID(w.localDomain, old.ID) + "#undo",
			Actor: follower.Uri, ActivityObject: &activitypub.Activity{
				Type: activitypub.TypeFollow, ID: reference, Actor: follower.Uri, ActivityObject: source.Uri,
			},
		}
		if err := w.enqueue.Enqueue(follower, inbox, undo); err != nil {
			return retryMoveFollow(ctx, q, logger, job, err)
		}
	}

	if err := q.CopyAccountMoveListMemberships(ctx, db.CopyAccountMoveListMembershipsParams{
		TargetID: target.ID, SourceFollowID: pgtype.Int8{Int64: old.ID, Valid: true},
		NewFollowID:  pgtype.Int8{Int64: follow.ID, Valid: follow.ID != 0},
		NewRequestID: pgtype.Int8{Int64: request.ID, Valid: request.ID != 0 && follow.ID == 0},
	}); err != nil {
		return err
	}
	if err := q.DeleteFollow(ctx, db.DeleteFollowParams{AccountID: old.AccountID, TargetAccountID: source.ID}); err != nil {
		return err
	}
	return finishMoveJob(ctx, q, job)
}

func actorMoveInbox(account db.Account) string {
	for _, inbox := range []string{account.InboxUrl, account.SharedInboxUrl} {
		if moveURIHost(inbox) != "" {
			return inbox
		}
	}
	return ""
}

func retryMoveFollow(ctx context.Context, q *db.Queries, logger *slog.Logger, job db.ClaimAccountMoveJobRow, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	logger.Warn("Account move delivery failed", "migration_id", job.MigrationID, "follow_id", job.SourceFollowID, "error", err)
	if safehttp.IsRefused(err) || job.Attempts+1 >= maxMoveDeliveryAttempts {
		return cancelMoveFollow(ctx, q, job)
	}
	delay := min(time.Minute<<job.Attempts, time.Hour)
	return q.RetryAccountMoveJob(ctx, db.RetryAccountMoveJobParams{
		MigrationID: job.MigrationID, SourceFollowID: job.SourceFollowID,
		RetryAt: pgtype.Timestamptz{Time: time.Now().Add(delay), Valid: true},
	})
}

func cancelMoveFollow(ctx context.Context, q *db.Queries, job db.ClaimAccountMoveJobRow) error {
	if job.RequestedFollowID.Valid && !job.FollowDelivered {
		if err := q.DeleteAccountMoveFollowRequest(ctx, job.RequestedFollowID.Int64); err != nil {
			return err
		}
	}
	return finishMoveJob(ctx, q, job)
}

func finishMoveJob(ctx context.Context, q *db.Queries, job db.ClaimAccountMoveJobRow) error {
	return q.FinishAccountMoveJob(ctx, db.FinishAccountMoveJobParams{
		MigrationID: job.MigrationID, SourceFollowID: job.SourceFollowID,
	})
}
