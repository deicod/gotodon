package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	apihandler "github.com/deicod/gotodon/internal/api/activitypub"
	"github.com/deicod/gotodon/internal/db"
	"github.com/deicod/gotodon/pkg/activitypub"
	"github.com/deicod/gotodon/pkg/safehttp"
)

const acceptedQuoteState = 1
const maxStoredActivityURI = 255

var errInvalidQuoteRequest = &apihandler.InboxError{
	Status: http.StatusBadRequest, Message: "Invalid quote request",
}

// QuoteRequestService decides signed inbound quote requests and queues the
// quoted author's response to the requesting actor's own inbox.
type QuoteRequestService struct {
	pool            *pgxpool.Pool
	queries         *db.Queries
	resolver        *RemoteActorResolver
	delivery        DeliveryEnqueuer
	localDomain     string
	fetchInstrument func(context.Context, db.Account, string) (map[string]any, error)
}

func NewQuoteRequestService(pool *pgxpool.Pool, localDomain string, resolver *RemoteActorResolver, delivery DeliveryEnqueuer) *QuoteRequestService {
	return &QuoteRequestService{
		pool: pool, queries: db.New(pool), resolver: resolver,
		delivery: delivery, localDomain: localDomain, fetchInstrument: fetchQuoteInstrument,
	}
}

type quoteRequest struct {
	id, actor, target, instrument string
}

// HandleQuoteRequest runs after inbox signature verification.
func (s *QuoteRequestService) HandleQuoteRequest(ctx context.Context, activity *activitypub.Activity) error {
	if activity == nil {
		return errInvalidQuoteRequest
	}
	request := quoteRequest{
		id: activity.ID, actor: extractActorURI(activity.Actor),
		target: extractObjectURI(activity.ActivityObject), instrument: extractObjectURI(activity.Instrument),
	}
	if !validQuoteURI(request.actor) || !validQuoteURI(request.target) ||
		!validQuoteURI(request.id) || !validQuoteURI(request.instrument) ||
		!activitypub.SameHost(request.id, request.actor) ||
		!activitypub.SameHost(request.instrument, request.actor) ||
		isLocalURI(request.actor, s.localDomain) {
		return errInvalidQuoteRequest
	}

	// Only the target's local author can respond. Keep unknown, nonpublic,
	// deleted and boosted targets indistinguishable to the requester.
	if !isLocalURI(request.target, s.localDomain) {
		return nil
	}
	target, err := s.queries.GetStatusByURI(ctx, pgtype.Text{String: request.target, Valid: true})
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && !quotableTarget(target)) {
		return nil
	}
	if err != nil {
		return err
	}
	author, err := s.queries.GetAccountByID(ctx, target.AccountID)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && author.Domain.Valid) {
		return nil
	}
	if err != nil {
		return err
	}
	author, _, err = ensureLocalActor(s.localDomain, author)
	if err != nil {
		return err
	}
	requester, err := s.queries.GetAccountByURI(ctx, request.actor)
	if errors.Is(err, pgx.ErrNoRows) {
		requester, err = s.resolver.ResolveAccount(ctx, request.actor)
	}
	if err != nil {
		return err
	}
	if requester.Uri != request.actor || !requester.Domain.Valid || requester.SuspendedAt.Valid {
		return nil
	}
	if !validQuoteInbox(requester.InboxUrl) {
		requester, err = s.resolver.refreshFromActor(ctx, requester, request.actor, "", "", "")
		if err != nil {
			return err
		}
		if !validQuoteInbox(requester.InboxUrl) {
			return errInvalidQuoteRequest
		}
	}

	decision, err := s.queries.GetInboundQuoteRequest(ctx, request.id)
	if errors.Is(err, pgx.ErrNoRows) {
		decision, err = s.decide(ctx, request, activity.Instrument, target, author, requester)
	}
	if err != nil || decision.ID == 0 {
		return err
	}
	if decision.RequesterID != requester.ID || decision.TargetStatusID != target.ID || decision.InstrumentUri != request.instrument {
		return errInvalidQuoteRequest
	}
	if decision.ResponseQueued {
		return nil
	}
	return s.queueResponse(ctx, decision.ID, request, author, requester)
}

func (s *QuoteRequestService) decide(ctx context.Context, request quoteRequest, embedded any, target db.Status, author, requester db.Account) (db.InboundQuoteRequest, error) {
	var instrument db.Status
	allowed, err := quoteAllowed(ctx, s.queries, target, requester)
	if err != nil {
		return db.InboundQuoteRequest{}, err
	}
	if allowed {
		instrument, err = s.resolveInstrument(ctx, request, embedded, author, requester)
		if err != nil {
			return db.InboundQuoteRequest{}, err
		}
	}

	var decision db.InboundQuoteRequest
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		current, err := q.LockStatusForQuoteDecision(ctx, target.ID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !quotableTarget(current)) {
			return nil
		}
		if err != nil {
			return err
		}
		decision, err = q.CreateInboundQuoteRequest(ctx, db.CreateInboundQuoteRequestParams{
			ActivityUri: request.id, RequesterID: requester.ID, TargetStatusID: target.ID, InstrumentUri: request.instrument,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			decision, err = q.GetInboundQuoteRequest(ctx, request.id)
			return err
		}
		if err != nil || instrument.ID == 0 {
			return err
		}
		// Check the policy again after fetching the instrument. A policy edit
		// can finish while that fetch is in progress.
		allowed, err := quoteAllowed(ctx, q, current, requester)
		if err != nil || !allowed {
			return err
		}
		// Hold the instrument through the quote write so deletion cannot leave
		// an existing approval looking usable when its Note is gone.
		_, err = q.LockStatusForQuoteDecision(ctx, instrument.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		quote, err := q.AcceptInboundQuote(ctx, db.AcceptInboundQuoteParams{
			TargetID:     pgtype.Int8{Int64: current.ID, Valid: true},
			AuthorID:     pgtype.Int8{Int64: current.AccountID, Valid: true},
			RequestUri:   pgtype.Text{String: request.id, Valid: true},
			InstrumentID: instrument.ID,
			RequesterID:  requester.ID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			// A second request for the same pair can use its existing stamp.
			// A quote of another post or a revoked quote cannot be approved here.
			quote, err = q.GetQuoteByStatusID(ctx, instrument.ID)
			if errors.Is(err, pgx.ErrNoRows) || (err == nil && !matchesAcceptedQuote(quote, current, requester)) {
				return nil
			}
		}
		if err != nil {
			return err
		}
		if err := q.CreateMentions(ctx, db.CreateMentionsParams{
			StatusID: instrument.ID, Column2: []int64{author.ID}, Column3: []bool{true},
		}); err != nil {
			return err
		}
		decision, err = q.SetInboundQuoteRequestQuote(ctx, db.SetInboundQuoteRequestQuoteParams{
			ID: decision.ID, QuoteID: pgtype.Int8{Int64: quote.ID, Valid: true},
		})
		return err
	})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.ConstraintName == "index_quotes_on_activity_uri" {
		return db.InboundQuoteRequest{}, errInvalidQuoteRequest
	}
	return decision, err
}

func (s *QuoteRequestService) queueResponse(ctx context.Context, decisionID int64, request quoteRequest, author, requester db.Account) error {
	// Commit the stamp before a worker can send its URL. Keep the decision
	// retryable on enqueue failure and serialize enqueues for the same request.
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		q := s.queries.WithTx(tx)
		decision, err := q.GetInboundQuoteRequestForUpdate(ctx, decisionID)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && decision.ResponseQueued) {
			return nil
		}
		if err != nil {
			return err
		}
		response := &activitypub.Activity{
			Context: activitypub.QuoteRequestContext(),
			ID:      fmt.Sprintf("%s#quote-responses/%d", author.Uri, decision.ID),
			Type:    activitypub.TypeReject,
			Actor:   author.Uri,
			To:      []string{request.actor},
			ActivityObject: activitypub.Activity{
				ID: request.id, Type: activitypub.TypeQuoteRequest, Actor: request.actor,
				ActivityObject: request.target, Instrument: request.instrument,
			},
		}
		if decision.QuoteID.Valid {
			quote, err := q.GetQuote(ctx, decision.QuoteID.Int64)
			if err != nil {
				return err
			}
			if quote.State != acceptedQuoteState {
				return nil
			}
			response.Type = activitypub.TypeAccept
			response.Result = activitypub.QuoteAuthorizationURI(s.localDomain, author.Username, quote.ID)
		}
		if err := s.delivery.Enqueue(author, requester.InboxUrl, response); err != nil {
			return fmt.Errorf("queue quote response: %w", err)
		}
		return q.MarkInboundQuoteResponseQueued(ctx, decision.ID)
	})
}

func quoteAllowed(ctx context.Context, q *db.Queries, target db.Status, requester db.Account) (bool, error) {
	domains := domainBlockVariants(requester.Domain.String)
	blocked, err := q.InboundQuoteBlocked(ctx, db.InboundQuoteBlockedParams{
		AuthorID: target.AccountID, RequesterID: requester.ID,
		Domain: strings.ToLower(requester.Domain.String), Domains: domains,
	})
	if err != nil || blocked.Bool {
		return false, err
	}
	policy := target.QuoteApprovalPolicy
	if policy&activitypub.QuoteApprovalPublic != 0 {
		return true, nil
	}
	if policy&activitypub.QuoteApprovalFollowers != 0 {
		_, err := q.GetFollow(ctx, db.GetFollowParams{AccountID: requester.ID, TargetAccountID: target.AccountID})
		if !errors.Is(err, pgx.ErrNoRows) {
			return err == nil, err
		}
	}
	if policy&activitypub.QuoteApprovalFollowing != 0 {
		_, err := q.GetFollow(ctx, db.GetFollowParams{AccountID: target.AccountID, TargetAccountID: requester.ID})
		if !errors.Is(err, pgx.ErrNoRows) {
			return err == nil, err
		}
	}
	return false, nil
}

func quotableTarget(status db.Status) bool {
	return status.Local.Bool && !status.ReblogOfID.Valid &&
		(status.Visibility == httpVisibilityPublic || status.Visibility == httpVisibilityUnlisted)
}

func matchesAcceptedQuote(quote db.Quote, target db.Status, requester db.Account) bool {
	return quote.State == acceptedQuoteState && !quote.Legacy && !quote.ApprovalUri.Valid &&
		quote.AccountID == requester.ID && quote.QuotedAccountID.Valid && quote.QuotedAccountID.Int64 == target.AccountID &&
		quote.QuotedStatusID.Valid && quote.QuotedStatusID.Int64 == target.ID
}

func validQuoteURI(uri string) bool {
	return utf8.RuneCountInString(uri) <= maxStoredActivityURI && validQuoteInbox(uri)
}

func validQuoteInbox(uri string) bool {
	parsed, err := url.Parse(uri)
	return err == nil && safehttp.CheckURL(parsed) == nil
}

// resolveInstrument verifies the signed inline Note or dereferences its URI
// on the quoted author's behalf. A locally cached Note alone cannot prove
// that it actually quotes this target.
func (s *QuoteRequestService) resolveInstrument(ctx context.Context, request quoteRequest, embedded any, author, requester db.Account) (db.Status, error) {
	payload, _ := embedded.(map[string]any)
	if payload["type"] == nil {
		var err error
		payload, err = s.fetchInstrument(ctx, author, request.instrument)
		if err != nil {
			var statusErr *activitypub.DocumentStatusError
			if safehttp.IsRefused(err) || (errors.As(err, &statusErr) &&
				statusErr.StatusCode < 500 && statusErr.StatusCode != http.StatusRequestTimeout && statusErr.StatusCode != http.StatusTooManyRequests) {
				return db.Status{}, nil
			}
			return db.Status{}, fmt.Errorf("fetch quote instrument: %w", err)
		}
	}
	note, err := parseCreateNote(payload)
	if err != nil || note.ID != request.instrument || note.Type != activitypub.TypeNote ||
		quoteReference(note.AttributedTo) != request.actor || quoteReference(payload["quote"]) != request.target {
		return db.Status{}, nil
	}
	recipients := mergeRecipients(note.To, note.Cc)
	addressedToAuthor := containsRecipient(recipients, author.Uri)
	actor := &activitypub.Actor{Followers: requester.FollowersUrl}
	if visibilityFromRecipients(note.To, note.Cc, request.actor, actor) == httpVisibilityDirect && !addressedToAuthor {
		return db.Status{}, nil
	}
	uri := pgtype.Text{String: request.instrument, Valid: true}
	status, err := s.queries.GetStatusByURI(ctx, uri)
	if errors.Is(err, pgx.ErrNoRows) {
		// Commit the Note and its recipients together. A later Create skips
		// known Notes, so it cannot complete a partially imported audience.
		err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
			creator := NewCreateService(s.queries.WithTx(tx), s.localDomain, nil)
			return creator.handleCreate(ctx, &activitypub.Activity{
				Type: activitypub.TypeCreate, Actor: request.actor, ActivityObject: payload,
			}, createOptions{verifiedQuoteAuthor: &requester})
		})
		var pgErr *pgconn.PgError
		if err != nil && !(errors.As(err, &pgErr) && pgErr.ConstraintName == "index_statuses_on_uri") {
			return db.Status{}, err
		}
		status, err = s.queries.GetStatusByURI(ctx, uri)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return db.Status{}, nil
	}
	if err != nil {
		return db.Status{}, err
	}
	if status.AccountID != requester.ID || status.Local.Bool || status.ReblogOfID.Valid ||
		(status.Visibility == httpVisibilityDirect && !addressedToAuthor) {
		return db.Status{}, nil
	}
	return status, nil
}

func quoteReference(value any) string {
	if values, ok := value.([]any); ok && len(values) == 1 {
		value = values[0]
	}
	return extractObjectURI(value)
}

func fetchQuoteInstrument(ctx context.Context, author db.Account, uri string) (map[string]any, error) {
	client := safehttp.NewClient(safehttp.Options{})
	// A redirect would change the request target and require a new signature.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	signed, err := activitypub.NewSignedClientWithHTTPClient(author.Uri+"#main-key", author.PrivateKey.String, client)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	err = signed.FetchDocument(ctx, uri, &payload)
	return payload, err
}
