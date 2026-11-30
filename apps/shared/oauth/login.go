package oauth

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Anthropic is the API-key provider `zdx login --anthropic` explains.
const Anthropic = "anthropic"

// Names are the providers' display names.
var Names = map[string]string{
	Anthropic:   "Anthropic",
	Claude:      "Claude CLI",
	Codex:       "OpenAI Codex",
	Antigravity: "Google Antigravity",
	Grok:        "Grok Build",
	MuseCode:    "Muse Code",
	Copilot:     "GitHub Copilot",
}

// Terminal is an interactive login's input and output.
type Terminal struct {
	In  *bufio.Reader
	Out io.Writer
	// Interactive is true when In is a terminal: a code login then waits
	// for the browser's localhost callback before it asks for a pasted
	// code.
	Interactive bool
	// OpenBrowser opens a URL, best effort. Nil opens nothing.
	OpenBrowser func(url string)
}

func (t Terminal) printf(format string, args ...any) { fmt.Fprintf(t.Out, format, args...) }

func (t Terminal) line() (string, error) {
	s, err := t.In.ReadString('\n')
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return s, err
}

func (t Terminal) open(url string) {
	if t.OpenBrowser != nil {
		t.OpenBrowser(url)
	}
}

func accountSuffix(account string) string {
	if account == "" {
		return ""
	}
	return " (account: " + account + ")"
}

// Login runs `zdx login` for provider and account.
func (c *Client) Login(ctx context.Context, t Terminal, provider, account string) error {
	account, err := NormalizeAccount(account)
	if err != nil {
		return err
	}
	if provider == Anthropic {
		t.printf("Anthropic uses API keys.\nSet ANTHROPIC_API_KEY in your shell to authenticate.\n")
		return nil
	}
	name, known := Names[provider]
	if !known {
		return fmt.Errorf("unknown provider %q", provider)
	}
	key := Key(provider, account)
	if replace, err := c.confirmReplace(t, provider, key, name+accountSuffix(account)); err != nil || !replace {
		return err
	}
	switch provider {
	case MuseCode:
		return c.loginMuse(ctx, t, key, account)
	case Copilot:
		return c.loginCopilot(ctx, t, key, account)
	}
	return c.loginCode(ctx, t, codeFlows[provider], key, account)
}

// confirmReplace asks before a login replaces stored credentials.
func (c *Client) confirmReplace(t Terminal, provider, key, label string) (bool, error) {
	cache, err := c.Store.Load()
	if err != nil {
		return false, err
	}
	existing := cache.Get(key)
	if existing == nil {
		return true, nil
	}
	shown, kind := existing.Access, "token"
	switch provider {
	case MuseCode:
		kind = "key"
	case Copilot:
		shown = existing.Refresh
	}
	t.printf("Already logged in to %s (%s: %s)\n", label, kind, MaskToken(shown))
	t.printf("Do you want to replace the existing credentials? [y/N] ")
	answer, err := t.line()
	if err != nil {
		return false, err
	}
	if !strings.EqualFold(strings.TrimSpace(answer), "y") {
		t.printf("Login cancelled.\n")
		return false, nil
	}
	return true, nil
}

func (c *Client) save(ctx context.Context, key string, creds *Credentials) error {
	return c.Store.Update(ctx, func(cache *Cache) error {
		cache.Entries[key] = creds
		return nil
	})
}

func (c *Client) loginCode(ctx context.Context, t Terminal, flow codeFlow, key, account string) error {
	pkce := NewPKCE()
	state := randomHex(16)
	port := flow.port
	if port == 0 {
		port = randomHighPort()
	}
	redirect := flow.redirect(port)
	authURL := flow.authorize(c.urls(), pkce, state, redirect)

	t.printf("%s\n\n", flow.intro)
	t.printf("  1. A browser window will open (or visit the URL below)\n")
	t.printf("  2. %s\n", flow.account)
	t.printf("  3. If redirected to localhost, return here to continue\n")
	t.printf("  4. Otherwise, paste the authorization code or URL\n\n")
	t.printf("Authorization URL:\n  %s\n\n", authURL)
	t.open(authURL)

	code := ""
	if t.Interactive {
		wait := flow.wait
		if wait == 0 {
			wait = 2 * time.Minute
		}
		code = awaitCallback(ctx, port, flow.path, state, wait)
	}
	if code == "" {
		t.printf("Paste authorization code (or full redirect URL): ")
		input, err := t.line()
		if err != nil {
			return err
		}
		pasted, pastedState := ParseAuthorizationInput(input)
		if pastedState != "" && pastedState != state {
			return errors.New("State mismatch")
		}
		if pasted == "" {
			return errors.New("Authorization code cannot be empty")
		}
		code = pasted
	}

	t.printf("Exchanging code for tokens...\n")
	creds, err := flow.exchange(c, ctx, code, state, pkce, redirect)
	if err != nil {
		return err
	}
	shown := "token: " + MaskToken(creds.Access)
	if flow.provider == Antigravity {
		t.printf("Discovering Antigravity project...\n")
		project := c.DiscoverAntigravityProject(ctx, creds.Access)
		creds.AccountID = &project
		shown = "project: " + project
	}
	if err := c.save(ctx, key, creds); err != nil {
		return err
	}
	t.printf("\n✓ Logged in to %s%s (%s)\n", flow.name, accountSuffix(account), shown)
	t.printf("  Credentials saved to: %s\n", c.Store.Path())
	return nil
}

func randomHighPort() int {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return 49152 + int(binary.LittleEndian.Uint16(b[:])%16384)
}

const callbackPage = `<!doctype html><html><head><meta charset="utf-8" /><title>Authentication successful</title></head><body><p>Authentication successful. Return to your terminal to continue.</p></body></html>`

// awaitCallback serves the redirect URI on 127.0.0.1:port until a request
// on path carries state and a code, or wait passes. Other requests get 400.
// "" when the port cannot be bound or no code came.
func awaitCallback(ctx context.Context, port int, path, state string, wait time.Duration) string {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return ""
	}
	codes := make(chan string, 1)
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != path || q.Get("state") != state || q.Get("code") == "" {
			http.Error(w, "Invalid OAuth callback", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, callbackPage)
		select {
		case codes <- q.Get("code"):
		default:
		}
	})}
	go srv.Serve(ln)
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	select {
	case code := <-codes:
		return code
	case <-time.After(wait):
	case <-ctx.Done():
	}
	return ""
}

func (c *Client) loginMuse(ctx context.Context, t Terminal, key, account string) error {
	t.printf("Note: Meta documents the Muse Code subscription as working only\n")
	t.printf("through its own CLI. Whether a key minted here bills to your\n")
	t.printf("subscription or to pay-as-you-go is not established. Verify it\n")
	t.printf("against your Meta billing and usage records before relying on it.\n\n")

	device, err := c.StartMuseDevice(ctx)
	if err != nil {
		return err
	}
	t.printf("To log in to Muse Code with your Meta account:\n\n")
	t.printf("  1. A browser window will open (or visit the URL below)\n")
	t.printf("  2. Enter this code when prompted:\n\n")
	t.printf("       %s\n\n", device.UserCode)
	t.printf("  3. Approve the request, then return here. Login completes on its own.\n\n")
	t.printf("Verification URL:\n  %s\n\n", device.DisplayURI())
	t.open(device.DisplayURI())

	t.printf("Waiting for approval...\n")
	identity, err := c.PollMuseDevice(ctx, device)
	if err != nil {
		return err
	}
	t.printf("Approved. Requesting Model API key...\n")
	answer, err := c.RequestMuseKey(ctx, identity, true)
	if err != nil {
		return err
	}
	creds, err := answer.Credentials(identity)
	if err != nil {
		return err
	}
	if err := c.save(ctx, key, creds); err != nil {
		return err
	}
	t.printf("\n✓ Logged in to Muse Code%s (key: %s)\n", accountSuffix(account), MaskToken(creds.Access))
	if tier := trimmed(answer.SubsTierName); tier != "" {
		t.printf("  Plan: %s\n", tier)
	}
	t.printf("  Credentials saved to: %s\n", c.Store.Path())
	t.printf("  Check allowance with: zdx quota\n")
	return nil
}

func (c *Client) loginCopilot(ctx context.Context, t Terminal, key, account string) error {
	t.printf("Note: zdx signs in as the VS Code Copilot Chat client. GitHub does\n")
	t.printf("not authorize this for third-party tools and may flag the account.\n\n")

	device, err := c.StartCopilotDevice(ctx)
	if err != nil {
		return err
	}
	t.printf("To log in to GitHub Copilot with your GitHub account:\n\n")
	t.printf("  1. A browser window will open (or visit the URL below)\n")
	t.printf("  2. Enter this code when prompted:\n\n")
	t.printf("       %s\n\n", device.UserCode)
	t.printf("  3. Authorize the request, then return here. Login completes on its own.\n\n")
	t.printf("Verification URL:\n  %s\n\n", device.VerificationURI)
	t.open(device.VerificationURI)

	t.printf("Waiting for approval...\n")
	github, err := c.PollCopilotDevice(ctx, device)
	if err != nil {
		return err
	}
	t.printf("Approved. Requesting a Copilot token...\n")
	creds, err := c.ExchangeCopilot(ctx, github)
	if err != nil {
		return err
	}
	if err := c.save(ctx, key, creds); err != nil {
		return err
	}
	t.printf("\n✓ Logged in to GitHub Copilot%s (token: %s)\n", accountSuffix(account), MaskToken(github))
	t.printf("  Credentials saved to: %s\n", c.Store.Path())
	models, err := c.EnableCopilotModels(ctx, creds.Access)
	if err != nil {
		t.printf("  Could not read the account's models: %v\n", err)
		return nil
	}
	if len(models.Enabled) > 0 {
		t.printf("  Enabled models: %s\n", strings.Join(models.Enabled, ", "))
	}
	if len(models.Available) > 0 {
		t.printf("  Account models: %s\n", strings.Join(models.Available, ", "))
	}
	return nil
}

// Logout runs `zdx logout` for provider and account: it removes that one
// entry and keeps every other.
func (c *Client) Logout(ctx context.Context, out io.Writer, provider, account string) error {
	account, err := NormalizeAccount(account)
	if err != nil {
		return err
	}
	if provider == Anthropic {
		fmt.Fprintf(out, "Anthropic uses API keys.\nUnset ANTHROPIC_API_KEY to remove authentication.\n")
		return nil
	}
	name, known := Names[provider]
	if !known {
		return fmt.Errorf("unknown provider %q", provider)
	}
	label := name + accountSuffix(account)
	removed, err := c.remove(ctx, Key(provider, account))
	if err != nil {
		return err
	}
	if !removed {
		fmt.Fprintf(out, "Not logged in to %s (no credentials found).\n", label)
		return nil
	}
	fmt.Fprintf(out, "✓ Logged out from %s\n  Credentials removed from: %s\n", label, c.Store.Path())
	return nil
}

func (c *Client) remove(ctx context.Context, key string) (bool, error) {
	unlock, err := c.Store.Lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	cache, err := c.Store.Load()
	if err != nil {
		return false, err
	}
	if cache.Get(key) == nil {
		return false, nil
	}
	delete(cache.Entries, key)
	return true, c.Store.Save(cache)
}
