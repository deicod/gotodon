package federation

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	apihandler "github.com/deicod/gotodon/internal/api/activitypub"
	"github.com/deicod/gotodon/internal/db"
	"github.com/deicod/gotodon/pkg/activitypub"
)

type featuredStatusStore interface {
	GetAccountByURI(ctx context.Context, uri string) (db.Account, error)
	GetStatusByURI(ctx context.Context, uri pgtype.Text) (db.Status, error)
	ExistsTombstone(ctx context.Context, uri string) (bool, error)
	AddRemoteStatusPin(ctx context.Context, arg db.AddRemoteStatusPinParams) error
	RemoveRemoteStatusPin(ctx context.Context, arg db.RemoveRemoteStatusPinParams) error
}

// FeaturedService handles signed changes to remote actors' featured statuses.
type FeaturedService struct {
	store         featuredStatusStore
	localDomain   string
	actorResolver *RemoteActorResolver
	statusFetcher *RemoteStatusFetcher
}

func NewFeaturedService(store featuredStatusStore, localDomain string, actors *RemoteActorResolver, statuses *RemoteStatusFetcher) *FeaturedService {
	return &FeaturedService{store: store, localDomain: localDomain, actorResolver: actors, statusFetcher: statuses}
}

func (s *FeaturedService) HandleChange(ctx context.Context, activity *activitypub.Activity) error {
	if activity == nil || (activity.Type != activitypub.TypeAdd && activity.Type != activitypub.TypeRemove) {
		return &apihandler.InboxError{Status: http.StatusBadRequest, Message: "Invalid featured activity"}
	}
	actorURI := extractActorURI(activity.Actor)
	actorHost := httpURIHost(actorURI)
	if actorHost == "" {
		return &apihandler.InboxError{Status: http.StatusBadRequest, Message: "Invalid featured actor"}
	}
	if s.localDomain == "" {
		return &apihandler.InboxError{Status: http.StatusInternalServerError, Message: "Local domain not configured"}
	}
	if strings.EqualFold(actorHost, s.localDomain) {
		return nil
	}

	targetURI := extractObjectURI(activity.Target)
	objectURI := extractObjectURI(activity.ActivityObject)
	objectHost := httpURIHost(objectURI)
	if httpURIHost(targetURI) == "" || objectHost == "" || strings.EqualFold(extractObjectType(activity.ActivityObject), "Hashtag") {
		return nil
	}

	account, err := s.store.GetAccountByURI(ctx, actorURI)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if account.ID == 0 && activity.Type == activitypub.TypeRemove {
		return nil
	}
	if account.ID != 0 && (!account.Domain.Valid || account.SuspendedAt.Valid) {
		return nil
	}
	if (!account.FeaturedCollectionUrl.Valid || account.FeaturedCollectionUrl.String == "") && s.actorResolver != nil {
		// Accounts first seen through a Follow or a Create may have only a key
		// and basic profile fields. The advertised collection is required to
		// decide whether the activity can change a pin.
		account, err = s.actorResolver.refreshFromActor(ctx, account, actorURI, "", "", "")
		if err != nil {
			return err
		}
	}
	if account.Uri != actorURI || !account.Domain.Valid || account.SuspendedAt.Valid ||
		!account.FeaturedCollectionUrl.Valid || account.FeaturedCollectionUrl.String != targetURI {
		return nil
	}

	status, err := s.store.GetStatusByURI(ctx, pgtype.Text{String: objectURI, Valid: true})
	if errors.Is(err, pgx.ErrNoRows) {
		if activity.Type == activitypub.TypeRemove || !strings.EqualFold(actorHost, objectHost) || s.statusFetcher == nil {
			return nil
		}
		deleted, lookupErr := s.store.ExistsTombstone(ctx, objectURI)
		if lookupErr != nil || deleted {
			return lookupErr
		}
		status, err = s.statusFetcher.fetchFeaturedStatus(ctx, actorURI, objectURI, activity.ActivityObject)
	}
	if err != nil {
		return err
	}
	if status.ID == 0 || status.AccountID != account.ID || status.Local.Bool {
		return nil
	}
	if activity.Type == activitypub.TypeRemove {
		return s.store.RemoveRemoteStatusPin(ctx, db.RemoveRemoteStatusPinParams{
			AccountID: account.ID, StatusID: status.ID, CollectionUri: targetURI,
		})
	}
	return s.store.AddRemoteStatusPin(ctx, db.AddRemoteStatusPinParams{
		AccountID: account.ID, StatusID: status.ID, CollectionUri: targetURI,
	})
}
