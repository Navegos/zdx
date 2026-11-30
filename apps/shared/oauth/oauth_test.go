package oauth

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/sandbox"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

var testNow = time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)

var (
	future = uint64(testNow.Add(time.Hour).UnixMilli())
	past   = uint64(testNow.Add(-time.Hour).UnixMilli())
)

func str(s string) *string { return &s }

// fake answers each path from routes and records every request.
type fake struct {
	server *httptest.Server
	mu     sync.Mutex
	reqs   map[string][]*http.Request
	bodies map[string][]string
	routes map[string]http.HandlerFunc
}

func newFake(t *testing.T, routes map[string]http.HandlerFunc) *fake {
	t.Helper()
	f := &fake{routes: routes, reqs: map[string][]*http.Request{}, bodies: map[string][]string{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs[r.URL.Path] = append(f.reqs[r.URL.Path], r)
		f.bodies[r.URL.Path] = append(f.bodies[r.URL.Path], string(body))
		h := f.routes[r.URL.Path]
		f.mu.Unlock()
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fake) count(path string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs[path])
}

func (f *fake) body(path string, i int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[path][i]
}

func (f *fake) header(path string, i int, name string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[path][i].Header.Get(name)
}

func (f *fake) endpoints() Endpoints {
	u := f.server.URL
	return Endpoints{
		ClaudeAuthorize: u + "/claude/authorize", ClaudeToken: u + "/claude/token",
		CodexAuthorize: u + "/codex/authorize", CodexToken: u + "/codex/token",
		AntigravityAuthorize: u + "/ag/authorize", AntigravityToken: u + "/ag/token",
		AntigravityCodeAssist: []string{u + "/ag1", u + "/ag2"},
		GrokAuthorize:         u + "/grok/authorize", GrokToken: u + "/grok/token",
		MuseDevice: u + "/muse/device", MuseDeviceToken: u + "/muse/token", MuseKey: u + "/muse/key",
		CopilotDevice: u + "/gh/device", CopilotAccessToken: u + "/gh/token", CopilotToken: u + "/gh/copilot",
		CopilotAPI: u + "/copilot",
	}
}

func serve(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func client(t *testing.T, f *fake) *Client {
	t.Helper()
	c := &Client{Store: Store{Home: t.TempDir()}, Now: func() time.Time { return testNow }, Version: "9.9.9-test", pollUnit: time.Millisecond}
	if f != nil {
		c.Endpoints = f.endpoints()
	}
	return c
}

func write(t *testing.T, s Store, entries map[string]*Credentials) {
	t.Helper()
	if err := s.Save(&Cache{Entries: entries}); err != nil {
		t.Fatal(err)
	}
}

func load(t *testing.T, s Store) *Cache {
	t.Helper()
	c, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestParseFollowsTheRustReader(t *testing.T) {
	for name, contents := range map[string]string{
		"not json":          `{"claude-cli": tok-SECRET`,
		"not an object":     `["tok-SECRET"]`,
		"null":              `null`,
		"missing field":     `{"claude-cli":{"type":"oauth","access":"tok-SECRET","expires":1}}`,
		"wrong type":        `{"claude-cli":{"type":"oauth","refresh":"r","access":"a","expires":"tok-SECRET"}}`,
		"float expires":     `{"claude-cli":{"type":"oauth","refresh":"r","access":"a","expires":1.5e12}}`,
		"negative expires":  `{"claude-cli":{"type":"oauth","refresh":"r","access":"a","expires":-1}}`,
		"duplicate field":   `{"claude-cli":{"type":"oauth","refresh":"tok-SECRET","refresh":"x","access":"a","expires":1}}`,
		"entry not object":  `{"claude-cli":"tok-SECRET"}`,
		"account_id number": `{"claude-cli":{"type":"oauth","refresh":"r","access":"a","expires":1,"account_id":7}}`,
		"invalid utf8":      "{\"claude-cli\":{\"type\":\"oauth\",\"refresh\":\"\xff tok-SECRET\",\"access\":\"a\",\"expires\":1}}",
	} {
		_, err := Parse([]byte(contents))
		if err == nil {
			t.Errorf("%s: parsed", name)
		} else if strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: error leaks contents: %v", name, err)
		}
	}
	cache, err := Parse([]byte(`{
		"claude-cli": {"type":"oauth","refresh":"r","access":"a","expires":1},
		"claude-cli": {"type":"oauth","refresh":"r2","access":"a2","expires":18446744073709551615,"account_id":null,"extra":[1]},
		"openai-codex@work": {"type":"oauth","refresh":"r","access":"a","expires":2,"account_id":"acct"}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if c := cache.Get("claude-cli"); c.Access != "a2" || c.Expires != NoExpiry || c.AccountID != nil {
		t.Errorf("last duplicate key wins: %+v", c)
	}
	if c := cache.Get("openai-codex@work"); c == nil || *c.AccountID != "acct" {
		t.Errorf("named account: %+v", c)
	}
}

func TestSaveIsPrivateAndRoundTrips(t *testing.T) {
	s := Store{Home: filepath.Join(t.TempDir(), "home")}
	write(t, s, map[string]*Credentials{
		"claude-cli":      {Type: "oauth", Refresh: "r", Access: "a<&>", Expires: NoExpiry},
		"claude-cli@work": {Type: "oauth", Refresh: "r", Access: "w", Expires: 5, AccountID: str("id")},
	})
	info, err := os.Stat(s.Path())
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode().Perm())
	}
	data, _ := os.ReadFile(s.Path())
	if !strings.Contains(string(data), `"access": "a<&>"`) || !strings.Contains(string(data), `"expires": 18446744073709551615`) {
		t.Errorf("file = %s", data)
	}
	cache := load(t, s)
	if cache.Get("claude-cli").Access != "a<&>" || *cache.Get("claude-cli@work").AccountID != "id" {
		t.Errorf("round trip = %+v", cache.Entries)
	}
	if got := cache.Accounts(Claude); strings.Join(got, ",") != ",work" {
		t.Errorf("accounts = %q", got)
	}
	entries, _ := os.ReadDir(s.Home)
	if len(entries) != 1 {
		t.Errorf("temp file left behind: %d entries", len(entries))
	}
}

func TestLockIsExclusiveAndTimesOutWithTheContext(t *testing.T) {
	s := Store{Home: t.TempDir()}
	unlock, err := s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if _, err := s.Lock(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("second lock = %v", err)
	}
	unlock()
	again, err := s.Lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestRefreshRenewsOnceAndKeepsTheAccountID(t *testing.T) {
	f := newFake(t, map[string]http.HandlerFunc{
		"/claude/token": serve(`{"access_token":"new-access","expires_in":3600}`),
	})
	c := client(t, f)
	write(t, c.Store, map[string]*Credentials{
		"claude-cli@work": {Type: "oauth", Refresh: "old-refresh", Access: "old", Expires: past, AccountID: str("kept")},
		"claude-cli":      {Type: "oauth", Refresh: "r", Access: "default", Expires: future},
	})
	got, err := c.Refresh(context.Background(), "claude-cli@work", 0)
	if err != nil {
		t.Fatal(err)
	}
	wantExpires := uint64(testNow.Add(55 * time.Minute).UnixMilli())
	if got.Access != "new-access" || got.Refresh != "old-refresh" || got.Expires != wantExpires || *got.AccountID != "kept" {
		t.Errorf("refreshed = %+v", got)
	}
	var sent map[string]string
	_ = json.Unmarshal([]byte(f.body("/claude/token", 0)), &sent)
	if sent["grant_type"] != "refresh_token" || sent["refresh_token"] != "old-refresh" || sent["client_id"] != claudeClientID {
		t.Errorf("request = %v", sent)
	}
	if ua, set := f.reqs["/claude/token"][0].Header["User-Agent"]; set {
		t.Errorf("user agent sent: %q", ua)
	}
	stored := load(t, c.Store)
	if stored.Get("claude-cli@work").Access != "new-access" || stored.Get("claude-cli").Access != "default" {
		t.Errorf("store = %+v", stored.Entries)
	}
	// Fresh now: a second caller reuses it without a call.
	if again, err := c.Refresh(context.Background(), "claude-cli@work", 0); err != nil || again.Access != "new-access" {
		t.Errorf("second refresh = %+v %v", again, err)
	}
	if n := f.count("/claude/token"); n != 1 {
		t.Errorf("token calls = %d", n)
	}
	if _, err := c.Refresh(context.Background(), "grok-build", 0); !errors.Is(err, ErrNotLoggedIn) {
		t.Errorf("missing account = %v", err)
	}
}

func TestRefreshFailureKeepsTheStoreAndHidesTheBody(t *testing.T) {
	f := newFake(t, map[string]http.HandlerFunc{
		"/grok/token": status(400, `{"error":"invalid_grant","error_description":"tok-SECRET"}`),
	})
	c := client(t, f)
	write(t, c.Store, map[string]*Credentials{"grok-build": {Type: "oauth", Refresh: "r-SECRET", Access: "a", Expires: past}})
	_, err := c.Refresh(context.Background(), "grok-build", 0)
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") || !strings.Contains(err.Error(), "invalid_grant") || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
	if load(t, c.Store).Get("grok-build").Access != "a" {
		t.Error("store changed")
	}
}

func jwt(claims string) string {
	return "h." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".s"
}

func TestProviderRefreshShapes(t *testing.T) {
	token := jwt(`{"https://api.openai.com/auth":{"chatgpt_account_id":"acct-1"}}`)
	f := newFake(t, map[string]http.HandlerFunc{
		"/codex/token": serve(`{"access_token":"` + token + `","refresh_token":"rotated","expires_in":600}`),
		"/ag/token":    serve(`{"access_token":"ag","expires_in":3600}`),
		"/grok/token":  serve(`{"access_token":"grok"}`),
		"/gh/copilot":  serve(`{"token":"tid=1;proxy-ep=proxy.business.githubcopilot.com","expires_at":1700000000}`),
	})
	c := client(t, f)
	write(t, c.Store, map[string]*Credentials{
		"openai-codex":       {Type: "oauth", Refresh: "r", Access: "a", Expires: past},
		"google-antigravity": {Type: "oauth", Refresh: "r", Access: "a", Expires: past, AccountID: str("project")},
		"grok-build":         {Type: "oauth", Refresh: "r", Access: "a", Expires: past},
		"github-copilot":     {Type: "oauth", Refresh: "gho", Access: "a", Expires: past},
	})
	ctx := context.Background()
	codex, err := c.Refresh(ctx, "openai-codex", 0)
	if err != nil || codex.Refresh != "rotated" || *codex.AccountID != "acct-1" {
		t.Errorf("codex = %+v %v", codex, err)
	}
	if q, _ := url.ParseQuery(f.body("/codex/token", 0)); q.Get("grant_type") != "refresh_token" || q.Get("client_id") != codexClientID {
		t.Errorf("codex form = %v", q)
	}
	ag, err := c.Refresh(ctx, "google-antigravity", 0)
	if err != nil || *ag.AccountID != "project" || ag.Refresh != "r" {
		t.Errorf("antigravity = %+v %v", ag, err)
	}
	if q, _ := url.ParseQuery(f.body("/ag/token", 0)); q.Get("client_secret") == "" {
		t.Errorf("antigravity form = %v", q)
	}
	grok, err := c.Refresh(ctx, "grok-build", 0)
	if err != nil || grok.Expires != uint64(testNow.Add(55*time.Minute).UnixMilli()) {
		t.Errorf("grok default lifetime = %+v %v", grok, err)
	}
	if f.header("/grok/token", 0, "Accept") != "application/json" {
		t.Error("grok Accept header")
	}
	cp, err := c.Refresh(ctx, "github-copilot", 0)
	if err != nil || cp.Refresh != "gho" || cp.Expires != 1_700_000_000_000-5*60*1000 {
		t.Errorf("copilot = %+v %v", cp, err)
	}
	if f.header("/gh/copilot", 0, "Authorization") != "Bearer gho" || f.header("/gh/copilot", 0, "Copilot-Integration-Id") != CopilotIntegrationID {
		t.Error("copilot exchange headers")
	}
	if host, found := CopilotAPI(cp.Access); !found || host != "https://api.business.githubcopilot.com" {
		t.Errorf("copilot API = %q", host)
	}
}

func TestCopilotAPIHost(t *testing.T) {
	for token, want := range map[string]string{
		"tid=abc;exp=1;proxy-ep=proxy.individual.githubcopilot.com;st=dotcom": "https://api.individual.githubcopilot.com",
		"tid=1;exp=2":                       "",
		"proxy-ep=":                         "",
		"proxy-ep=evil.example/path":        "",
		"proxy-ep=other.githubcopilot.com;": "https://other.githubcopilot.com",
	} {
		got, _ := CopilotAPI(token)
		if got != want {
			t.Errorf("%q: %q, want %q", token, got, want)
		}
	}
}

func TestCopilotRejectedTokenAsksForLogin(t *testing.T) {
	f := newFake(t, map[string]http.HandlerFunc{"/gh/copilot": status(401, `tok-SECRET`)})
	c := client(t, f)
	_, err := c.ExchangeCopilot(context.Background(), "gho")
	if err == nil || !strings.Contains(err.Error(), "zdx login --github-copilot") || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("err = %v", err)
	}
}

func TestRemintComparesAndSwaps(t *testing.T) {
	f := newFake(t, map[string]http.HandlerFunc{
		"/muse/key": serve(`{"api_key":" LLM|new ","is_subs_active":true,"user_email":" Someone@Example.COM "}`),
	})
	c := client(t, f)
	write(t, c.Store, map[string]*Credentials{"muse-code": {Type: "oauth", Refresh: "identity", Access: "LLM|current", Expires: NoExpiry}})
	ctx := context.Background()
	// Another process already re-minted: the stored key is not the rejected one.
	got, err := c.Remint(ctx, "muse-code", "LLM|older")
	if err != nil || got.Access != "LLM|current" || f.count("/muse/key") != 0 {
		t.Errorf("stale reject = %+v %v (%d calls)", got, err, f.count("/muse/key"))
	}
	got, err = c.Remint(ctx, "muse-code", "LLM|current")
	if err != nil || got.Access != "LLM|new" || got.Refresh != "identity" || got.Expires != NoExpiry || *got.AccountID != "someone@example.com" {
		t.Errorf("remint = %+v %v", got, err)
	}
	if f.header("/muse/key", 0, "Authorization") != "Bearer identity" || f.header("/muse/key", 0, "User-Agent") != "zdx/9.9.9-test" || f.body("/muse/key", 0) != "{}" {
		t.Error("mint request")
	}
	if load(t, c.Store).Get("muse-code").Access != "LLM|new" {
		t.Error("not saved")
	}
	if _, err := c.Remint(ctx, "claude-cli", "x"); err == nil {
		t.Error("remint of another provider")
	}
}

func TestMuseKeyRules(t *testing.T) {
	inactive, required, action, none := false, true, "https://example.test/pay", ""
	for name, tc := range map[string]struct {
		key  MuseKey
		want string
	}{
		"inactive":      {MuseKey{APIKey: str("k"), IsSubsActive: &inactive}, "inactive"},
		"payment":       {MuseKey{RequirePayment: &required}, "required for this account"},
		"action":        {MuseKey{RequirePaymentActionURL: &action}, "required: https://example.test/pay"},
		"blank key":     {MuseKey{APIKey: &none}, "did not issue"},
		"user id first": {MuseKey{APIKey: str("k"), UserID: str(" 42 "), UserEmail: str("x@y")}, ""},
	} {
		creds, err := tc.key.Credentials("identity")
		if tc.want == "" {
			if err != nil || *creds.AccountID != "42" {
				t.Errorf("%s: %+v %v", name, creds, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	f := newFake(t, map[string]http.HandlerFunc{"/muse/key": status(403, "")})
	if _, err := client(t, f).RequestMuseKey(context.Background(), "id", true); err == nil || !strings.Contains(err.Error(), "session expired") {
		t.Errorf("403 = %v", err)
	}
}

func TestDevicePolls(t *testing.T) {
	var mu sync.Mutex
	answers := []string{`{"error":"authorization_pending"}`, `{"error":"slow_down","interval":1}`, `{"access_token":"gho_new"}`}
	f := newFake(t, map[string]http.HandlerFunc{
		"/gh/token": func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			w.WriteHeader(400)
			io.WriteString(w, answers[0])
			answers = answers[1:]
		},
		"/muse/token": serve(`{"error":"access_denied"}`),
	})
	c := client(t, f)
	ctx := context.Background()
	d := &Device{DeviceCode: "dev", Interval: 1, ExpiresIn: 5000}
	token, err := c.PollCopilotDevice(ctx, d)
	if err != nil || token != "gho_new" {
		t.Fatalf("copilot poll = %q %v", token, err)
	}
	if q, _ := url.ParseQuery(f.body("/gh/token", 0)); q.Get("device_code") != "dev" || q.Get("grant_type") != deviceCodeGrant {
		t.Errorf("poll form = %v", q)
	}
	if _, err := c.PollMuseDevice(ctx, d); err == nil || !strings.Contains(err.Error(), "denied") {
		t.Errorf("denied = %v", err)
	}
	// A code with no time left never sends a request.
	start := time.Now()
	if _, err := c.PollMuseDevice(ctx, &Device{DeviceCode: "dev", Interval: 5, ExpiresIn: 0}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("expired = %v", err)
	}
	if f.count("/muse/token") != 1 || time.Since(start) > time.Second {
		t.Errorf("expired code polled: %d", f.count("/muse/token"))
	}
}

func TestMuseDeviceRedirectIsExplained(t *testing.T) {
	f := newFake(t, map[string]http.HandlerFunc{"/muse/device": func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.test/unsupportedbrowser", http.StatusFound)
	}})
	_, err := client(t, f).StartMuseDevice(context.Background())
	if err == nil || !strings.Contains(err.Error(), "redirected away") {
		t.Errorf("err = %v", err)
	}
}

func TestParseAuthorizationInput(t *testing.T) {
	for input, want := range map[string][2]string{
		"  ": {"", ""},
		"http://localhost:1455/auth/callback?code=c1&state=s1": {"c1", "s1"},
		"c2#s2":            {"c2", "s2"},
		"code=c3&state=s3": {"c3", "s3"},
		"plain-code\n":     {"plain-code", ""},
	} {
		code, state := ParseAuthorizationInput(input)
		if code != want[0] || state != want[1] {
			t.Errorf("%q = %q %q", input, code, state)
		}
	}
}

func terminal(input string, out *strings.Builder) Terminal {
	return Terminal{In: bufio.NewReader(strings.NewReader(input)), Out: out}
}

func TestCodeLoginWithAPastedRedirect(t *testing.T) {
	f := newFake(t, map[string]http.HandlerFunc{
		"/claude/token": serve(`{"access_token":"sk-ant-oat-access-token","refresh_token":"r","expires_in":3600}`),
	})
	c := client(t, f)
	// The state is random; read it from the printed URL through a pipe.
	pr, pw := io.Pipe()
	var out strings.Builder
	var outMu sync.Mutex
	printed := make(chan string, 1)
	t2 := Terminal{In: bufio.NewReader(pr), Out: writerFunc(func(p []byte) (int, error) {
		outMu.Lock()
		defer outMu.Unlock()
		out.Write(p)
		if i := strings.Index(out.String(), "/claude/authorize?"); i >= 0 && strings.Contains(out.String(), "Paste") {
			select {
			case printed <- out.String()[i:]:
			default:
			}
		}
		return len(p), nil
	})}
	go func() {
		text := <-printed
		u, _ := url.Parse("http://x" + strings.Fields(text)[0])
		io.WriteString(pw, "http://localhost/callback?code=the-code&state="+u.Query().Get("state")+"\n")
	}()
	if err := c.Login(context.Background(), t2, Claude, " work "); err != nil {
		t.Fatal(err)
	}
	var sent map[string]string
	_ = json.Unmarshal([]byte(f.body("/claude/token", 0)), &sent)
	if sent["code"] != "the-code" || sent["grant_type"] != "authorization_code" || sent["code_verifier"] == "" || !strings.HasPrefix(sent["redirect_uri"], "http://localhost:") {
		t.Errorf("exchange = %v", sent)
	}
	stored := load(t, c.Store).Get("claude-cli@work")
	if stored == nil || stored.Access != "sk-ant-oat-access-token" {
		t.Fatalf("stored = %+v", stored)
	}
	if !strings.Contains(out.String(), "✓ Logged in to Claude CLI (account: work) (token: sk-ant-oat-a...)") || strings.Contains(out.String(), "access-token") {
		t.Errorf("output = %s", out.String())
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func TestCodeLoginRefusesAnotherState(t *testing.T) {
	c := client(t, newFake(t, nil))
	var out strings.Builder
	err := c.Login(context.Background(), terminal("code#not-the-state\n", &out), Grok, "")
	if err == nil || err.Error() != "State mismatch" {
		t.Errorf("err = %v", err)
	}
	if err := c.Login(context.Background(), terminal("", &out), Codex, ""); err == nil || !strings.Contains(err.Error(), "cannot be empty") {
		t.Errorf("empty = %v", err)
	}
	if !strings.Contains(out.String(), "/codex/authorize?response_type=code&client_id=") {
		t.Errorf("output = %s", out.String())
	}
}

func TestLoginAsksBeforeReplacing(t *testing.T) {
	c := client(t, nil)
	write(t, c.Store, map[string]*Credentials{"github-copilot": {Type: "oauth", Refresh: "gho_0123456789abcdef", Access: "a", Expires: 1}})
	var out strings.Builder
	if err := c.Login(context.Background(), terminal("n\n", &out), Copilot, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Already logged in to GitHub Copilot (token: gho_01234567...)") || !strings.Contains(out.String(), "Login cancelled.") {
		t.Errorf("output = %s", out.String())
	}
	if _, err := NormalizeAccount("we:ird"); err == nil || !strings.Contains(err.Error(), "cannot contain") {
		t.Errorf("account = %v", err)
	}
}

func TestLogoutRemovesOnlyThatAccount(t *testing.T) {
	c := client(t, nil)
	write(t, c.Store, map[string]*Credentials{
		"claude-cli":      {Type: "oauth", Refresh: "r", Access: "default", Expires: 1},
		"claude-cli@work": {Type: "oauth", Refresh: "r", Access: "work", Expires: 1},
	})
	var out strings.Builder
	if err := c.Logout(context.Background(), &out, Claude, "work"); err != nil {
		t.Fatal(err)
	}
	if err := c.Logout(context.Background(), &out, Claude, "work"); err != nil {
		t.Fatal(err)
	}
	want := "✓ Logged out from Claude CLI (account: work)\n  Credentials removed from: " + c.Store.Path() + "\nNot logged in to Claude CLI (account: work) (no credentials found).\n"
	if out.String() != want {
		t.Errorf("output = %q", out.String())
	}
	if stored := load(t, c.Store); stored.Get("claude-cli") == nil || stored.Get("claude-cli@work") != nil {
		t.Errorf("store = %+v", stored.Entries)
	}
	empty := client(t, nil)
	if err := empty.Logout(context.Background(), &out, Grok, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(empty.Store.Path()); !errors.Is(err, os.ErrNotExist) {
		t.Error("logout without credentials wrote a store")
	}
}

func TestAntigravityProjectDiscovery(t *testing.T) {
	f := newFake(t, map[string]http.HandlerFunc{
		"/ag1/v1internal:loadCodeAssist": status(500, ""),
		"/ag2/v1internal:loadCodeAssist": serve(`{"cloudaicompanionProject":{"id":"proj-2"}}`),
	})
	c := client(t, f)
	if got := c.DiscoverAntigravityProject(context.Background(), "tok"); got != "proj-2" {
		t.Errorf("project = %q", got)
	}
	none := client(t, newFake(t, nil))
	if got := none.DiscoverAntigravityProject(context.Background(), "tok"); got != AntigravityDefaultProject {
		t.Errorf("fallback = %q", got)
	}
}
