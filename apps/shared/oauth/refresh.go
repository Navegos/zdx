package oauth

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrNotLoggedIn means no credentials are stored for the account.
var ErrNotLoggedIn = errors.New("not logged in")

// refreshers renew an access token from the stored refresh field.
var refreshers = map[string]func(c *Client, ctx context.Context, refresh string) (*Credentials, error){
	Claude:      (*Client).refreshClaude,
	Codex:       (*Client).refreshCodex,
	Antigravity: (*Client).refreshAntigravity,
	Grok:        (*Client).refreshGrok,
	Copilot:     (*Client).ExchangeCopilot,
}

// Refreshable reports whether provider renews its access token by time
// (Muse Code does not: its key is re-minted only when rejected).
func Refreshable(provider string) bool {
	_, found := refreshers[provider]
	return found
}

// Refresh returns the credentials stored under key, renewed when they
// expire within window. It holds oauth.lock and re-reads the store first,
// so a renewal another process already made is reused instead of replaying
// a refresh token the provider has since rotated away. A renewal keeps the
// stored account id when the provider names none.
func (c *Client) Refresh(ctx context.Context, key string, window time.Duration) (*Credentials, error) {
	provider, _ := SplitKey(key)
	return c.replace(ctx, key, func(current *Credentials) (*Credentials, error) {
		refresh, found := refreshers[provider]
		if !found || !current.Expired(c.now(), window) {
			return nil, nil
		}
		return refresh(c, ctx, current.Refresh)
	})
}

// Remint replaces a Muse Code key Meta rejected. It compares and swaps
// under oauth.lock: a stored key other than rejected means another process
// already re-minted, and that key is returned without calling the
// rate-limited mint endpoint again.
func (c *Client) Remint(ctx context.Context, key, rejected string) (*Credentials, error) {
	if provider, _ := SplitKey(key); provider != MuseCode {
		return nil, fmt.Errorf("%s has no key to re-mint", provider)
	}
	return c.replace(ctx, key, func(current *Credentials) (*Credentials, error) {
		if current.Access != rejected {
			return nil, nil
		}
		return c.remintMuse(ctx, current.Refresh)
	})
}

// replace runs renew on the stored entry under the lock and saves what it
// returns; nil keeps the entry.
func (c *Client) replace(ctx context.Context, key string, renew func(*Credentials) (*Credentials, error)) (*Credentials, error) {
	unlock, err := c.Store.Lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	cache, err := c.Store.Load()
	if err != nil {
		return nil, err
	}
	current := cache.Get(key)
	if current == nil {
		return nil, fmt.Errorf("%w: no OAuth credentials stored for %s", ErrNotLoggedIn, quoteKey(key))
	}
	fresh, err := renew(current)
	if err != nil {
		return nil, err
	}
	if fresh == nil {
		return current, nil
	}
	if fresh.AccountID == nil {
		fresh.AccountID = current.AccountID
	}
	cache.Entries[key] = fresh
	if err := c.Store.Save(cache); err != nil {
		return nil, err
	}
	return fresh, nil
}
