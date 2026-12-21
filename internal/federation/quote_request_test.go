package federation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	apihandler "github.com/deicod/gotodon/internal/api/activitypub"
	"github.com/deicod/gotodon/internal/db"
	"github.com/deicod/gotodon/pkg/activitypub"
)

const (
	quoteLocalDomain = "local.example"
	quoteAuthorURI   = "https://local.example/users/alice"
	quoteActorURI    = "https://remote.example.com/users/bob"
)

type quoteFixture struct {
	*federationFixture
	service           *QuoteRequestService
	mux               *http.ServeMux
	signer            *activitypub.HTTPSigner
	author, requester int64
	outbound          *recordingEnqueuer
	authorPublicKey   string
}

func newQuoteFixture(t *testing.T) *quoteFixture {
	t.Helper()
	f := newFederationFixture(t, "quote")
	authorKey, authorPublic := newInboxKey(t, quoteAuthorURI)
	actorKey, actorPublic := newInboxKey(t, quoteActorURI)
	alice := f.insert(`INSERT INTO accounts (username, uri, public_key, private_key)
		VALUES ('alice', $1, $2, $3) RETURNING id`, quoteAuthorURI, authorPublic, authorKey.privatePEM)
	bob := f.insert(`INSERT INTO accounts (username, domain, uri, public_key, inbox_url, shared_inbox_url)
		VALUES ('bob', 'remote.example.com', $1, $2, $3, 'https://remote.example.com/inbox') RETURNING id`,
		quoteActorURI, actorPublic, quoteActorURI+"/inbox")
	handler := apihandler.NewFederationHandler(f.queries, quoteLocalDomain)
	responses := &recordingEnqueuer{}
	service := NewQuoteRequestService(f.pool, quoteLocalDomain, NewRemoteActorResolver(f.queries, quoteLocalDomain), responses)
	service.fetchInstrument = func(context.Context, db.Account, string) (map[string]any, error) {
		t.Error("unexpected instrument fetch")
		return nil, errors.New("unexpected fetch")
	}
	handler.RegisterInboxHandler(activitypub.TypeQuoteRequest, service.HandleQuoteRequest)
	handler.RegisterInboxHandler(activitypub.TypeCreate, NewCreateService(f.queries, quoteLocalDomain, handler.ActorFetcher()).HandleCreate)
	handler.RegisterInboxHandler(activitypub.TypeUpdate, NewUpdateService(f.queries, quoteLocalDomain, handler.ActorFetcher()).HandleUpdate)
	mux := http.NewServeMux()
	handler.RegisterRoutes(mux)
	signer, err := activitypub.NewHTTPSigner(actorKey.id, actorKey.privatePEM)
	if err != nil {
		t.Fatal(err)
	}
	return &quoteFixture{
		federationFixture: f, service: service, mux: mux, signer: signer,
		author: alice, requester: bob, outbound: responses, authorPublicKey: authorPublic,
	}
}

func (f *quoteFixture) target(name string, visibility, policy int32) string {
	f.t.Helper()
	id := f.insert(`INSERT INTO statuses (account_id, text, local, visibility, quote_approval_policy)
		VALUES ($1, $2, true, $3, $4) RETURNING id`, f.author, name, visibility, policy)
	uri := quoteAuthorURI + "/statuses/" + strconv.FormatInt(id, 10)
	f.exec("UPDATE statuses SET uri = $1 WHERE id = $2", uri, id)
	return uri
}

func testQuoteRequest(name, target string) *activitypub.Activity {
	return &activitypub.Activity{
		Context: activitypub.QuoteRequestContext(),
		ID:      quoteActorURI + "/quote_requests/" + name,
		Type:    activitypub.TypeQuoteRequest, Actor: quoteActorURI, ActivityObject: target,
		Instrument: map[string]any{
			"type": "Note", "id": quoteActorURI + "/statuses/" + name, "attributedTo": quoteActorURI,
			"quote": target, "to": []string{activitypub.PublicAudience},
		},
	}
}

func postQuoteRequest(t *testing.T, handler http.Handler, path string, signer *activitypub.HTTPSigner, activity *activitypub.Activity) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(activity)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "https://"+quoteLocalDomain+path, bytes.NewReader(body))
	req.Header.Set("Content-Type", activitypub.ActivityPubContentType)
	if signer != nil {
		if err := signer.Sign(req, body); err != nil {
			t.Fatal(err)
		}
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestQuoteRequestInbox_SignedResponseAndStamp(t *testing.T) {
	f := newQuoteFixture(t)
	target := f.target("public", httpVisibilityPublic, activitypub.QuoteApprovalPublic)
	activity := testQuoteRequest("first", target)
	forgedKey, _ := newInboxKey(t, quoteActorURI)
	forged, err := activitypub.NewHTTPSigner(forgedKey.id, forgedKey.privatePEM)
	if err != nil {
		t.Fatal(err)
	}
	for _, signer := range []*activitypub.HTTPSigner{nil, forged} {
		rec := postQuoteRequest(t, f.mux, "/inbox", signer, activity)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad signature: %d %s", rec.Code, rec.Body.String())
		}
	}
	f.assertCount("SELECT count(*) FROM inbound_quote_requests", 0)
	f.assertCount("SELECT count(*) FROM quotes", 0)

	for _, inbox := range []string{"/users/alice/inbox", "/inbox", "/users/alice/inbox"} {
		rec := postQuoteRequest(t, f.mux, inbox, f.signer, activity)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", inbox, rec.Code, rec.Body.String())
		}
	}
	f.assertCount("SELECT count(*) FROM inbound_quote_requests WHERE response_queued", 1)
	f.assertCount("SELECT count(*) FROM quotes WHERE state = 1", 1)
	if len(f.outbound.calls) != 1 {
		t.Fatalf("enqueued %d responses for one request", len(f.outbound.calls))
	}
	denied := testQuoteRequest("second", f.target("nobody", httpVisibilityPublic, 0))
	for _, path := range []string{"/inbox", "/users/alice/inbox"} {
		rec := postQuoteRequest(t, f.mux, path, f.signer, denied)
		if rec.Code != http.StatusAccepted || len(f.outbound.calls) != 2 {
			t.Fatalf("denied quote: %d %s with %d responses", rec.Code, rec.Body.String(), len(f.outbound.calls))
		}
	}

	responses := make(chan activitypub.Activity, 2)
	remote := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.URL.Path != "/users/bob/inbox" {
			t.Errorf("delivered to %s", r.URL.Path)
		}
		signature, err := activitypub.NewHTTPVerifier().ParseRequest(r, raw)
		if err != nil {
			t.Error(err)
		} else if err := signature.Verify(f.authorPublicKey); signature.KeyID != quoteAuthorURI+"#main-key" || err != nil {
			t.Errorf("signature key = %q, error = %v", signature.KeyID, err)
		}
		var response activitypub.Activity
		if err := json.Unmarshal(raw, &response); err != nil {
			t.Error(err)
		}
		responses <- response
		w.WriteHeader(http.StatusAccepted)
	}))
	defer remote.Close()
	delivery := routedDeliveryService(t, map[string]*httptest.Server{"remote.example.com": remote})
	for _, call := range f.outbound.calls {
		if err := delivery.DeliverActivity(f.ctx, call.localActor, call.inbox, call.activity); err != nil {
			t.Fatal(err)
		}
	}
	accept, reject := <-responses, <-responses
	for i, response := range []activitypub.Activity{accept, reject} {
		sent := []*activitypub.Activity{activity, denied}[i]
		object, ok := response.ActivityObject.(map[string]any)
		if !ok || object["type"] != activitypub.TypeQuoteRequest || object["id"] != sent.ID ||
			object["actor"] != quoteActorURI || object["object"] != sent.ActivityObject ||
			object["instrument"] != extractObjectURI(sent.Instrument) || response.Actor != quoteAuthorURI ||
			len(response.To) != 1 || response.To[0] != quoteActorURI {
			t.Fatalf("response does not identify the request: %+v", response)
		}
	}
	if reject.Type != activitypub.TypeReject || reject.Result != nil {
		t.Fatalf("Reject = %+v", reject)
	}
	stampURL, ok := accept.Result.(string)
	if accept.Type != activitypub.TypeAccept || !ok || !strings.HasPrefix(stampURL, quoteAuthorURI+"/quote_authorizations/") {
		t.Fatalf("Accept = %+v", accept)
	}
	stampReq := httptest.NewRequest(http.MethodGet, stampURL, nil)
	stampReq.Header.Set("Accept", activitypub.ActivityPubContentType)
	stamp := httptest.NewRecorder()
	f.mux.ServeHTTP(stamp, stampReq)
	var document map[string]any
	if stamp.Code != http.StatusOK || json.Unmarshal(stamp.Body.Bytes(), &document) != nil ||
		document["id"] != stampURL || document["type"] != "QuoteAuthorization" ||
		document["attributedTo"] != quoteAuthorURI || document["interactingObject"] != extractObjectURI(activity.Instrument) ||
		document["interactionTarget"] != target {
		t.Fatalf("stamp: %d %s", stamp.Code, stamp.Body.String())
	}
	activity.Instrument = denied.Instrument
	if rec := postQuoteRequest(t, f.mux, "/inbox", f.signer, activity); rec.Code != http.StatusBadRequest {
		t.Fatalf("reused request ID: %d %s", rec.Code, rec.Body.String())
	}
}

func TestQuoteRequestInbox_ConcurrentDeliveries(t *testing.T) {
	f := newQuoteFixture(t)
	request := testQuoteRequest("concurrent", f.target("public", httpVisibilityPublic, activitypub.QuoteApprovalPublic))
	note := request.Instrument.(map[string]any)
	request.Instrument = extractObjectURI(note)

	fetchStarted := make(chan struct{}, 2)
	releaseFetch := make(chan struct{})
	f.service.fetchInstrument = func(ctx context.Context, _ db.Account, _ string) (map[string]any, error) {
		fetchStarted <- struct{}{}
		select {
		case <-releaseFetch:
			return note, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var queued atomic.Int64
	f.service.delivery = moveTestEnqueuer(func(_ db.Account, _ string, response *activitypub.Activity) error {
		if response.Type != activitypub.TypeAccept {
			t.Errorf("response = %s, want Accept", response.Type)
		}
		queued.Add(1)
		return nil
	})
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, path := range []string{"/inbox", "/users/alice/inbox"} {
		go func() { results <- postQuoteRequest(t, f.mux, path, f.signer, request) }()
	}
	timeout := time.NewTimer(10 * time.Second)
	defer timeout.Stop()
	for range 2 {
		select {
		case <-fetchStarted:
		case <-timeout.C:
			close(releaseFetch)
			t.Fatal("both deliveries did not reach the instrument fetch")
		}
	}
	close(releaseFetch)
	for range 2 {
		select {
		case rec := <-results:
			if rec.Code != http.StatusAccepted {
				t.Errorf("concurrent request: %d %s", rec.Code, rec.Body.String())
			}
		case <-timeout.C:
			t.Fatal("inbox delivery did not finish")
		}
	}
	if n := queued.Load(); n != 1 {
		t.Errorf("queued %d responses, want 1", n)
	}
	f.assertCount("SELECT count(*) FROM quotes WHERE state = 1", 1)
}

func TestQuoteRequestInbox_PreservesDirectRecipientsBeforeCreate(t *testing.T) {
	f := newQuoteFixture(t)
	carolURI := "https://local.example/users/carol"
	daveURI := "https://local.example/users/dave"
	carol := f.insert("INSERT INTO accounts (username, uri) VALUES ('carol', $1) RETURNING id", carolURI)
	f.insert("INSERT INTO accounts (username, uri) VALUES ('dave', $1) RETURNING id", daveURI)
	request := testQuoteRequest("direct-before-create", f.target("original", httpVisibilityPublic, activitypub.QuoteApprovalPublic))
	note := request.Instrument.(map[string]any)
	note["to"] = []string{quoteAuthorURI}
	note["cc"] = []string{carolURI}
	note["tag"] = []any{map[string]any{"type": "Mention", "href": daveURI, "name": "@dave"}}
	request.To = []string{daveURI}
	if rec := postQuoteRequest(t, f.mux, "/inbox", f.signer, request); rec.Code != http.StatusAccepted {
		t.Fatalf("QuoteRequest: %d %s", rec.Code, rec.Body.String())
	}
	if len(f.outbound.calls) != 1 || f.outbound.calls[0].activity.Type != activitypub.TypeAccept {
		t.Fatalf("deliveries = %+v, want one Accept", f.outbound.calls)
	}
	status, err := f.queries.GetStatusByURI(f.ctx, pgtype.Text{String: extractObjectURI(note), Valid: true})
	if err != nil || status.Visibility != httpVisibilityDirect {
		t.Fatalf("direct quoting post = %+v, %v", status, err)
	}
	assertRecipients := func() {
		t.Helper()
		f.assertCount("SELECT count(*) FROM mentions WHERE status_id = $1", 2, status.ID)
		f.assertCount("SELECT count(*) FROM mentions WHERE status_id = $1 AND account_id IN ($2, $3)", 2, status.ID, f.author, carol)
		f.assertCount(`SELECT count(*) FROM account_conversations
			WHERE account_id IN ($1, $2) AND $3 = ANY(status_ids)`, 2, f.author, carol, status.ID)
		f.assertCount("SELECT count(*) FROM notifications WHERE activity_type = 'Status' AND activity_id = $1", 0, status.ID)
	}
	assertRecipients()
	create := &activitypub.Activity{
		Type: activitypub.TypeCreate, Actor: quoteActorURI, ID: quoteActorURI + "/creates/direct-before-create",
		ActivityObject: note,
	}
	if rec := postQuoteRequest(t, f.mux, "/users/carol/inbox", f.signer, create); rec.Code != http.StatusAccepted {
		t.Fatalf("Create after QuoteRequest: %d %s", rec.Code, rec.Body.String())
	}
	assertRecipients()
}

func TestQuoteRequestInbox_UpdatesAcceptedContentlessQuote(t *testing.T) {
	f := newQuoteFixture(t)
	target := f.target("original", httpVisibilityPublic, activitypub.QuoteApprovalPublic)
	request := testQuoteRequest("quote-only", target)
	if rec := postQuoteRequest(t, f.mux, "/inbox", f.signer, request); rec.Code != http.StatusAccepted {
		t.Fatalf("QuoteRequest: %d %s", rec.Code, rec.Body.String())
	}
	if len(f.outbound.calls) != 1 || f.outbound.calls[0].activity.Type != activitypub.TypeAccept {
		t.Fatalf("deliveries = %+v, want one Accept", f.outbound.calls)
	}
	note := request.Instrument.(map[string]any)
	note["content"] = ""
	note["attachment"] = []any{}
	note["summary"] = "Updated content warning"
	note["sensitive"] = true
	note["quoteAuthorization"] = f.outbound.calls[0].activity.Result
	update := &activitypub.Activity{
		Type: activitypub.TypeUpdate, Actor: quoteActorURI, ID: quoteActorURI + "/updates/quote-only",
		ActivityObject: note,
	}
	if rec := postQuoteRequest(t, f.mux, "/inbox", f.signer, update); rec.Code != http.StatusAccepted {
		t.Fatalf("Update with same quote: %d %s", rec.Code, rec.Body.String())
	}
	statusURI := pgtype.Text{String: extractObjectURI(note), Valid: true}
	status, err := f.queries.GetStatusByURI(f.ctx, statusURI)
	if err != nil || status.Text != "" || status.SpoilerText != "Updated content warning" || !status.Sensitive {
		t.Fatalf("updated quote-only post = %+v, %v", status, err)
	}

	note["summary"] = "Unapproved change"
	note["quote"] = quoteAuthorURI + "/statuses/different"
	if rec := postQuoteRequest(t, f.mux, "/inbox", f.signer, update); rec.Code != http.StatusBadRequest {
		t.Fatalf("Update with changed quote: %d %s", rec.Code, rec.Body.String())
	}
	note["quote"] = target
	f.exec("UPDATE quotes SET state = 3 WHERE status_id = $1", status.ID)
	if rec := postQuoteRequest(t, f.mux, "/inbox", f.signer, update); rec.Code != http.StatusBadRequest {
		t.Fatalf("Update with revoked quote: %d %s", rec.Code, rec.Body.String())
	}
	f.assertCount("SELECT count(*) FROM status_edits WHERE status_id = $1", 1, status.ID)
}

func TestQuoteRequestInbox_PolicyAndAudience(t *testing.T) {
	f := newQuoteFixture(t)
	cases := []struct {
		name       string
		policy     int32
		visibility int32
		setup      func()
		change     func(*activitypub.Activity)
		want       string
		code       int
	}{
		{name: "unknown", change: func(a *activitypub.Activity) { a.ActivityObject = quoteAuthorURI + "/statuses/missing" }},
		{name: "followers-only target", visibility: httpVisibilityPrivate, policy: activitypub.QuoteApprovalPublic},
		{name: "direct target", visibility: httpVisibilityDirect, policy: activitypub.QuoteApprovalPublic},
		{name: "limited target", visibility: 4, policy: activitypub.QuoteApprovalPublic},
		{name: "manual approval", policy: activitypub.QuoteApprovalPublic >> 16, want: activitypub.TypeReject},
		{name: "non-follower", policy: activitypub.QuoteApprovalFollowers, want: activitypub.TypeReject},
		{name: "pending follow", policy: activitypub.QuoteApprovalFollowers, want: activitypub.TypeReject, setup: func() {
			f.exec("INSERT INTO follow_requests (account_id, target_account_id) VALUES ($1, $2)", f.requester, f.author)
		}},
		{name: "follower", policy: activitypub.QuoteApprovalFollowers, visibility: httpVisibilityUnlisted, want: activitypub.TypeAccept, setup: func() {
			f.exec("INSERT INTO follows (account_id, target_account_id) VALUES ($1, $2)", f.requester, f.author)
		}},
		{name: "followed by author", policy: activitypub.QuoteApprovalFollowing, want: activitypub.TypeAccept, setup: func() {
			f.exec("INSERT INTO follows (account_id, target_account_id) VALUES ($1, $2)", f.author, f.requester)
		}},
		{name: "blocked actor", policy: activitypub.QuoteApprovalPublic, want: activitypub.TypeReject, setup: func() {
			f.exec("INSERT INTO blocks (account_id, target_account_id) VALUES ($1, $2)", f.author, f.requester)
		}},
		{name: "blocked domain", policy: activitypub.QuoteApprovalPublic, want: activitypub.TypeReject, setup: func() {
			f.exec("DELETE FROM blocks WHERE account_id = $1", f.author)
			f.exec("INSERT INTO account_domain_blocks (account_id, domain) VALUES ($1, 'remote.example.com')", f.author)
		}},
		{name: "wrong note author", policy: activitypub.QuoteApprovalPublic, want: activitypub.TypeReject, change: func(a *activitypub.Activity) {
			a.Instrument.(map[string]any)["attributedTo"] = "https://remote.example.com/users/eve"
		}},
		{name: "wrong quote target", policy: activitypub.QuoteApprovalPublic, want: activitypub.TypeReject, change: func(a *activitypub.Activity) {
			a.Instrument.(map[string]any)["quote"] = quoteAuthorURI + "/statuses/unrelated"
		}},
		{name: "foreign instrument", policy: activitypub.QuoteApprovalPublic, code: http.StatusBadRequest, change: func(a *activitypub.Activity) {
			a.Instrument = "https://elsewhere.example/status/1"
		}},
		{name: "foreign request id", policy: activitypub.QuoteApprovalPublic, code: http.StatusBadRequest, change: func(a *activitypub.Activity) {
			a.ID = "https://elsewhere.example/request/1"
		}},
		{name: "direct instrument without quoted author", policy: activitypub.QuoteApprovalPublic, want: activitypub.TypeReject, change: func(a *activitypub.Activity) {
			a.To = []string{activitypub.PublicAudience}
			a.Instrument.(map[string]any)["to"] = []string{"https://remote.example.com/users/eve"}
		}},
		{name: "direct instrument addressed to quoted author", policy: activitypub.QuoteApprovalPublic, want: activitypub.TypeAccept, change: func(a *activitypub.Activity) {
			a.To = []string{activitypub.PublicAudience}
			a.Instrument.(map[string]any)["to"] = []string{quoteAuthorURI}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.exec("DELETE FROM account_domain_blocks WHERE account_id = $1", f.author)
			if tc.setup != nil {
				tc.setup()
			}
			f.outbound.calls = nil
			name := strings.ReplaceAll(tc.name, " ", "-")
			request := testQuoteRequest(name, f.target(name, tc.visibility, tc.policy))
			if tc.change != nil {
				tc.change(request)
			}
			want := tc.code
			if want == 0 {
				want = http.StatusAccepted
			}
			if rec := postQuoteRequest(t, f.mux, "/inbox", f.signer, request); rec.Code != want {
				t.Fatalf("status = %d, want %d: %s", rec.Code, want, rec.Body.String())
			}
			if tc.want == "" {
				if len(f.outbound.calls) != 0 {
					t.Fatal("sent a response for an unavailable target or invalid request")
				}
			} else if len(f.outbound.calls) != 1 || f.outbound.calls[0].activity.Type != tc.want {
				t.Fatalf("deliveries = %+v, want one %s", f.outbound.calls, tc.want)
			}
			if tc.want != activitypub.TypeAccept {
				f.assertCount("SELECT count(*) FROM statuses WHERE uri = $1", 0, extractObjectURI(request.Instrument))
			}
		})
	}
	f.assertCount("SELECT count(*) FROM statuses WHERE uri = $1 AND visibility = 3", 1,
		quoteActorURI+"/statuses/direct-instrument-addressed-to-quoted-author")
}

func TestQuoteRequestInbox_FetchAndQueueRetry(t *testing.T) {
	f := newQuoteFixture(t)
	request := testQuoteRequest("referenced", f.target("for-reference", httpVisibilityPublic, activitypub.QuoteApprovalPublic))
	note := request.Instrument.(map[string]any)
	instrumentURI := extractObjectURI(note)
	request.Instrument = instrumentURI
	var fetches, enqueues int
	var responseID string
	f.service.fetchInstrument = func(_ context.Context, author db.Account, uri string) (map[string]any, error) {
		fetches++
		if author.ID != f.author || uri != instrumentURI {
			t.Fatalf("fetching %s on behalf of account %d", uri, author.ID)
		}
		if fetches == 1 {
			return nil, &activitypub.DocumentStatusError{StatusCode: http.StatusBadGateway}
		}
		return note, nil
	}
	f.service.delivery = moveTestEnqueuer(func(_ db.Account, _ string, response *activitypub.Activity) error {
		enqueues++
		if enqueues == 1 {
			responseID = response.ID
			return errors.New("queue unavailable")
		}
		if response.ID != responseID || response.Type != activitypub.TypeAccept {
			t.Fatalf("retry changed response: %+v", response)
		}
		return nil
	})
	for i, want := range []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusAccepted, http.StatusAccepted} {
		inbox := []string{"/inbox", "/users/alice/inbox"}[i%2]
		if rec := postQuoteRequest(t, f.mux, inbox, f.signer, request); rec.Code != want {
			t.Fatalf("attempt %d: %d, want %d: %s", i+1, rec.Code, want, rec.Body.String())
		}
	}
	if fetches != 2 || enqueues != 2 {
		t.Fatalf("fetches = %d, enqueues = %d", fetches, enqueues)
	}
	f.assertCount("SELECT count(*) FROM quotes WHERE state = 1", 1)
	f.assertCount("SELECT count(*) FROM inbound_quote_requests WHERE response_queued", 1)

	target, err := f.queries.GetStatusByURI(f.ctx, pgtype.Text{String: request.ActivityObject.(string), Valid: true})
	if err != nil {
		t.Fatal(err)
	}
	statusReq := httptest.NewRequest(http.MethodGet, "/users/alice/statuses/"+strconv.FormatInt(target.ID, 10), nil)
	statusReq.Header.Set("Accept", activitypub.ActivityPubContentType)
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, statusReq)
	var published activitypub.Object
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &published) != nil || published.InteractionPolicy == nil ||
		len(published.InteractionPolicy.CanQuote.AutomaticApproval) != 1 ||
		published.InteractionPolicy.CanQuote.AutomaticApproval[0] != activitypub.PublicAudience {
		t.Fatalf("advertised policy: %d %s", rec.Code, rec.Body.String())
	}
}
