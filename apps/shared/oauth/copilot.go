package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
)

// GitHub Copilot follows Pi (badlogic/pi-mono,
// `packages/ai/src/auth/oauth/github-copilot.ts`): a GitHub device flow with
// VS Code Copilot Chat's OAuth client, then an exchange of the GitHub token
// for a short-lived Copilot API token. Refresh holds the GitHub token (no
// expiry; only a new login replaces it), Access the Copilot token (expires
// within the hour; stored minus 5 minutes and exchanged again from the
// GitHub token).
//
// This presents VS Code's identity, which GitHub does not authorize for
// third-party clients. github.com only.

const (
	copilotClientID = "Iv1.b507a08c87ecfe98"
	copilotScope    = "read:user"
	// copilotAPIVersion is the API version for the models catalog and
	// policy calls.
	copilotAPIVersion = "2026-06-01"
)

// VS Code Copilot Chat identity, sent on every Copilot call. Keep it in step
// with crates/zdx-providers/src/github_copilot.rs, which sends it on model
// requests.
const (
	CopilotUserAgent           = "GitHubCopilotChat/0.35.0"
	CopilotEditorVersion       = "vscode/1.107.0"
	CopilotEditorPluginVersion = "copilot-chat/0.35.0"
	CopilotIntegrationID       = "vscode-chat"
)

// CopilotDefaultAPI is the API host when the Copilot token names none.
const CopilotDefaultAPI = "https://api.individual.githubcopilot.com"

func copilotIdentity() [][2]string {
	return [][2]string{
		{"User-Agent", CopilotUserAgent},
		{"Editor-Version", CopilotEditorVersion},
		{"Editor-Plugin-Version", CopilotEditorPluginVersion},
		{"Copilot-Integration-Id", CopilotIntegrationID},
	}
}

// CopilotAPI is the account's API host, read from the Copilot token: a
// `;`-separated list whose `proxy-ep=proxy.X` names host `api.X`.
func CopilotAPI(token string) (string, bool) {
	for _, field := range strings.Split(token, ";") {
		host, found := strings.CutPrefix(strings.TrimSpace(field), "proxy-ep=")
		if !found {
			continue
		}
		host = strings.TrimSpace(host)
		if host == "" || strings.ContainsAny(host, "/: ") {
			return "", false
		}
		if rest, found := strings.CutPrefix(host, "proxy."); found {
			host = "api." + rest
		}
		return "https://" + host, true
	}
	return "", false
}

// StartCopilotDevice starts the GitHub device flow.
func (c *Client) StartCopilotDevice(ctx context.Context) (*Device, error) {
	status, body, err := c.do(ctx, call{method: "POST", url: c.urls().CopilotDevice, headers: [][2]string{
		{"Content-Type", "application/x-www-form-urlencoded"},
		{"Accept", "application/json"},
		{"User-Agent", CopilotUserAgent},
	}, body: form("client_id", copilotClientID, "scope", copilotScope)})
	if err != nil {
		return nil, sendError("failed to start the GitHub device flow", err)
	}
	if !ok(status) {
		return nil, fmt.Errorf("GitHub device flow failed to start (HTTP %d)", status)
	}
	return parseDevice("GitHub device code", body)
}

// PollCopilotDevice waits for approval and returns the GitHub OAuth token.
func (c *Client) PollCopilotDevice(ctx context.Context, d *Device) (string, error) {
	return c.poll(ctx, d, devicePoll{
		who: "GitHub",
		send: func(ctx context.Context) (int, []byte, error) {
			return c.do(ctx, call{method: "POST", url: c.urls().CopilotAccessToken, headers: [][2]string{
				{"Content-Type", "application/x-www-form-urlencoded"},
				{"Accept", "application/json"},
				{"User-Agent", CopilotUserAgent},
			}, body: form("client_id", copilotClientID, "device_code", d.DeviceCode, "grant_type", deviceCodeGrant)})
		},
		serverInterval: true,
		expired:        "GitHub login code expired",
	})
}

// ExchangeCopilot trades the GitHub token for a Copilot token.
func (c *Client) ExchangeCopilot(ctx context.Context, github string) (*Credentials, error) {
	headers := append([][2]string{{"Accept", "application/json"}, {"Authorization", "Bearer " + github}}, copilotIdentity()...)
	status, body, err := c.do(ctx, call{method: "GET", url: c.urls().CopilotToken, headers: headers})
	if err != nil {
		return nil, sendError("failed to request a GitHub Copilot token", err)
	}
	if status == 401 {
		return nil, errors.New("GitHub rejected the stored token (HTTP 401); run `zdx login --github-copilot` again")
	}
	if !ok(status) {
		return nil, fmt.Errorf("GitHub Copilot token exchange failed (HTTP %d). Check that this GitHub account has a Copilot subscription.", status)
	}
	var answer struct {
		Token     *string `json:"token"`
		ExpiresAt *uint64 `json:"expires_at"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.Token == nil || answer.ExpiresAt == nil {
		return nil, errors.New("failed to parse the GitHub Copilot token response")
	}
	return copilotCredentials(github, *answer.Token, *answer.ExpiresAt), nil
}

func copilotCredentials(github, token string, expiresAtSecs uint64) *Credentials {
	expires := uint64(0)
	margin := uint64(expiryMargin.Milliseconds())
	if expiresAtSecs <= NoExpiry/1000 {
		if ms := expiresAtSecs * 1000; ms > margin {
			expires = ms - margin
		}
	} else {
		expires = NoExpiry - margin
	}
	return &Credentials{Type: "oauth", Refresh: github, Access: token, Expires: expires}
}

// CopilotModels are the account's chat models after login.
type CopilotModels struct {
	// Available are the models the account can use with tools, sorted.
	Available []string
	// Enabled are the models whose policy this login accepted.
	Enabled []string
}

// EnableCopilotModels lists the account's models and accepts the policy of
// every picker model still `unconfigured`: Copilot refuses some models
// (Claude, Grok) until then, which VS Code does in its model picker.
func (c *Client) EnableCopilotModels(ctx context.Context, token string) (*CopilotModels, error) {
	base := c.urls().CopilotAPI
	if base == "" {
		var found bool
		if base, found = CopilotAPI(token); !found {
			base = CopilotDefaultAPI
		}
	}
	headers := append([][2]string{
		{"Accept", "application/json"},
		{"Authorization", "Bearer " + token},
		{"X-GitHub-Api-Version", copilotAPIVersion},
	}, copilotIdentity()...)
	status, body, err := c.do(ctx, call{method: "GET", url: base + "/models", headers: headers})
	if err != nil {
		return nil, sendError("failed to list GitHub Copilot models", err)
	}
	if !ok(status) {
		return nil, fmt.Errorf("listing GitHub Copilot models failed (HTTP %d)", status)
	}
	var answer struct {
		Data []struct {
			ID     string `json:"id"`
			Picker bool   `json:"model_picker_enabled"`
			Policy *struct {
				State *string `json:"state"`
			} `json:"policy"`
			Capable *struct {
				Supports *struct {
					ToolCalls *bool `json:"tool_calls"`
				} `json:"supports"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return nil, errors.New("failed to parse the GitHub Copilot model list")
	}
	models := &CopilotModels{}
	for _, m := range answer.Data {
		if m.Capable != nil && m.Capable.Supports != nil && m.Capable.Supports.ToolCalls != nil && !*m.Capable.Supports.ToolCalls {
			continue
		}
		state := ""
		if m.Policy != nil && m.Policy.State != nil {
			state = *m.Policy.State
		}
		switch {
		case state == "disabled" || !m.Picker:
		case state == "unconfigured":
			policy := append([][2]string{
				{"Content-Type", "application/json"},
				{"Authorization", "Bearer " + token},
				{"Openai-Intent", "chat-policy"},
				{"X-Interaction-Type", "chat-policy"},
			}, copilotIdentity()...)
			status, _, err := c.do(ctx, call{method: "POST", url: base + "/models/" + url.PathEscape(m.ID) + "/policy",
				headers: policy, body: []byte(`{"state":"enabled"}`)})
			if err == nil && ok(status) {
				models.Enabled = append(models.Enabled, m.ID)
				models.Available = append(models.Available, m.ID)
			}
		default:
			models.Available = append(models.Available, m.ID)
		}
	}
	sort.Strings(models.Available)
	sort.Strings(models.Enabled)
	return models, nil
}
