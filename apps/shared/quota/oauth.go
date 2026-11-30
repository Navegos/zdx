package quota

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/tallesborges/zdx/apps/shared/oauth"
)

// loadCache reads oauth.json once, read-only. A missing file (or a dangling
// link) is an empty store. Any other failure, such as a permission error on
// the file or its directory, is ErrDiscovery: Rust's `Path::exists` read it
// as no accounts, which hid an unreadable store behind "not logged in".
// The structure is oauth.Parse's; serde's whole-file checks (every string,
// number, and nesting level, unknown fields included, since serde flatten
// buffers the file) are added here, so a store Rust cannot read is never
// reported healthy.
func (f *fetcher) loadCache() (*oauth.Cache, error) {
	path := filepath.Join(f.home, oauth.CacheFile)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &oauth.Cache{Entries: map[string]*oauth.Credentials{}}, nil
	}
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, discoveryError("failed to read OAuth cache from %s: %v", path, err)
	}
	cache, err := oauth.Parse(data)
	if err == nil {
		if err = checkValue(data, 0); err != nil {
			err = errors.New(strings.TrimPrefix(err.Error(), errWire.Error()+": "))
		}
	}
	if err != nil {
		return nil, discoveryError("failed to parse OAuth cache from %s: %v", path, err)
	}
	return cache, nil
}

func credentialsOf(cache *oauth.Cache, a Account) *oauth.Credentials {
	return cache.Get(cacheKey(a.Provider, a.Account))
}

func cacheKey(provider string, account *string) string {
	if account == nil {
		return provider
	}
	return oauth.Key(provider, *account)
}

// storedAccounts is Rust's `stored_accounts`: per provider, the default account
// first, then named accounts sorted bytewise; a provider with none gets its
// default account.
func storedAccounts(cache *oauth.Cache) []Account {
	var out []Account
	for _, provider := range providers {
		names := cache.Accounts(provider)
		if len(names) == 0 {
			out = append(out, Account{Provider: provider})
		}
		for _, name := range names {
			if name == "" {
				out = append(out, Account{Provider: provider})
				continue
			}
			out = append(out, Account{Provider: provider, Account: &name})
		}
	}
	return out
}
