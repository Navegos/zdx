package quota

import (
	"context"
	"time"

	"github.com/tallesborges/zdx/apps/shared/oauth"
)

// Token refresh endpoints (production). Endpoints override them for tests.
const (
	ClaudeTokenURL      = oauth.ClaudeTokenURL
	CodexTokenURL       = oauth.CodexTokenURL
	AntigravityTokenURL = oauth.AntigravityTokenURL
	GrokTokenURL        = oauth.GrokTokenURL
)

func (e Endpoints) withTokenDefaults() Endpoints {
	set := func(v *string, def string) {
		if *v == "" {
			*v = def
		}
	}
	set(&e.ClaudeToken, ClaudeTokenURL)
	set(&e.CodexToken, CodexTokenURL)
	set(&e.AntigravityToken, AntigravityTokenURL)
	set(&e.GrokToken, GrokTokenURL)
	return e
}

// refreshWindow is how close to expiry a token is renewed before a quota
// read.
const refreshWindow = 5 * time.Minute

// refreshed are the providers whose quota call uses the access token, so
// an expiring one is renewed first. Muse Code re-mints its key on every
// quota call, and Copilot's quota call uses the GitHub token, which has no
// expiry.
var refreshed = map[string]bool{
	ProviderClaude: true, ProviderCodex: true, ProviderAntigravity: true, ProviderGrok: true,
}

// ensureFresh renews the access tokens that expire within refreshWindow,
// through oauth.Client.Refresh (oauth.lock, re-read, atomic write). A
// failed renewal leaves the stored token, so the account reports
// KindExpired.
func (f *fetcher) ensureFresh(ctx context.Context, cache *oauth.Cache, accounts []Account) {
	client := oauth.Client{
		Store: oauth.Store{Home: f.home}, HTTP: f.http, Now: f.now, Version: f.version,
		Endpoints: oauth.Endpoints{
			ClaudeToken: f.urls.ClaudeToken, CodexToken: f.urls.CodexToken,
			AntigravityToken: f.urls.AntigravityToken, GrokToken: f.urls.GrokToken,
		},
	}
	for _, a := range accounts {
		c := credentialsOf(cache, a)
		if !refreshed[a.Provider] || c == nil || !c.Expired(f.now(), refreshWindow) {
			continue
		}
		key := cacheKey(a.Provider, a.Account)
		if fresh, err := client.Refresh(ctx, key, refreshWindow); err == nil {
			cache.Entries[key] = fresh
		}
	}
}
