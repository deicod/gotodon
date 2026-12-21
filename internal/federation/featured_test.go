package federation

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	apihandler "github.com/deicod/gotodon/internal/api/activitypub"
	"github.com/deicod/gotodon/pkg/activitypub"
	"github.com/deicod/gotodon/pkg/safehttp/safehttptest"
)

func TestFeaturedInboxMembership(t *testing.T) {
	f := newFederationFixture(t, "featured")
	const localDomain = "local.test"
	const remoteDomain = "remote.example.com"
	const actor = "https://" + remoteDomain + "/users/alice"
	const otherActor = "https://" + remoteDomain + "/users/bob"
	const target = actor + "/collections/featured"
	const otherTarget = otherActor + "/collections/featured"
	const post = actor + "/statuses/1"
	const otherPost = otherActor + "/statuses/1"
	const fetchedPost = actor + "/statuses/fetched"
	const embeddedPost = actor + "/statuses/embedded"
	const unknownPost = actor + "/statuses/unknown"
	const gonePost = actor + "/statuses/gone"
	const wrongAuthor = actor + "/statuses/wrong-author"
	const wrongID = actor + "/statuses/wrong-id"
	const privatePost = actor + "/statuses/private"
	const deletedPost = actor + "/statuses/deleted"

	ownerKey, ownerPEM := newInboxKey(t, actor)
	otherKey, otherPEM := newInboxKey(t, otherActor)
	ownerID := f.insert(`INSERT INTO accounts (username, domain, uri, public_key, featured_collection_url)
		VALUES ('alice', $1, $2, $3, $4) RETURNING id`, remoteDomain, actor, ownerPEM, target)
	otherID := f.insert(`INSERT INTO accounts (username, domain, uri, public_key)
		VALUES ('bob', $1, $2, $3) RETURNING id`, remoteDomain, otherActor, otherPEM)
	f.exec(`INSERT INTO statuses (uri, account_id, local) VALUES ($1, $2, false), ($3, $4, false)`, post, ownerID, otherPost, otherID)
	f.exec(`INSERT INTO tombstones (uri, account_id) VALUES ($1, $2)`, deletedPost, ownerID)

	note := func(uri, author, audience string) map[string]any {
		return map[string]any{"id": uri, "type": "Note", "attributedTo": author, "to": []string{audience}, "content": "A pinned post"}
	}
	objects := &mapObjectFetcher{objects: map[string]any{
		wrongAuthor: note(wrongAuthor, otherActor, activitypub.PublicAudience),
		wrongID:     note(otherActor+"/statuses/injected", actor, activitypub.PublicAudience),
		privatePost: note(privatePost, actor, actor+"/followers"),
		deletedPost: note(deletedPost, actor, activitypub.PublicAudience),
	}}
	fed := apihandler.NewFederationHandler(f.queries, localDomain)
	fetcher := NewRemoteStatusFetcher(f.queries, localDomain, fed.ActorFetcher())
	fetcher.objectFetcher = objects
	actors := NewRemoteActorResolver(f.queries, localDomain)
	actorFetcher := &resolverActorFetcher{payload: actorPayload{
		ID: otherActor, Type: activitypub.TypePerson, PreferredUsername: "bob",
		Inbox: otherActor + "/inbox", Featured: otherTarget, HasPublicKey: true, PublicKey: otherPEM,
	}}
	actors.fetcher = actorFetcher
	service := NewFeaturedService(f.queries, localDomain, actors, fetcher)
	fed.RegisterInboxHandler(activitypub.TypeAdd, service.HandleChange)
	fed.RegisterInboxHandler(activitypub.TypeRemove, service.HandleChange)
	mux := http.NewServeMux()
	fed.RegisterRoutes(mux)

	const inbox = "/inbox"
	const personalInbox = "/users/local/inbox"
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	deliver := func(path string, key inboxKey, seconds int, activity activitypub.Activity, want int) {
		t.Helper()
		body, err := json.Marshal(activity)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "https://"+localDomain+path, bytes.NewReader(body))
		req.Header.Set("Date", start.Add(time.Duration(seconds)*time.Second).Format(http.TimeFormat))
		if key.id != "" {
			signer, err := activitypub.NewHTTPSigner(key.id, key.privatePEM)
			if err != nil {
				t.Fatal(err)
			}
			if err := signer.Sign(req, body); err != nil {
				t.Fatal(err)
			}
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("%s %s at %s returned %d, want %d: %s", activity.Type, body, path, rec.Code, want, rec.Body.String())
		}
	}
	assertPins := func(accountID int64, want ...string) {
		t.Helper()
		statuses, err := f.queries.GetPinnedStatuses(t.Context(), accountID)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(statuses))
		for _, status := range statuses {
			got = append(got, status.Uri.String)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("account %d pins = %v, want %v", accountID, got, want)
		}
	}
	accepted := http.StatusAccepted
	add := activitypub.Activity{Type: activitypub.TypeAdd, Actor: actor, Target: target, ActivityObject: post}
	remove := activitypub.Activity{Type: activitypub.TypeRemove, Actor: actor, Target: map[string]any{"id": target}, ActivityObject: map[string]any{"id": post}}
	deliver(inbox, inboxKey{}, 0, add, http.StatusUnauthorized)
	deliver(inbox, otherKey, 0, add, http.StatusUnauthorized)
	assertPins(ownerID)
	deliver(inbox, ownerKey, 0, add, accepted)
	deliver(personalInbox, ownerKey, 1, add, accepted)
	assertPins(ownerID, post)

	otherAdd := activitypub.Activity{Type: activitypub.TypeAdd, Actor: otherActor, Target: otherTarget, ActivityObject: otherPost}
	actorFetcher.err = errors.New("actor document temporarily unavailable")
	deliver(inbox, otherKey, 2, otherAdd, http.StatusInternalServerError)
	assertPins(otherID)
	if actorFetcher.calls != 1 {
		t.Fatalf("actor metadata fetches = %d, want 1", actorFetcher.calls)
	}
	actorFetcher.err = nil
	// An incomplete account can also be fresh. Retrying the same delivery
	// still needs to fetch the advertised collection before creating the pin.
	f.exec(`UPDATE accounts SET last_webfingered_at = now() WHERE id = $1`, otherID)
	deliver(inbox, otherKey, 2, otherAdd, accepted)
	assertPins(otherID, otherPost)
	if actorFetcher.calls != 2 {
		t.Fatalf("actor metadata fetches = %d, want 2", actorFetcher.calls)
	}

	foreign := remove
	foreign.Actor = otherActor
	deliver(inbox, otherKey, 3, foreign, accepted)
	foreign.Type = activitypub.TypeAdd
	foreign.Target = otherTarget
	deliver(inbox, otherKey, 3, foreign, accepted)
	assertPins(ownerID, post)
	assertPins(otherID, otherPost)

	deliver(inbox, inboxKey{}, 3, remove, http.StatusUnauthorized)
	assertPins(ownerID, post)
	deliver(inbox, ownerKey, 3, remove, accepted)
	deliver(personalInbox, ownerKey, 4, remove, accepted)
	assertPins(ownerID)
	deliver(personalInbox, ownerKey, 0, add, accepted)
	assertPins(ownerID)
	deliver(inbox, ownerKey, 5, add, accepted)
	assertPins(ownerID, post)

	identified := remove
	identified.ID = actor + "#unpin-1"
	deliver(inbox, ownerKey, 6, identified, accepted)
	assertPins(ownerID)
	deliver(inbox, ownerKey, 7, add, accepted)
	deliver(personalInbox, ownerKey, 8, identified, accepted)
	assertPins(ownerID, post)

	for _, object := range []any{nil, "not-a-url", wrongAuthor, wrongID, privatePost, deletedPost,
		map[string]any{"id": post, "type": "Hashtag"}, otherPost} {
		change := add
		change.ActivityObject = object
		deliver(inbox, ownerKey, 9, change, accepted)
		assertPins(ownerID, post)
	}
	change := remove
	change.ActivityObject = fetchedPost
	deliver(inbox, ownerKey, 10, change, accepted)
	if objects.calls[fetchedPost]+objects.calls[deletedPost]+objects.calls[otherPost] != 0 {
		t.Fatalf("unexpected fetches: %v", objects.calls)
	}
	change = add
	change.Target = actor + "/collections/tags"
	change.ActivityObject = fetchedPost
	deliver(inbox, ownerKey, 10, change, accepted)
	if objects.calls[fetchedPost] != 0 {
		t.Fatal("an unrelated collection triggered a status fetch")
	}

	var fetchAttempts atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch "https://" + r.Host + r.URL.Path {
		case unknownPost:
			w.WriteHeader(http.StatusNotFound)
		case gonePost:
			w.WriteHeader(http.StatusGone)
		case fetchedPost:
			if fetchAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", activitypub.ActivityPubContentType)
			if err := json.NewEncoder(w).Encode(note(fetchedPost, actor, activitypub.PublicAudience)); err != nil {
				t.Errorf("write post: %v", err)
			}
		default:
			t.Errorf("unexpected fetch of %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(origin.Close)
	fetcher.objectFetcher = &httpObjectFetcher{client: safehttptest.Client(t, map[string]*httptest.Server{remoteDomain: origin})}

	change.Target = target
	for _, missing := range []string{unknownPost, gonePost} {
		change.ActivityObject = missing
		deliver(inbox, ownerKey, 11, change, accepted)
		assertPins(ownerID, post)
	}
	change.ActivityObject = fetchedPost
	deliver(inbox, ownerKey, 11, change, http.StatusInternalServerError)
	assertPins(ownerID, post)
	// Retrying the same signed delivery must fetch the post again.
	deliver(inbox, ownerKey, 11, change, accepted)
	assertPins(ownerID, fetchedPost, post)
	if got := fetchAttempts.Load(); got != 2 {
		t.Fatalf("fetch attempts = %d, want 2", got)
	}
	change.ActivityObject = note(embeddedPost, actor, activitypub.PublicAudience)
	deliver(inbox, ownerKey, 12, change, accepted)
	assertPins(ownerID, embeddedPost, fetchedPost, post)
	f.assertCount(`SELECT count(*) FROM statuses WHERE account_id = $1`, 3, ownerID)
}
