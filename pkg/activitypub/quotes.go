package activitypub

import "fmt"

// Mastodon stores automatic quote approval in the upper 16 bits of the policy.
const (
	QuoteApprovalPublic    int32 = 1 << 17
	QuoteApprovalFollowers int32 = 1 << 18
	QuoteApprovalFollowing int32 = 1 << 19
)

func QuoteRequestContext() []any {
	return append(DefaultContext(), map[string]string{
		TypeQuoteRequest: "https://w3id.org/fep/044f#QuoteRequest",
	})
}

type InteractionPolicy struct {
	CanQuote QuotePolicy `json:"canQuote"`
}

type QuotePolicy struct {
	AutomaticApproval []string `json:"automaticApproval"`
}

func QuotePolicyContext() []any {
	return append(MastodonContextFull(), map[string]any{
		"gts":               "https://gotosocial.org/ns#",
		"interactionPolicy": map[string]string{"@id": "gts:interactionPolicy", "@type": "@id"},
		"canQuote":          map[string]string{"@id": "gts:canQuote", "@type": "@id"},
		"automaticApproval": map[string]string{"@id": "gts:automaticApproval", "@type": "@id"},
	})
}

// StatusQuotePolicy expresses the automatic policy a federated reader can use
// to decide whether to send a QuoteRequest. Restricted posts allow no requests.
func StatusQuotePolicy(policy int32, actor string, distributable bool) *InteractionPolicy {
	var audience []string
	if distributable {
		if policy&QuoteApprovalPublic != 0 {
			audience = append(audience, PublicAudience)
		}
		if policy&QuoteApprovalFollowers != 0 {
			audience = append(audience, actor+"/followers")
		}
		if policy&QuoteApprovalFollowing != 0 {
			audience = append(audience, actor+"/following")
		}
	}
	if len(audience) == 0 {
		audience = []string{actor}
	}
	return &InteractionPolicy{CanQuote: QuotePolicy{AutomaticApproval: audience}}
}

// QuoteAuthorizationURI identifies the local stamp for an accepted quote.
func QuoteAuthorizationURI(domain, username string, quoteID int64) string {
	return fmt.Sprintf("https://%s/users/%s/quote_authorizations/%d", domain, username, quoteID)
}
