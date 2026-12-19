package federation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	apihandler "github.com/deicod/gotodon/internal/api/activitypub"
	"github.com/deicod/gotodon/internal/db"
	"github.com/deicod/gotodon/pkg/activitypub"
	"github.com/deicod/gotodon/pkg/safehttp"
)

type moveDB interface {
	db.DBTX
	Begin(context.Context) (pgx.Tx, error)
}

var errMoveDomainSuspended = &apihandler.InboxError{
	Status: http.StatusForbidden, Message: "Move domain is suspended",
}

// MoveService records an authenticated remote account migration and queues work
// for the local followers that exist when it is recorded.
type MoveService struct {
	db          moveDB
	queries     *db.Queries
	localDomain string
	resolver    *RemoteActorResolver
	fetch       func(context.Context, string) (map[string]any, error)
}

func NewMoveService(database moveDB, localDomain string) *MoveService {
	queries := db.New(database)
	client := safehttp.NewClient(safehttp.Options{})
	checkRedirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Consent must come from the HTTPS origin of the actor URI.
		if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
			return safehttp.ErrUnsafeURL
		}
		return checkRedirect(req, via)
	}
	return &MoveService{
		db:          database,
		queries:     queries,
		localDomain: localDomain,
		resolver:    NewRemoteActorResolver(queries, localDomain),
		fetch: func(ctx context.Context, uri string) (map[string]any, error) {
			var actor map[string]any
			err := activitypub.FetchDocument(ctx, client, uri, &actor)
			return actor, err
		},
	}
}

// HandleMove runs after the inbox has verified the activity actor's signature.
func (s *MoveService) HandleMove(ctx context.Context, activity *activitypub.Activity) error {
	if activity == nil || activity.Type != activitypub.TypeMove {
		return moveError(http.StatusBadRequest, "Invalid Move activity")
	}
	sourceURI := extractActorURI(activity.Actor)
	targetURI := extractObjectURI(activity.Target)
	sourceHost, targetHost := moveURIHost(sourceURI), moveURIHost(targetURI)
	if sourceHost == "" || targetHost == "" || sourceURI == targetURI ||
		sourceURI != extractObjectURI(activity.ActivityObject) ||
		!strings.EqualFold(sourceHost, moveURIHost(activity.ID)) {
		return moveError(http.StatusBadRequest, "Invalid Move actor, object, target or id")
	}
	if strings.EqualFold(sourceHost, s.localDomain) {
		return moveError(http.StatusForbidden, "Move source must be remote")
	}

	source, err := s.queries.GetAccountByURI(ctx, sourceURI)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if source.ID != 0 {
		if !source.Domain.Valid || source.SuspendedAt.Valid || source.Memorial || source.Protocol != 1 {
			return moveError(http.StatusForbidden, "Move source is unavailable")
		}
		if recorded, err := recordedMove(ctx, s.queries, source.ID, targetURI); recorded || err != nil {
			return err
		}
	}

	targetLocal := strings.EqualFold(targetHost, s.localDomain)
	if err := checkMoveDomains(ctx, s.queries, sourceHost, targetHost); err != nil {
		return err
	}

	// Fetch the target's current actor document, even when the actor is
	// cached. The Move payload and cached aliases cannot grant consent.
	var targetActor actorPayload
	if !targetLocal {
		var document map[string]any
		targetActor, document, err = s.fetchMoveActor(ctx, targetURI)
		if err != nil {
			return err
		}
		if !moveAliasContains(document["alsoKnownAs"], sourceURI) {
			return moveError(http.StatusForbidden, "Move target has not authorized the source")
		}
		if document["movedTo"] != nil && document["movedTo"] != "" {
			return moveError(http.StatusConflict, "Move target has already moved")
		}
	}

	target, err := s.moveAccount(ctx, targetURI, targetLocal, targetActor)
	if err != nil {
		return err
	}
	if source.ID == 0 {
		actor, _, err := s.fetchMoveActor(ctx, sourceURI)
		if err != nil {
			return err
		}
		source, err = s.moveAccount(ctx, sourceURI, false, actor)
		if err != nil {
			return err
		}
	}

	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		q := db.New(tx)
		accounts, err := q.LockMoveAccounts(ctx, []int64{source.ID, target.ID})
		if err != nil {
			return err
		}
		if len(accounts) != 2 {
			return moveError(http.StatusConflict, "Move accounts are unavailable")
		}
		currentSource, currentTarget := accounts[0], accounts[1]
		if currentSource.ID != source.ID {
			currentSource, currentTarget = currentTarget, currentSource
		}
		currentTargetLocal := !currentTarget.Domain.Valid
		if currentSource.Uri != sourceURI || currentTarget.Uri != targetURI ||
			!currentSource.Domain.Valid || currentTargetLocal != targetLocal ||
			currentSource.SuspendedAt.Valid || currentTarget.SuspendedAt.Valid ||
			currentSource.Memorial || currentTarget.Memorial ||
			currentSource.Protocol != 1 || currentTarget.Protocol != 1 {
			return moveError(http.StatusForbidden, "Move accounts are unavailable")
		}
		if recorded, err := recordedMove(ctx, q, currentSource.ID, targetURI); recorded || err != nil {
			return err
		}
		targetID := pgtype.Int8{Int64: currentTarget.ID, Valid: true}
		if currentTarget.MovedToAccountID.Valid ||
			(currentSource.MovedToAccountID.Valid && currentSource.MovedToAccountID != targetID) {
			return moveError(http.StatusConflict, "Conflicting account move")
		}
		if targetLocal {
			if !slices.Contains(currentTarget.AlsoKnownAs, sourceURI) {
				_, err := q.GetAccountAliasByURI(ctx, db.GetAccountAliasByURIParams{AccountID: currentTarget.ID, Uri: sourceURI})
				if errors.Is(err, pgx.ErrNoRows) {
					return moveError(http.StatusForbidden, "Move target has not authorized the source")
				}
				if err != nil {
					return err
				}
			}
		} else if targetActor.Inbox != currentTarget.InboxUrl {
			// Use the personal inbox from the same document that granted consent.
			if _, err := q.UpdateAccount(ctx, db.UpdateAccountParams{
				ID: currentTarget.ID, InboxUrl: pgtype.Text{String: targetActor.Inbox, Valid: true},
			}); err != nil {
				return err
			}
		}
		if err := checkMoveDomains(ctx, q, sourceHost, targetHost); err != nil {
			return err
		}
		if err := q.SetAccountMovedTo(ctx, db.SetAccountMovedToParams{ID: currentSource.ID, MovedToAccountID: targetID}); err != nil {
			return err
		}
		count, err := q.CountFollowers(ctx, currentSource.ID)
		if err != nil {
			return err
		}
		acct := currentTarget.Username
		if currentTarget.Domain.Valid {
			acct += "@" + currentTarget.Domain.String
		}
		if len([]rune(acct)) > 255 {
			return moveError(http.StatusBadRequest, "Move target address is too long")
		}
		migration, err := q.CreateAccountMigration(ctx, db.CreateAccountMigrationParams{
			AccountID: currentSource.ID, TargetAccountID: targetID, Acct: acct, FollowersCount: count,
		})
		if err != nil {
			return err
		}
		return q.EnqueueAccountMoveFollowers(ctx, db.EnqueueAccountMoveFollowersParams{
			MigrationID: migration.ID, SourceID: currentSource.ID, TargetID: currentTarget.ID,
		})
	})
}

// recordedMove makes repeated deliveries harmless, including deliveries to
// different inbox paths or with a different activity ID.
func recordedMove(ctx context.Context, q *db.Queries, sourceID int64, targetURI string) (bool, error) {
	migration, err := q.GetLatestAccountMigration(ctx, sourceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if migration.TargetAccountID.Valid {
		target, err := q.GetAccountByIDAllowSuspended(ctx, migration.TargetAccountID.Int64)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return false, err
		}
		if target.Uri == targetURI {
			return true, nil
		}
	}
	return false, moveError(http.StatusConflict, "Conflicting account move")
}

func (s *MoveService) moveAccount(ctx context.Context, uri string, local bool, actor actorPayload) (db.Account, error) {
	account, err := s.queries.GetAccountByURI(ctx, uri)
	if !errors.Is(err, pgx.ErrNoRows) {
		return account, err
	}
	if local {
		return db.Account{}, moveError(http.StatusNotFound, "Move target not found")
	}
	username := actor.PreferredUsername
	if username == "" {
		username = actorUsername(nil, uri)
	}
	domain := moveURIHost(uri)
	if username == "" || len([]rune(username+"@"+domain)) > 255 || len([]rune(uri)) > 255 {
		return db.Account{}, moveError(http.StatusBadRequest, "Invalid Move actor address")
	}
	account, err = s.resolver.upsertAccount(ctx, false, db.Account{}, actor, username, domain, uri, "")
	if errors.Is(err, errRemoteActorURIConflict) {
		return db.Account{}, moveError(http.StatusConflict, "Move actor identity conflicts with an existing account")
	}
	return account, err
}

func (s *MoveService) fetchMoveActor(ctx context.Context, uri string) (actorPayload, map[string]any, error) {
	if !strings.HasPrefix(uri, "https://") {
		return actorPayload{}, nil, moveError(http.StatusBadRequest, "Move actor must use HTTPS")
	}
	document, err := s.fetch(ctx, uri)
	if err != nil {
		if safehttp.IsRefused(err) {
			return actorPayload{}, nil, moveError(http.StatusBadRequest, "Move actor URL was refused")
		}
		return actorPayload{}, nil, fmt.Errorf("fetch Move actor: %w", err)
	}
	actor := actorPayloadFromMap(document)
	if actor.ID != uri || !isActorType(actor.Type) || actor.PublicKey == "" ||
		moveURIHost(actor.Inbox) == "" || len([]rune(actor.Inbox)) > 2048 ||
		document["suspended"] == true || document["memorial"] == true {
		return actorPayload{}, nil, moveError(http.StatusForbidden, "Move actor is unavailable")
	}
	return actor, document, nil
}

func moveAliasContains(aliases any, uri string) bool {
	if values, ok := aliases.([]any); ok {
		return slices.ContainsFunc(values, func(alias any) bool { return extractObjectURI(alias) == uri })
	}
	return extractObjectURI(aliases) == uri
}

func moveURIHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return u.Host
}

func checkMoveDomains(ctx context.Context, q *db.Queries, hosts ...string) error {
	var domains []string
	for _, host := range hosts {
		domains = append(domains, domainBlockVariants(host)...)
	}
	blocked, err := q.DomainSuspendsAccountMoves(ctx, domains)
	if err != nil {
		return err
	}
	if blocked {
		return errMoveDomainSuspended
	}
	return nil
}

func moveError(status int, message string) error {
	return &apihandler.InboxError{Status: status, Message: message}
}
