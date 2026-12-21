package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"

	"github.com/deicod/gotodon/db/migrations"
	apihandler "github.com/deicod/gotodon/internal/api/activitypub"
	"github.com/deicod/gotodon/internal/config"
	"github.com/deicod/gotodon/internal/db"
	"github.com/deicod/gotodon/internal/testenv"
	"github.com/deicod/gotodon/pkg/activitypub"
)

const moveLocalDomain = "local.example"

func TestMoveInboxAndRemoteRefollow(t *testing.T) {
	f := newMoveFixture(t)
	sourceURI := "https://old.example/users/source"
	targetURI := "https://new.example/users/target"
	sourceKey, sourcePEM := newInboxKey(t, sourceURI)
	targetKey, targetPEM := newInboxKey(t, targetURI)
	source := f.account("source", "old.example", sourcePEM)
	target := f.account("target", "new.example", targetPEM)
	follower := f.account("follower", "", "")
	blocked := f.account("blocked", "", "")
	domainBlocked := f.account("domain_blocked", "", "")
	remote := f.account("remote", "other.example", "")
	withdrawn := f.account("withdrawn", "", "")
	existing := f.account("existing", "", "")
	oldFollow := f.follow(follower, source)
	f.follow(blocked, source)
	f.follow(domainBlocked, source)
	f.follow(remote, source)
	f.follow(withdrawn, source)
	f.follow(existing, source)
	existingFollow := f.insert(`INSERT INTO follows (account_id, target_account_id, show_reblogs)
		VALUES ($1, $2, true) RETURNING id`, existing, target)
	f.exec("INSERT INTO blocks (account_id, target_account_id) VALUES ($1, $2)", target, blocked)
	f.exec("INSERT INTO account_domain_blocks (account_id, domain) VALUES ($1, 'new.example')", domainBlocked)
	list := f.insert("INSERT INTO lists (account_id, title) VALUES ($1, 'News') RETURNING id", follower)
	f.exec("INSERT INTO list_accounts (list_id, account_id, follow_id) VALUES ($1, $2, $3)", list, source, oldFollow)

	document := moveActorDocument(targetURI, targetPEM, nil)
	fetches := 0
	f.service.fetch = func(_ context.Context, uri string) (map[string]any, error) {
		fetches++
		if uri != targetURI {
			t.Fatalf("unexpected fetch of %s", uri)
		}
		return document, nil
	}

	handler := apihandler.NewFederationHandler(f.queries, moveLocalDomain)
	handler.RegisterInboxHandler(activitypub.TypeMove, f.service.HandleMove)
	handler.RegisterInboxHandler(activitypub.TypeAccept, NewFollowResponseService(f.queries, moveLocalDomain).HandleAccept)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)

	move := newTestMove(sourceURI, targetURI)
	deliver := func(path string, key inboxKey, activity *activitypub.Activity, want int) {
		t.Helper()
		response := postMoveActivity(t, mux, "https://"+moveLocalDomain+path, key, activity)
		if response.Code != want {
			t.Fatalf("%s to %s returned %d, want %d: %s", activity.Type, path, response.Code, want, response.Body)
		}
	}
	deliver("/inbox", targetKey, move, http.StatusUnauthorized)
	move.ActivityObject = targetURI
	deliver("/inbox", sourceKey, move, http.StatusBadRequest)
	move.ActivityObject = map[string]any{"id": sourceURI}
	if fetches != 0 {
		t.Fatalf("forged Move caused %d actor fetches", fetches)
	}
	deliver("/inbox", sourceKey, move, http.StatusForbidden)

	document["alsoKnownAs"] = []any{map[string]any{"id": sourceURI}}
	document["id"] = "https://new.example/users/another"
	move.ID += "-canonical"
	deliver("/inbox", sourceKey, move, http.StatusForbidden)
	document["id"] = targetURI
	document["movedTo"] = "https://new.example/users/moved"
	move.ID += "-chain"
	deliver("/inbox", sourceKey, move, http.StatusConflict)
	delete(document, "movedTo")

	f.assertCount("SELECT count(*) FROM account_migrations", 0)
	f.assertCount("SELECT count(*) FROM account_move_jobs", 0)
	f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1", 6, source)

	deliver("/inbox", sourceKey, move, http.StatusAccepted)
	stored, err := f.queries.GetAccountByID(f.ctx, source)
	if err != nil || !stored.MovedToAccountID.Valid || stored.MovedToAccountID.Int64 != target {
		t.Fatalf("move redirect = %v, %v", stored.MovedToAccountID, err)
	}
	record, err := f.queries.GetLatestAccountMigration(f.ctx, source)
	if err != nil || record.Acct != "target@new.example" || record.FollowersCount != 6 || record.TargetAccountID.Int64 != target {
		t.Fatalf("migration = %+v, %v", record, err)
	}
	f.assertCount("SELECT count(*) FROM account_move_jobs", 5)
	f.assertCount("SELECT count(*) FROM follow_requests", 0)
	deliver("/users/follower/inbox", sourceKey, move, http.StatusAccepted)
	move.ID += "-reissued"
	deliver("/actor/inbox", sourceKey, move, http.StatusAccepted)
	move.Target = "https://new.example/users/alternate"
	deliver("/actor/inbox", sourceKey, move, http.StatusConflict)
	if fetches != 4 {
		t.Fatalf("fetched %d actor documents, want four first attempts only", fetches)
	}
	f.assertCount("SELECT count(*) FROM account_migrations", 1)
	f.exec("DELETE FROM follows WHERE account_id = $1 AND target_account_id = $2", withdrawn, source)

	var sent []*activitypub.Activity
	var undos []*activitypub.Activity
	var undoAttempts int
	worker := NewMoveFollowerWorker(f.pool, moveLocalDomain, func(ctx context.Context, actor db.Account, inbox string, activity *activitypub.Activity) error {
		if actor.ID != follower || inbox != targetURI+"/inbox" || activity.Type != activitypub.TypeFollow || activity.ActivityObject != targetURI {
			t.Fatalf("unexpected outgoing Follow from %d to %s: %+v", actor.ID, inbox, activity)
		}
		// The request is committed and available before delivery starts.
		f.assertCount("SELECT count(*) FROM follow_requests WHERE account_id = $1 AND target_account_id = $2", 1, follower, target)
		sent = append(sent, activity)
		if len(sent) == 1 {
			return errors.New("temporary Follow delivery failure")
		}
		return nil
	}, moveTestEnqueuer(func(actor db.Account, inbox string, activity *activitypub.Activity) error {
		if (actor.ID != follower && actor.ID != existing) || inbox != sourceURI+"/inbox" || activity.Type != activitypub.TypeUndo {
			t.Fatalf("unexpected outgoing Undo from %d to %s: %+v", actor.ID, inbox, activity)
		}
		if actor.ID == follower {
			undoAttempts++
			if undoAttempts == 1 {
				return errors.New("temporary Undo queue failure")
			}
		}
		undos = append(undos, activity)
		return nil
	}))
	f.drain(worker)
	f.assertCount("SELECT count(*) FROM account_move_jobs WHERE attempts = 1 AND run_at > now()", 1)
	f.assertCount("SELECT count(*) FROM follows WHERE id = $1", 1, oldFollow)
	f.assertCount("SELECT count(*) FROM follows WHERE id = $1 AND show_reblogs", 1, existingFollow)
	if len(sent) != 1 || len(undos) != 1 {
		t.Fatalf("after first failure sent %d Follows and %d Undos", len(sent), len(undos))
	}

	f.exec("UPDATE account_move_jobs SET run_at = now()")
	f.drain(worker)
	f.assertCount("SELECT count(*) FROM account_move_jobs WHERE follow_delivered AND attempts = 1", 1)
	f.assertCount("SELECT count(*) FROM follows WHERE id = $1", 1, oldFollow)
	f.exec("UPDATE account_move_jobs SET run_at = now()")
	f.drain(worker)
	if len(sent) != 2 || sent[0].ID == "" || sent[0].ID != sent[1].ID || len(undos) != 2 || undoAttempts != 2 {
		t.Fatalf("retry sent %d Follows and %d Undos in %d attempts", len(sent), len(undos), undoAttempts)
	}
	f.assertCount("SELECT count(*) FROM account_move_jobs", 0)
	f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1 AND account_id IN ($2, $3, $4)", 3, source, blocked, domainBlocked, remote)
	f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1", 3, source)
	f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1", 1, target)
	f.assertCount("SELECT count(*) FROM follow_requests WHERE target_account_id = $1 AND NOT show_reblogs AND notify AND languages = ARRAY['de']::varchar[]", 1, target)
	f.assertCount("SELECT count(*) FROM list_accounts WHERE list_id = $1 AND account_id = $2 AND follow_request_id IS NOT NULL", 1, list, target)

	deliver("/inbox", targetKey, &activitypub.Activity{
		Type: activitypub.TypeAccept, Actor: targetURI, ActivityObject: sent[1],
	}, http.StatusAccepted)
	f.assertCount("SELECT count(*) FROM follow_requests", 0)
	f.assertCount("SELECT count(*) FROM follows WHERE account_id = $1 AND target_account_id = $2 AND NOT show_reblogs AND notify AND languages = ARRAY['de']::varchar[]", 1, follower, target)
	f.assertCount("SELECT count(*) FROM list_accounts WHERE list_id = $1 AND account_id = $2 AND follow_id IS NOT NULL AND follow_request_id IS NULL", 1, list, target)
}

func TestMoveToLocalAuthorizedFollowerOnly(t *testing.T) {
	f := newMoveFixture(t)
	source := f.account("old", "old.example", "")
	target := f.account("new", "", "")
	follower := f.account("follower", "", "")
	f.follow(follower, source)
	f.follow(target, source)
	f.exec("UPDATE accounts SET locked = true WHERE id = $1", target)
	move := newTestMove("https://old.example/users/old", "https://local.example/users/new")
	f.service.fetch = func(_ context.Context, uri string) (map[string]any, error) {
		t.Fatalf("unexpected remote fetch of %s", uri)
		return nil, nil
	}
	var rejected *apihandler.InboxError
	if err := f.service.HandleMove(f.ctx, move); !errors.As(err, &rejected) || rejected.Status != http.StatusForbidden {
		t.Fatalf("unauthorized local target: %v", err)
	}
	f.exec("INSERT INTO account_aliases (account_id, uri) VALUES ($1, $2)", target, move.Actor)
	if err := f.service.HandleMove(f.ctx, move); err != nil {
		t.Fatal(err)
	}
	worker := NewMoveFollowerWorker(f.pool, moveLocalDomain, func(context.Context, db.Account, string, *activitypub.Activity) error {
		t.Fatal("sent a remote Follow for a local target")
		return nil
	}, moveTestEnqueuer(func(db.Account, string, *activitypub.Activity) error { return nil }))
	f.drain(worker)
	f.assertCount("SELECT count(*) FROM follows WHERE account_id = $1 AND target_account_id = $2 AND NOT show_reblogs AND notify", 1, follower, target)
	f.assertCount("SELECT count(*) FROM follows WHERE account_id = $1 AND target_account_id = $2", 1, target, source)
	f.assertCount("SELECT count(*) FROM follows WHERE account_id = $1 AND target_account_id = $2", 0, follower, source)
	f.assertCount("SELECT count(*) FROM follow_requests", 0)
}

func TestMoveCachesAuthorizedUnknownTarget(t *testing.T) {
	f := newMoveFixture(t)
	source := f.account("old", "old.example", "")
	sourceURI := "https://old.example/users/old"
	targetURI := "https://new.example/users/new"
	f.service.fetch = func(_ context.Context, uri string) (map[string]any, error) {
		if uri != targetURI {
			t.Fatalf("unexpected remote fetch of %s", uri)
		}
		return moveActorDocument(targetURI, "key", sourceURI), nil
	}
	if err := f.service.HandleMove(f.ctx, newTestMove(sourceURI, targetURI)); err != nil {
		t.Fatal(err)
	}
	target, err := f.queries.GetAccountByURI(f.ctx, targetURI)
	if err != nil || target.InboxUrl != targetURI+"/inbox" {
		t.Fatalf("cached target = %+v, %v", target, err)
	}
	f.assertCount("SELECT count(*) FROM account_migrations WHERE account_id = $1 AND target_account_id = $2", 1, source, target.ID)
}

func TestMoveFailedOrBlockedRefollowKeepsOldFollows(t *testing.T) {
	f := newMoveFixture(t)
	source := f.account("old", "old.example", "")
	target := f.account("new", "new.example", "")
	follower := f.account("follower", "", "")
	blocked := f.account("blocked_later", "", "")
	f.follow(follower, source)
	f.follow(blocked, source)
	sourceURI := "https://old.example/users/old"
	targetURI := "https://new.example/users/new"
	f.service.fetch = func(_ context.Context, uri string) (map[string]any, error) {
		return moveActorDocument(uri, "key", sourceURI), nil
	}
	if err := f.service.HandleMove(f.ctx, newTestMove(sourceURI, targetURI)); err != nil {
		t.Fatal(err)
	}

	failedCalls, cancellations := 0, 0
	var sent *activitypub.Activity
	worker := NewMoveFollowerWorker(f.pool, moveLocalDomain, func(_ context.Context, actor db.Account, _ string, activity *activitypub.Activity) error {
		if actor.ID != follower {
			t.Fatalf("Follow sent for blocked follower %d", actor.ID)
		}
		failedCalls++
		sent = activity
		return errors.New("connection lost waiting for Follow delivery response")
	}, moveTestEnqueuer(func(actor db.Account, inbox string, activity *activitypub.Activity) error {
		if actor.ID != follower || inbox != targetURI+"/inbox" {
			t.Fatalf("unexpected Undo to %s: %+v", inbox, activity)
		}
		assertMoveUndoReferencesFollow(t, activity, sent)
		cancellations++
		return nil
	}))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if worked, err := worker.processNext(f.ctx, logger); !worked || err != nil {
		t.Fatalf("prepare Follow: worked %v, error %v", worked, err)
	}
	f.exec("UPDATE account_move_jobs SET attempts = $1 WHERE follower_id = $2", maxMoveDeliveryAttempts-1, follower)
	f.exec("INSERT INTO blocks (account_id, target_account_id) VALUES ($1, $2)", blocked, target)
	f.drain(worker)
	if failedCalls != 1 || cancellations != 1 {
		t.Fatalf("delivery tried %d times and queued %d Undos, want one of each", failedCalls, cancellations)
	}
	f.assertCount("SELECT count(*) FROM account_move_jobs", 0)
	f.assertCount("SELECT count(*) FROM follow_requests", 0)
	f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1", 2, source)
}

func TestMoveCancellationAfterDelivery(t *testing.T) {
	tests := []struct {
		name        string
		blockTarget bool
		acceptEarly bool
	}{
		{name: "source unfollow before Accept"},
		{name: "destination block after Accept", blockTarget: true, acceptEarly: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newMoveFixture(t)
			sourceURI := "https://old.example/users/old"
			targetURI := "https://new.example/users/new"
			source := f.account("old", "old.example", "")
			target := f.account("new", "new.example", "")
			follower := f.account("follower", "", "")
			oldFollow := f.follow(follower, source)
			f.service.fetch = func(_ context.Context, uri string) (map[string]any, error) {
				return moveActorDocument(uri, "key", sourceURI), nil
			}
			if err := f.service.HandleMove(f.ctx, newTestMove(sourceURI, targetURI)); err != nil {
				t.Fatal(err)
			}

			var sent *activitypub.Activity
			var undos []*activitypub.Activity
			worker := NewMoveFollowerWorker(f.pool, moveLocalDomain, func(_ context.Context, _ db.Account, _ string, activity *activitypub.Activity) error {
				if sent != nil {
					t.Fatal("cancelled refollow was sent again")
				}
				sent = activity
				return nil
			}, moveTestEnqueuer(func(actor db.Account, inbox string, activity *activitypub.Activity) error {
				if actor.ID != follower || inbox != targetURI+"/inbox" {
					t.Fatalf("unexpected Undo to %s: %+v", inbox, activity)
				}
				assertMoveUndoReferencesFollow(t, activity, sent)
				undos = append(undos, activity)
				if len(undos) == 1 {
					return errors.New("Undo queue unavailable")
				}
				return nil
			}))
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			for range 3 {
				if worked, err := worker.processNext(f.ctx, logger); !worked || err != nil {
					t.Fatalf("process Follow: worked %v, error %v", worked, err)
				}
			}
			if sent == nil || sent.ID == "" {
				t.Fatal("Follow was not delivered")
			}
			f.assertCount("SELECT count(*) FROM account_move_jobs WHERE follow_delivered", 1)

			accept := &activitypub.Activity{Type: activitypub.TypeAccept, Actor: targetURI, ActivityObject: sent}
			response := NewFollowResponseService(f.queries, moveLocalDomain)
			if tt.acceptEarly {
				if err := response.HandleAccept(f.ctx, accept); err != nil {
					t.Fatal(err)
				}
				f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1 AND uri = $2", 1, target, sent.ID)
			}
			if tt.blockTarget {
				f.exec("INSERT INTO blocks (account_id, target_account_id) VALUES ($1, $2)", follower, target)
			} else {
				f.exec("DELETE FROM follows WHERE id = $1", oldFollow)
			}

			f.drain(worker)
			f.assertCount("SELECT count(*) FROM account_move_jobs WHERE cancelled AND attempts = 1", 1)
			f.assertCount("SELECT count(*) FROM follow_requests WHERE target_account_id = $1", 0, target)
			f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1", 0, target)
			if err := response.HandleAccept(f.ctx, accept); err != nil {
				t.Fatal(err)
			}
			f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1", 0, target)

			// A late Accept for the cancelled request must also leave any
			// later independent request intact.
			if !tt.blockTarget {
				newRequest := f.insert("INSERT INTO follow_requests (account_id, target_account_id) VALUES ($1, $2) RETURNING id", follower, target)
				if err := response.HandleAccept(f.ctx, accept); err != nil {
					t.Fatal(err)
				}
				f.assertCount("SELECT count(*) FROM follow_requests WHERE id = $1", 1, newRequest)
				f.assertCount("SELECT count(*) FROM follows WHERE target_account_id = $1", 0, target)
			}

			f.exec("UPDATE account_move_jobs SET run_at = now()")
			f.drain(worker)
			if len(undos) != 2 || undos[0].ID == "" || undos[0].ID != undos[1].ID {
				t.Fatalf("cancellation retries = %+v", undos)
			}
			f.assertCount("SELECT count(*) FROM account_move_jobs", 0)
			assertMoveUndoReceived(t, undos[1], sent, tt.acceptEarly)
		})
	}
}

func assertMoveUndoReferencesFollow(t *testing.T, undo, sent *activitypub.Activity) {
	t.Helper()
	follow, ok := undo.ActivityObject.(*activitypub.Activity)
	if !ok || sent == nil || undo.Type != activitypub.TypeUndo || undo.Actor != sent.Actor ||
		follow.Type != activitypub.TypeFollow || follow.ID != sent.ID || follow.Actor != sent.Actor ||
		follow.ActivityObject != sent.ActivityObject {
		t.Fatalf("Undo must embed the sent Follow: got %+v, sent %+v", follow, sent)
	}
}

func assertMoveUndoReceived(t *testing.T, undo, sent *activitypub.Activity, accepted bool) {
	t.Helper()
	followerURI := extractActorURI(sent.Actor)
	targetURI := extractObjectURI(sent.ActivityObject)
	key, publicKey := newInboxKey(t, followerURI)
	follower := db.Account{ID: 1, Uri: followerURI, PublicKey: publicKey,
		Domain: pgtype.Text{String: activitypub.ExtractDomain(followerURI), Valid: true}}
	target := db.Account{ID: 2, Uri: targetURI}
	store := newUndoStore()
	store.accounts[followerURI] = follower
	store.accounts[targetURI] = target
	relation := followKey{accountID: follower.ID, targetID: target.ID}
	followURI := pgtype.Text{String: sent.ID, Valid: true}
	if accepted {
		store.follows[relation] = db.Follow{AccountID: follower.ID, TargetAccountID: target.ID, Uri: followURI}
	} else {
		store.followRequests[relation] = db.FollowRequest{AccountID: follower.ID, TargetAccountID: target.ID, Uri: followURI}
	}

	domain := activitypub.ExtractDomain(targetURI)
	handler := apihandler.NewFederationHandler(cachedActorStore{accounts: store.accounts}, domain)
	handler.RegisterInboxHandler(activitypub.TypeUndo, NewUndoService(store, domain).HandleUndo)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	response := postMoveActivity(t, mux, "https://"+domain+"/inbox", key, undo)
	if response.Code != http.StatusAccepted {
		t.Fatalf("recipient inbox returned %d for Undo: %s", response.Code, response.Body)
	}
	if len(store.followRequests) != 0 || len(store.follows) != 0 {
		t.Fatal("recipient inbox left the cancelled Follow in place")
	}
}

func TestConcurrentMovesCannotCreateCycle(t *testing.T) {
	f := newMoveFixture(t)
	a := "https://a.example/users/alice"
	b := "https://b.example/users/bob"
	f.account("alice", "a.example", "")
	f.account("bob", "b.example", "")
	ready := make(chan struct{}, 2)
	run := make(chan struct{})
	f.service.fetch = func(ctx context.Context, uri string) (map[string]any, error) {
		alias := a
		if uri == a {
			alias = b
		}
		ready <- struct{}{}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-run:
			return moveActorDocument(uri, "key", alias), nil
		}
	}
	ctx, cancel := context.WithTimeout(f.ctx, 5*time.Second)
	defer cancel()
	results := make(chan error, 2)
	go func() { results <- f.service.HandleMove(ctx, newTestMove(a, b)) }()
	go func() { results <- f.service.HandleMove(ctx, newTestMove(b, a)) }()
	for range 2 {
		select {
		case <-ready:
		case <-ctx.Done():
			t.Fatal("Moves did not arrive together")
		}
	}
	close(run)
	counts := []int{}
	for range 2 {
		err := <-results
		var inboxErr *apihandler.InboxError
		switch {
		case err == nil:
			counts = append(counts, http.StatusAccepted)
		case errors.As(err, &inboxErr):
			counts = append(counts, inboxErr.Status)
		default:
			t.Fatal(err)
		}
	}
	slices.Sort(counts)
	if !slices.Equal(counts, []int{http.StatusAccepted, http.StatusConflict}) {
		t.Fatalf("concurrent Moves returned %v", counts)
	}
	f.assertCount("SELECT count(*) FROM account_migrations", 1)
	f.assertCount("SELECT count(*) FROM accounts WHERE moved_to_account_id IS NOT NULL", 1)
}

func newTestMove(source, target string) *activitypub.Activity {
	return &activitypub.Activity{
		Type: activitypub.TypeMove, ID: source + "#moves/10",
		Actor: source, ActivityObject: source, Target: map[string]any{"id": target},
	}
}

func moveActorDocument(uri, key string, aliases any) map[string]any {
	return map[string]any{
		"id": uri, "type": "Person", "inbox": uri + "/inbox",
		"alsoKnownAs": aliases, "publicKey": map[string]any{"publicKeyPem": key},
	}
}

func postMoveActivity(t *testing.T, handler http.Handler, inbox string, key inboxKey, activity *activitypub.Activity) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(activity)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, inbox, bytes.NewReader(body))
	request.Header.Set("Content-Type", activitypub.ActivityPubContentType)
	signer, err := activitypub.NewHTTPSigner(key.id, key.privatePEM)
	if err != nil {
		t.Fatal(err)
	}
	if err := signer.Sign(request, body); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

type moveTestEnqueuer func(db.Account, string, *activitypub.Activity) error

func (e moveTestEnqueuer) Enqueue(actor db.Account, inbox string, activity *activitypub.Activity) error {
	return e(actor, inbox, activity)
}

type moveFixture struct {
	*federationFixture
	service *MoveService
}

func newMoveFixture(t *testing.T) *moveFixture {
	t.Helper()
	f := newFederationFixture(t, "move")
	return &moveFixture{federationFixture: f, service: NewMoveService(f.pool, moveLocalDomain)}
}

type federationFixture struct {
	t       *testing.T
	ctx     context.Context
	pool    *pgxpool.Pool
	queries *db.Queries
}

func newFederationFixture(t *testing.T, namePrefix string) *federationFixture {
	t.Helper()
	if testing.Short() {
		testenv.SkipService(t, "federation test requires PostgreSQL")
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		for _, key := range []string{"DB_HOST", "DB_PORT", "DB_USER", "DB_PASS", "DB_NAME",
			"GOTODON_DATABASE_HOST", "GOTODON_DATABASE_PORT", "GOTODON_DATABASE_USER",
			"GOTODON_DATABASE_PASSWORD", "GOTODON_DATABASE_DATABASE"} {
			if os.Getenv(key) != "" {
				cfg, err := config.Load()
				if err != nil {
					t.Fatal(err)
				}
				dsn = cfg.Database.DSN()
				break
			}
		}
	}
	if dsn == "" {
		testenv.SkipService(t, "set DATABASE_URL or DB_* for the federation test")
	}

	ctx := t.Context()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("gotodon_%s_%d", namePrefix, time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		_ = admin.Close(context.Background())
	})
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	connCfg := admin.Config()
	connCfg.Database = name
	migrationDB := stdlib.OpenDB(*connCfg)
	defer migrationDB.Close()
	provider, err := goose.NewProvider(goose.DialectPostgres, migrationDB, migrations.Migrations)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := provider.Up(ctx); err != nil {
		t.Fatal(err)
	}
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	poolCfg.ConnConfig = connCfg
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return &federationFixture{t: t, ctx: ctx, pool: pool, queries: db.New(pool)}
}

func (f *moveFixture) account(username, domain, pem string) int64 {
	f.t.Helper()
	host, privateKey := domain, pgtype.Text{}
	if domain == "" {
		host = moveLocalDomain
		privateKey = pgtype.Text{String: "local-key", Valid: true}
	}
	uri := "https://" + host + "/users/" + username
	return f.insert(`INSERT INTO accounts (username, domain, uri, inbox_url, public_key, private_key)
		VALUES ($1, NULLIF($2, ''), $3, $4, $5, $6) RETURNING id`,
		username, domain, uri, uri+"/inbox", pem, privateKey)
}

func (f *moveFixture) follow(follower, target int64) int64 {
	f.t.Helper()
	return f.insert(`INSERT INTO follows (account_id, target_account_id, show_reblogs, notify, languages)
		VALUES ($1, $2, false, true, ARRAY['de']) RETURNING id`, follower, target)
}

func (f *federationFixture) insert(sql string, args ...any) int64 {
	f.t.Helper()
	var id int64
	if err := f.pool.QueryRow(f.ctx, sql, args...).Scan(&id); err != nil {
		f.t.Fatalf("query %q: %v", sql, err)
	}
	return id
}

func (f *federationFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (f *federationFixture) assertCount(sql string, want int64, args ...any) {
	f.t.Helper()
	if got := f.insert(sql, args...); got != want {
		f.t.Fatalf("%s = %d, want %d", sql, got, want)
	}
}

func (f *moveFixture) drain(worker *MoveFollowerWorker) {
	f.t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for range 20 {
		worked, err := worker.processNext(f.ctx, logger)
		if err != nil {
			f.t.Fatal(err)
		}
		if !worked {
			return
		}
	}
	f.t.Fatal("Move jobs did not drain")
}
