// Package oauth is the one implementation of zdx's provider logins and
// token refreshes: the OAuth store `$ZDX_HOME/oauth.json` and its
// cross-process lock `oauth.lock`, the authorization-code logins (Claude
// CLI, OpenAI Codex, Google Antigravity, Grok Build), the device logins
// (Muse Code, GitHub Copilot), the refresh of an expired access token, the
// Copilot token exchange, and the Muse Code key re-mint.
//
// Users: `zdx-go auth` (`zdx login`/`zdx logout`, and the helper Rust runs
// when a stored token has expired or Meta rejected a key) and package
// quota, which refreshes tokens before it reads quotas. Rust only reads
// oauth.json; every write goes through Store, under the lock.
//
// Never log or print a token, a credential field, or a provider response
// body. Errors name the provider, the step, and the HTTP status.
package oauth

import (
	"errors"
	"math"
	"path/filepath"
	"strings"
	"time"
)

// Provider keys in oauth.json.
const (
	Claude      = "claude-cli"
	Codex       = "openai-codex"
	Antigravity = "google-antigravity"
	Grok        = "grok-build"
	MuseCode    = "muse-code"
	Copilot     = "github-copilot"
)

// NoExpiry is the expiry of a credential with no published lifetime (a
// minted Muse Code key): it never expires by time, only when the provider
// rejects it (Remint).
const NoExpiry uint64 = math.MaxUint64

// expiryMargin is taken off every provider-reported lifetime, so a token is
// replaced before the provider rejects it.
const expiryMargin = 5 * time.Minute

// Credentials is one oauth.json entry.
//
// Muse Code stores the Meta identity token in Refresh and the minted Model
// API key in Access. GitHub Copilot stores the GitHub OAuth token (no
// expiry) in Refresh and the short-lived Copilot token in Access.
type Credentials struct {
	Type      string  `json:"type"`
	Refresh   string  `json:"refresh"`
	Access    string  `json:"access"`
	Expires   uint64  `json:"expires"`
	AccountID *string `json:"account_id,omitempty"`
}

// Expired is Rust's `OAuthCredentials::is_expired`, widened by window: the
// time in Unix milliseconds (all expired before the epoch) plus window is
// at or past the stored expiry.
func (c *Credentials) Expired(now time.Time, window time.Duration) bool {
	if now.Before(time.Unix(0, 0)) {
		return true
	}
	ms := uint64(now.UnixMilli()) + uint64(window.Milliseconds())
	return ms >= c.Expires
}

// expiresAt is now plus a lifetime in seconds, less expiryMargin (never
// before now).
func expiresAt(now time.Time, seconds uint64) uint64 {
	ms := uint64(now.UnixMilli())
	life := seconds * 1000
	margin := uint64(expiryMargin.Milliseconds())
	if life < margin {
		return ms
	}
	return ms + life - margin
}

// AccountSeparator separates a provider key and an account name in a cache
// key.
const AccountSeparator = "@"

// Key is the cache key of an account: the bare provider key for the
// default account (""), else `provider@account`.
func Key(provider, account string) string {
	if account == "" {
		return provider
	}
	return provider + AccountSeparator + account
}

// SplitKey is Key reversed: the first `@` separates a non-empty account
// name; "" is the default account.
func SplitKey(key string) (provider, account string) {
	p, a, ok := strings.Cut(key, AccountSeparator)
	if !ok || a == "" {
		return key, ""
	}
	return p, a
}

// NormalizeAccount trims an account name. Empty is the default account.
// Names cannot contain the characters the model grammar reserves.
func NormalizeAccount(name string) (string, error) {
	name = strings.TrimSpace(name)
	if strings.ContainsAny(name, "@:/") {
		return "", errors.New("Account name '" + name + "' cannot contain '@', ':' or '/'")
	}
	return name, nil
}

// MaskToken shows a token as its first 12 bytes, or `***` when it is 16
// bytes or shorter.
func MaskToken(token string) string {
	if len(token) <= 16 {
		return "***"
	}
	return token[:12] + "..."
}

// ResolveHome is the ZDX home as Rust resolves it: $ZDX_HOME when set (even
// to ""), else $HOME/.zdx, else $USERPROFILE/.zdx.
func ResolveHome(lookupEnv func(string) (string, bool)) (string, error) {
	if home, ok := lookupEnv("ZDX_HOME"); ok {
		return home, nil
	}
	for _, name := range []string{"HOME", "USERPROFILE"} {
		if home, ok := lookupEnv(name); ok {
			return filepath.Join(home, ".zdx"), nil
		}
	}
	return "", errors.New("could not determine home directory (ZDX_HOME and HOME are unset)")
}
