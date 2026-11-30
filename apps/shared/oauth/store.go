package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Store file names in the ZDX home.
const (
	CacheFile = "oauth.json"
	LockFile  = "oauth.lock"
)

// Lock timing: how long to wait for a contended lock, and how often to
// retry it.
const (
	LockTimeout = 30 * time.Second
	lockPoll    = 50 * time.Millisecond
)

// ErrLockTimeout means another process held oauth.lock for LockTimeout.
var ErrLockTimeout = errors.New("timed out waiting for the OAuth cache lock")

// Cache is oauth.json: cache key (Key) to credentials.
type Cache struct {
	Entries map[string]*Credentials
}

// Get returns the credentials stored under key, or nil.
func (c *Cache) Get(key string) *Credentials { return c.Entries[key] }

// Accounts lists the account names stored for a provider key, sorted;
// "" (the default account) sorts first.
func (c *Cache) Accounts(provider string) []string {
	var out []string
	for key := range c.Entries {
		if p, account := SplitKey(key); p == provider {
			out = append(out, account)
		}
	}
	sort.Strings(out)
	return out
}

var credentialFields = []string{"type", "refresh", "access", "expires", "account_id"}

// Parse decodes oauth.json as Rust's serde reader does: a JSON object whose
// every value is a complete entry (type, refresh, and access strings, an
// unsigned integer expires, an optional string account_id), or the whole
// file fails. A repeated top-level key keeps the last value; a repeated
// field inside an entry is an error; unknown fields are skipped. Errors
// name the entry and field, never a value.
func Parse(data []byte) (*Cache, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("not valid UTF-8")
	}
	if !json.Valid(data) {
		return nil, errors.New("not valid JSON")
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return nil, errors.New("expected a JSON object")
	}
	raw := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, errors.New("expected a JSON object")
	}
	cache := &Cache{Entries: map[string]*Credentials{}}
	for key, value := range raw {
		c, err := parseEntry(value)
		if err != nil {
			return nil, fmt.Errorf("entry %s: %w", quoteKey(key), err)
		}
		cache.Entries[key] = c
	}
	return cache, nil
}

func parseEntry(raw json.RawMessage) (*Credentials, error) {
	fields, err := entryFields(raw)
	if err != nil {
		return nil, err
	}
	str := func(name string, required bool) (*string, error) {
		v, ok := fields[name]
		if !ok {
			if required {
				return nil, fmt.Errorf("missing field `%s`", name)
			}
			return nil, nil
		}
		if !required && string(v) == "null" {
			return nil, nil
		}
		var s string
		if len(v) == 0 || v[0] != '"' || json.Unmarshal(v, &s) != nil {
			return nil, fmt.Errorf("field `%s`: expected a string", name)
		}
		return &s, nil
	}
	c := &Credentials{}
	for _, f := range []struct {
		name string
		dst  *string
	}{{"type", &c.Type}, {"refresh", &c.Refresh}, {"access", &c.Access}} {
		s, err := str(f.name, true)
		if err != nil {
			return nil, err
		}
		*f.dst = *s
	}
	expires, ok := fields["expires"]
	if !ok {
		return nil, errors.New("missing field `expires`")
	}
	n, err := strconv.ParseUint(string(expires), 10, 64)
	if err != nil {
		return nil, errors.New("field `expires`: expected an unsigned integer")
	}
	c.Expires = n
	if c.AccountID, err = str("account_id", false); err != nil {
		return nil, err
	}
	return c, nil
}

// entryFields reads one entry object, keeping the declared fields and
// refusing a declared field given twice.
func entryFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("expected an object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, errors.New("expected an object")
		}
		name, _ := tok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, errors.New("expected an object")
		}
		declared := false
		for _, f := range credentialFields {
			declared = declared || f == name
		}
		if !declared {
			continue
		}
		if _, dup := out[name]; dup {
			return nil, fmt.Errorf("duplicate field `%s`", name)
		}
		out[name] = value
	}
	return out, nil
}

// quoteKey shows a cache key in an error. Keys are provider and account
// names, not secrets; long or odd ones are cut.
func quoteKey(key string) string {
	if len(key) > 64 {
		key = key[:64] + "..."
	}
	return strings.ToValidUTF8("'"+key+"'", "?")
}

// Store is the OAuth store of one ZDX home.
type Store struct {
	Home string
}

// Path is the oauth.json path.
func (s Store) Path() string { return filepath.Join(s.Home, CacheFile) }

// Load reads oauth.json. A missing file (or a dangling link) is an empty
// cache.
func (s Store) Load() (*Cache, error) {
	data, err := os.ReadFile(s.Path())
	if errors.Is(err, os.ErrNotExist) {
		return &Cache{Entries: map[string]*Credentials{}}, nil
	}
	if err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("failed to read OAuth cache from %s: %v", s.Path(), err)
	}
	cache, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse OAuth cache from %s: %v", s.Path(), err)
	}
	return cache, nil
}

// Save writes the whole cache, owner-only (0600), through a temp file in
// the same directory renamed into place, so no reader sees a partial file.
// Callers hold the lock (Update, Refresh, Remint).
func (s Store) Save(c *Cache) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(c.Entries); err != nil {
		return fmt.Errorf("failed to encode the OAuth cache: %w", err)
	}
	data := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	if err := os.MkdirAll(s.Home, 0o700); err != nil {
		return fmt.Errorf("failed to create directory %s: %w", s.Home, err)
	}
	tmp, err := os.CreateTemp(s.Home, "oauth.tmp.*")
	if err != nil {
		return fmt.Errorf("failed to write %s: %w", s.Path(), err)
	}
	defer os.Remove(tmp.Name())
	err = tmp.Chmod(0o600)
	if err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), s.Path())
	}
	if err != nil {
		return fmt.Errorf("failed to replace %s: %w", s.Path(), err)
	}
	return nil
}

// Lock takes oauth.lock, an exclusive flock shared with every zdx process
// on this home. Providers rotate the refresh token on each refresh, and the
// whole file is rewritten on every change, so every read-modify-write holds
// it. It waits up to LockTimeout, or until ctx ends.
func (s Store) Lock(ctx context.Context) (unlock func(), err error) {
	if err := os.MkdirAll(s.Home, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create directory %s: %w", s.Home, err)
	}
	path := filepath.Join(s.Home, LockFile)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("failed to open OAuth lock file %s: %w", path, err)
	}
	deadline := time.Now().Add(LockTimeout)
	for {
		locked, err := tryFlock(file)
		if err != nil {
			file.Close()
			return nil, fmt.Errorf("failed to lock the OAuth cache: %w", err)
		}
		if locked {
			return func() {
				unlockFlock(file)
				file.Close()
			}, nil
		}
		if time.Now().After(deadline) {
			file.Close()
			return nil, fmt.Errorf("%w at %s (%s)", ErrLockTimeout, path, LockTimeout)
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(lockPoll):
		}
	}
}

// Update applies fn to the stored cache under the lock and saves it. fn
// returning an error saves nothing.
func (s Store) Update(ctx context.Context, fn func(*Cache) error) error {
	unlock, err := s.Lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	cache, err := s.Load()
	if err != nil {
		return err
	}
	if err := fn(cache); err != nil {
		return err
	}
	return s.Save(cache)
}
