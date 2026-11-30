package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Public OAuth clients (not secrets): each provider's own CLI or IDE
// client, which zdx presents.
const (
	claudeClientID      = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	claudeScopes        = "org:create_api_key user:profile user:inference user:sessions:claude_code"
	codexClientID       = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexScopes         = "openid profile email offline_access"
	codexRedirect       = "http://localhost:1455/auth/callback"
	antigravityClientID = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	// The Antigravity desktop client's secret is public, as for every
	// installed-app Google client.
	antigravityClientSecret = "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"
	antigravityScopes       = "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/userinfo.profile https://www.googleapis.com/auth/cclog https://www.googleapis.com/auth/experimentsandconfigs"
	antigravityRedirect     = "http://localhost:51121/oauth-callback"
	// AntigravityDefaultProject is used when the account names no project.
	AntigravityDefaultProject = "rising-fact-p41fc"
	grokClientID              = "b1a00492-073a-47ea-816f-4c329264a828"
	grokScopes                = "openid profile email offline_access grok-cli:access api:access"
	grokRedirect              = "http://127.0.0.1:56121/callback"
	// grokDefaultExpiresIn is the lifetime assumed when xAI names none.
	grokDefaultExpiresIn = 3600
)

// codexClaim is the JWT claim that holds the ChatGPT account id.
const codexClaim = "https://api.openai.com/auth"

// PKCE is a code verifier and its S256 challenge.
type PKCE struct {
	Verifier  string
	Challenge string
}

// NewPKCE makes a verifier from 32 random bytes.
func NewPKCE() PKCE {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	verifier := base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	return PKCE{Verifier: verifier, Challenge: base64.RawURLEncoding.EncodeToString(sum[:])}
}

// randomHex is n random bytes as hex.
func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// query encodes pairs in order, as form encoding (space as `+`).
func query(pairs ...string) string {
	var b strings.Builder
	for i := 0; i+1 < len(pairs); i += 2 {
		if b.Len() > 0 {
			b.WriteByte('&')
		}
		b.WriteString(url.QueryEscape(pairs[i]) + "=" + url.QueryEscape(pairs[i+1]))
	}
	return b.String()
}

// codeFlow is one authorization-code login with PKCE and a localhost
// callback.
type codeFlow struct {
	provider string
	name     string
	// intro and account are the first and second instruction lines.
	intro, account string
	// port is the callback port; 0 picks a random high port.
	port int
	path string
	// wait is how long the callback is awaited before the paste prompt.
	wait time.Duration
	// redirect is the redirect URI for a callback port.
	redirect func(port int) string
	// authorize is the authorization URL.
	authorize func(e Endpoints, p PKCE, state, redirect string) string
	// exchange trades the code for credentials.
	exchange func(c *Client, ctx context.Context, code, state string, p PKCE, redirect string) (*Credentials, error)
}

var codeFlows = map[string]codeFlow{
	Claude: {
		provider: Claude, name: "Claude CLI",
		intro:   "To log in to Claude CLI with OAuth:",
		account: "Log in to your Anthropic account and authorize access",
		path:    "/callback",
		redirect: func(port int) string {
			return fmt.Sprintf("http://localhost:%d/callback", port)
		},
		authorize: func(e Endpoints, p PKCE, state, redirect string) string {
			return e.ClaudeAuthorize + "?" + query("code", "true", "client_id", claudeClientID,
				"response_type", "code", "redirect_uri", redirect, "scope", claudeScopes,
				"code_challenge", p.Challenge, "code_challenge_method", "S256", "state", state,
				"client", "claude-code")
		},
		exchange: (*Client).exchangeClaude,
	},
	Codex: {
		provider: Codex, name: "OpenAI Codex",
		intro:   "To log in to OpenAI Codex with OAuth:",
		account: "Log in to your OpenAI account and authorize access",
		port:    1455, path: "/auth/callback", wait: time.Minute,
		redirect: func(int) string { return codexRedirect },
		authorize: func(e Endpoints, p PKCE, state, redirect string) string {
			return e.CodexAuthorize + "?" + query("response_type", "code", "client_id", codexClientID,
				"redirect_uri", redirect, "scope", codexScopes, "code_challenge", p.Challenge,
				"code_challenge_method", "S256", "state", state, "id_token_add_organizations", "true",
				"codex_cli_simplified_flow", "true", "originator", "codex_cli_rs")
		},
		exchange: (*Client).exchangeCodex,
	},
	Antigravity: {
		provider: Antigravity, name: "Google Antigravity",
		intro:   "To log in to Google Antigravity with Google OAuth:",
		account: "Log in with your Google account and authorize access",
		port:    51121, path: "/oauth-callback",
		redirect: func(int) string { return antigravityRedirect },
		authorize: func(e Endpoints, p PKCE, state, redirect string) string {
			return e.AntigravityAuthorize + "?" + query("response_type", "code", "client_id", antigravityClientID,
				"redirect_uri", redirect, "scope", antigravityScopes, "code_challenge", p.Challenge,
				"code_challenge_method", "S256", "state", state, "access_type", "offline", "prompt", "consent")
		},
		exchange: (*Client).exchangeAntigravity,
	},
	Grok: {
		provider: Grok, name: "Grok Build",
		intro:   "To log in to Grok Build with your xAI subscription:",
		account: "Log in to your xAI / SuperGrok account and authorize access",
		port:    56121, path: "/callback",
		redirect: func(int) string { return grokRedirect },
		// plan=generic and referrer are attribution tags the desktop flow
		// expects; referrer is free-form.
		authorize: func(e Endpoints, p PKCE, state, redirect string) string {
			return e.GrokAuthorize + "?" + query("response_type", "code", "client_id", grokClientID,
				"redirect_uri", redirect, "scope", grokScopes, "code_challenge", p.Challenge,
				"code_challenge_method", "S256", "state", state, "nonce", randomHex(16),
				"plan", "generic", "referrer", "zdx")
		},
		exchange: (*Client).exchangeGrok,
	},
}

func (c *Client) tokenCall(ctx context.Context, what, endpoint string, body []byte, jsonBody bool, accept bool) ([]byte, error) {
	contentType := "application/x-www-form-urlencoded"
	if jsonBody {
		contentType = "application/json"
	}
	headers := [][2]string{{"Content-Type", contentType}}
	if accept {
		headers = append(headers, [2]string{"Accept", "application/json"})
	}
	status, answer, err := c.do(ctx, call{method: "POST", url: endpoint, headers: headers, body: body})
	if err != nil {
		return nil, sendError("failed to send "+what+" request", err)
	}
	if !ok(status) {
		return nil, statusError(what+" failed", status, answer)
	}
	return answer, nil
}

func (c *Client) exchangeClaude(ctx context.Context, code, state string, p PKCE, redirect string) (*Credentials, error) {
	body, _ := json.Marshal(map[string]string{
		"grant_type": "authorization_code", "client_id": claudeClientID, "code": code,
		"state": state, "redirect_uri": redirect, "code_verifier": p.Verifier,
	})
	answer, err := c.tokenCall(ctx, "Claude CLI token exchange", c.urls().ClaudeToken, body, true, false)
	if err != nil {
		return nil, err
	}
	return c.parseToken("Claude CLI token", answer, tokenRules{needRefresh: true}, "")
}

func (c *Client) refreshClaude(ctx context.Context, refresh string) (*Credentials, error) {
	body, _ := json.Marshal(map[string]string{
		"grant_type": "refresh_token", "client_id": claudeClientID, "refresh_token": refresh,
	})
	answer, err := c.tokenCall(ctx, "Claude CLI token refresh", c.urls().ClaudeToken, body, true, false)
	if err != nil {
		return nil, err
	}
	return c.parseToken("Claude CLI token", answer, tokenRules{}, refresh)
}

func (c *Client) exchangeCodex(ctx context.Context, code, _ string, p PKCE, redirect string) (*Credentials, error) {
	answer, err := c.tokenCall(ctx, "OpenAI Codex token exchange", c.urls().CodexToken, form(
		"grant_type", "authorization_code", "client_id", codexClientID, "code", code,
		"code_verifier", p.Verifier, "redirect_uri", redirect), false, false)
	if err != nil {
		return nil, err
	}
	creds, err := c.parseToken("OpenAI Codex token", answer, tokenRules{needRefresh: true}, "")
	if err != nil {
		return nil, err
	}
	creds.AccountID = CodexAccountID(creds.Access)
	return creds, nil
}

func (c *Client) refreshCodex(ctx context.Context, refresh string) (*Credentials, error) {
	answer, err := c.tokenCall(ctx, "OpenAI Codex token refresh", c.urls().CodexToken, form(
		"grant_type", "refresh_token", "client_id", codexClientID, "refresh_token", refresh), false, false)
	if err != nil {
		return nil, err
	}
	creds, err := c.parseToken("OpenAI Codex token", answer, tokenRules{}, refresh)
	if err != nil {
		return nil, err
	}
	creds.AccountID = CodexAccountID(creds.Access)
	return creds, nil
}

// CodexAccountID reads the ChatGPT account id from an access token (a JWT),
// or nil.
func CodexAccountID(token string) *string {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var claims map[string]json.RawMessage
	if json.Unmarshal(payload, &claims) != nil {
		return nil
	}
	var auth struct {
		ID *string `json:"chatgpt_account_id"`
	}
	if json.Unmarshal(claims[codexClaim], &auth) != nil || auth.ID == nil {
		return nil
	}
	return auth.ID
}

func (c *Client) exchangeAntigravity(ctx context.Context, code, _ string, p PKCE, redirect string) (*Credentials, error) {
	answer, err := c.tokenCall(ctx, "Antigravity token exchange", c.urls().AntigravityToken, form(
		"grant_type", "authorization_code", "client_id", antigravityClientID,
		"client_secret", antigravityClientSecret, "code", code, "code_verifier", p.Verifier,
		"redirect_uri", redirect), false, false)
	if err != nil {
		return nil, err
	}
	return c.parseToken("Antigravity token", answer, tokenRules{}, "")
}

func (c *Client) refreshAntigravity(ctx context.Context, refresh string) (*Credentials, error) {
	answer, err := c.tokenCall(ctx, "Antigravity token refresh", c.urls().AntigravityToken, form(
		"grant_type", "refresh_token", "client_id", antigravityClientID,
		"client_secret", antigravityClientSecret, "refresh_token", refresh), false, false)
	if err != nil {
		return nil, err
	}
	return c.parseToken("Antigravity token", answer, tokenRules{}, refresh)
}

// DiscoverAntigravityProject asks Cloud Code Assist for the account's
// project, host by host; AntigravityDefaultProject when none names one.
func (c *Client) DiscoverAntigravityProject(ctx context.Context, access string) string {
	metadata := `{"ideType":"IDE_UNSPECIFIED","platform":"PLATFORM_UNSPECIFIED","pluginType":"GEMINI"}`
	for _, host := range c.urls().AntigravityCodeAssist {
		status, body, err := c.do(ctx, call{method: "POST", url: host + "/v1internal:loadCodeAssist", headers: [][2]string{
			{"Authorization", "Bearer " + access},
			{"Content-Type", "application/json"},
			{"User-Agent", "google-api-nodejs-client/9.15.1"},
			{"X-Goog-Api-Client", "google-cloud-sdk vscode_cloudshelleditor/0.1"},
			{"Client-Metadata", metadata},
		}, body: []byte(`{"metadata":` + metadata + `}`)})
		if err != nil || !ok(status) {
			continue
		}
		var answer struct {
			Project json.RawMessage `json:"cloudaicompanionProject"`
		}
		if json.Unmarshal(body, &answer) != nil {
			continue
		}
		var id string
		if json.Unmarshal(answer.Project, &id) == nil {
			return id
		}
		var object struct {
			ID *string `json:"id"`
		}
		if json.Unmarshal(answer.Project, &object) == nil && object.ID != nil {
			return *object.ID
		}
	}
	return AntigravityDefaultProject
}

func (c *Client) exchangeGrok(ctx context.Context, code, _ string, p PKCE, redirect string) (*Credentials, error) {
	answer, err := c.tokenCall(ctx, "Grok Build token exchange", c.urls().GrokToken, form(
		"grant_type", "authorization_code", "client_id", grokClientID, "code", code,
		"code_verifier", p.Verifier, "redirect_uri", redirect), false, true)
	if err != nil {
		return nil, err
	}
	return c.parseToken("Grok Build token", answer, tokenRules{defaultExpiresIn: grokDefaultExpiresIn}, "")
}

func (c *Client) refreshGrok(ctx context.Context, refresh string) (*Credentials, error) {
	answer, err := c.tokenCall(ctx, "Grok Build token refresh", c.urls().GrokToken, form(
		"grant_type", "refresh_token", "client_id", grokClientID, "refresh_token", refresh), false, true)
	if err != nil {
		return nil, err
	}
	return c.parseToken("Grok Build token", answer, tokenRules{defaultExpiresIn: grokDefaultExpiresIn}, refresh)
}

// ParseAuthorizationInput reads a pasted code: a redirect URL, `code#state`,
// a `code=...&state=...` query, or the bare code. Empty code is "".
func ParseAuthorizationInput(input string) (code, state string) {
	value := strings.TrimSpace(input)
	if value == "" {
		return "", ""
	}
	if u, err := url.Parse(value); err == nil && u.Scheme != "" && u.Host != "" {
		q := u.Query()
		return q.Get("code"), q.Get("state")
	}
	if code, state, found := strings.Cut(value, "#"); found {
		return code, state
	}
	if strings.Contains(value, "code=") {
		q, _ := url.ParseQuery(value)
		return q.Get("code"), q.Get("state")
	}
	return value, ""
}
