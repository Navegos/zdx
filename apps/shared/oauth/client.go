package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// Endpoints are the provider URLs. An empty field is the production URL;
// tests point them at a local server.
type Endpoints struct {
	ClaudeAuthorize, ClaudeToken           string
	CodexAuthorize, CodexToken             string
	AntigravityAuthorize, AntigravityToken string
	// AntigravityCodeAssist are the hosts asked for the account's project,
	// in order.
	AntigravityCodeAssist []string
	GrokAuthorize         string
	GrokToken             string
	MuseDevice            string
	MuseDeviceToken       string
	MuseKey               string
	CopilotDevice         string
	CopilotAccessToken    string
	CopilotToken          string
	// CopilotAPI overrides the API host the Copilot token names (models).
	CopilotAPI string
}

// Production endpoints.
const (
	ClaudeAuthorizeURL      = "https://claude.ai/oauth/authorize"
	ClaudeTokenURL          = "https://console.anthropic.com/v1/oauth/token"
	CodexAuthorizeURL       = "https://auth.openai.com/oauth/authorize"
	CodexTokenURL           = "https://auth.openai.com/oauth/token"
	AntigravityAuthorizeURL = "https://accounts.google.com/o/oauth2/v2/auth"
	AntigravityTokenURL     = "https://oauth2.googleapis.com/token"
	GrokAuthorizeURL        = "https://auth.x.ai/oauth2/authorize"
	GrokTokenURL            = "https://auth.x.ai/oauth2/token"
	MuseDeviceURL           = "https://auth.meta.com/oidc/device/authorization/"
	MuseDeviceTokenURL      = "https://auth.meta.com/oidc/device/token/"
	MuseKeyURL              = "https://api.meta.ai/muse-code/key"
	CopilotDeviceURL        = "https://github.com/login/device/code"
	CopilotAccessTokenURL   = "https://github.com/login/oauth/access_token"
	CopilotTokenURL         = "https://api.github.com/copilot_internal/v2/token"
)

var antigravityCodeAssistHosts = []string{
	"https://cloudcode-pa.googleapis.com",
	"https://daily-cloudcode-pa.googleapis.com",
}

func (e Endpoints) withDefaults() Endpoints {
	set := func(v *string, def string) {
		if *v == "" {
			*v = def
		}
	}
	set(&e.ClaudeAuthorize, ClaudeAuthorizeURL)
	set(&e.ClaudeToken, ClaudeTokenURL)
	set(&e.CodexAuthorize, CodexAuthorizeURL)
	set(&e.CodexToken, CodexTokenURL)
	set(&e.AntigravityAuthorize, AntigravityAuthorizeURL)
	set(&e.AntigravityToken, AntigravityTokenURL)
	set(&e.GrokAuthorize, GrokAuthorizeURL)
	set(&e.GrokToken, GrokTokenURL)
	set(&e.MuseDevice, MuseDeviceURL)
	set(&e.MuseDeviceToken, MuseDeviceTokenURL)
	set(&e.MuseKey, MuseKeyURL)
	set(&e.CopilotDevice, CopilotDeviceURL)
	set(&e.CopilotAccessToken, CopilotAccessTokenURL)
	set(&e.CopilotToken, CopilotTokenURL)
	if len(e.AntigravityCodeAssist) == 0 {
		e.AntigravityCodeAssist = antigravityCodeAssistHosts
	}
	return e
}

// Per-request limits: every auth call is bounded, so a stalled socket cannot
// outlive a device code's deadline.
const (
	ConnectTimeout = 10 * time.Second
	RequestTimeout = 25 * time.Second
)

// Client runs the provider calls on one store.
type Client struct {
	Store Store
	// HTTP sends the requests. Nil is NewHTTPClient().
	HTTP *http.Client
	// Now is the clock for expiry. Nil is time.Now.
	Now func() time.Time
	// Version is the zdx version, sent as `zdx/<version>` where a provider
	// needs a user agent (Muse Code).
	Version   string
	Endpoints Endpoints

	// pollUnit scales device-code poll intervals (tests). Zero is a second.
	pollUnit time.Duration
}

// NewHTTPClient is the client every auth call uses by default: bounded
// connect and request time, proxies from the environment, and no redirects.
// A redirect is answered as its own status: auth.meta.com bounces a client
// it does not accept to an HTML page, which would otherwise parse as a
// confusing JSON failure, and no credential is sent to another host.
func NewHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: ConnectTimeout}).DialContext
	return &http.Client{
		Transport: transport,
		Timeout:   RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

var defaultHTTP = sync.OnceValue(NewHTTPClient)

func (c *Client) http() *http.Client {
	if c.HTTP == nil {
		return defaultHTTP()
	}
	return c.HTTP
}

func (c *Client) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

func (c *Client) urls() Endpoints { return c.Endpoints.withDefaults() }

func (c *Client) userAgent() string { return "zdx/" + c.Version }

func (c *Client) pollInterval(seconds uint64) time.Duration {
	unit := c.pollUnit
	if unit == 0 {
		unit = time.Second
	}
	return time.Duration(seconds) * unit
}

// maxBody caps a provider answer; token and device answers are small.
const maxBody = 1 << 20

type call struct {
	method  string
	url     string
	headers [][2]string
	body    []byte
}

// noUserAgent sends no User-Agent header, as reqwest does by default (the
// Claude, Codex, Antigravity, and Grok token calls).
const noUserAgent = ""

// do sends one request and returns the status and the body (capped).
func (c *Client) do(ctx context.Context, r call) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, r.method, r.url, bytes.NewReader(r.body))
	if err != nil {
		return 0, nil, err
	}
	if r.body == nil {
		req.Body = http.NoBody
	}
	req.Header["User-Agent"] = []string{noUserAgent}
	for _, h := range r.headers {
		req.Header.Set(h[0], h[1])
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func form(pairs ...string) []byte {
	v := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		v.Set(pairs[i], pairs[i+1])
	}
	return []byte(v.Encode())
}

func ok(status int) bool { return status >= 200 && status < 300 }

func redirect(status int) bool { return status >= 300 && status < 400 }

// statusError is a failed call: what failed and the HTTP status, plus the
// OAuth `error` code when the answer names one (a fixed word such as
// `invalid_grant`, never a free-text field or a token).
func statusError(what string, status int, body []byte) error {
	msg := fmt.Sprintf("%s (HTTP %d %s)", what, status, http.StatusText(status))
	if code := oauthErrorCode(body); code != "" {
		msg += ": " + code
	}
	return errors.New(msg)
}

func oauthErrorCode(body []byte) string {
	var answer struct {
		Error any `json:"error"`
	}
	if json.Unmarshal(body, &answer) != nil {
		return ""
	}
	code, _ := answer.Error.(string)
	if len(code) == 0 || len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if !(r == '_' || r == '-' || r == '.' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return code
}

// sendError wraps a transport failure. url.Error repeats the URL, which can
// carry a query; only the cause is kept.
func sendError(what string, err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("%s: %w", what, err)
}

// tokenAnswer is a token endpoint's answer.
type tokenAnswer struct {
	AccessToken  *string `json:"access_token"`
	RefreshToken *string `json:"refresh_token"`
	ExpiresIn    *uint64 `json:"expires_in"`
}

// tokenRules are what a provider's token answer must carry.
type tokenRules struct {
	needRefresh bool
	// defaultExpiresIn is used when expires_in is missing; 0 means it is
	// required.
	defaultExpiresIn uint64
}

// parseToken reads a token answer into credentials. A missing refresh
// token keeps fallback (the token just used, for a refresh).
func (c *Client) parseToken(what string, body []byte, rules tokenRules, fallback string) (*Credentials, error) {
	var t tokenAnswer
	if err := json.Unmarshal(body, &t); err != nil {
		return nil, fmt.Errorf("failed to parse %s response", what)
	}
	if t.AccessToken == nil {
		return nil, fmt.Errorf("failed to parse %s response: missing access_token", what)
	}
	refresh := fallback
	if t.RefreshToken != nil && *t.RefreshToken != "" {
		refresh = *t.RefreshToken
	} else if rules.needRefresh {
		return nil, fmt.Errorf("failed to parse %s response: missing refresh_token", what)
	}
	seconds := rules.defaultExpiresIn
	if t.ExpiresIn != nil {
		seconds = *t.ExpiresIn
	} else if seconds == 0 {
		return nil, fmt.Errorf("failed to parse %s response: missing expires_in", what)
	}
	return &Credentials{
		Type:    "oauth",
		Refresh: refresh,
		Access:  *t.AccessToken,
		Expires: expiresAt(c.now(), seconds),
	}, nil
}

func trimmed(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}
