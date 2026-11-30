package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Muse Code (Meta subscription) uses RFC 8628 device authorization: Meta
// exposes no redirect client. Two credentials come out of it: Refresh is
// the Meta identity token, Access the Model API key minted from it at
// MuseKeyURL. Meta publishes no lifetime for a key, and its mint endpoint is
// rate-limited, so a key is stored with NoExpiry and re-minted only when
// Meta rejects it (Remint).
//
// Unsupported by Meta: the docs say a subscription only works through the
// Muse Code CLI, and whether a key minted here bills to the subscription is
// not established. The protocol follows the MIT-licensed oh-my-pi
// (`packages/ai/src/registry/oauth/muse-code.ts`).

// museClientID is the published Muse Code CLI client.
const museClientID = "1031625952748946"

const (
	deviceCodeGrant = "urn:ietf:params:oauth:grant-type:device_code"
	museAPIVersion  = "1.0.0"
)

// Device-code defaults when the server leaves a value out, and the extra
// wait on `slow_down`.
const (
	defaultPollSeconds    = 5
	defaultDeviceLifetime = 900
	slowDownSeconds       = 5
)

// Device is a pending device authorization the user approves in a browser.
type Device struct {
	DeviceCode      string
	UserCode        string
	VerificationURI string
	// CompleteURI is the URI with the code filled in, when the server gives
	// one.
	CompleteURI string
	Interval    uint64
	ExpiresIn   uint64
}

// DisplayURI is the URI to show: the filled-in one when there is one.
func (d *Device) DisplayURI() string {
	if d.CompleteURI != "" {
		return d.CompleteURI
	}
	return d.VerificationURI
}

type deviceAnswer struct {
	DeviceCode      *string `json:"device_code"`
	UserCode        *string `json:"user_code"`
	VerificationURI *string `json:"verification_uri"`
	CompleteURI     *string `json:"verification_uri_complete"`
	Interval        *uint64 `json:"interval"`
	ExpiresIn       *uint64 `json:"expires_in"`
}

func parseDevice(what string, body []byte) (*Device, error) {
	var a deviceAnswer
	if json.Unmarshal(body, &a) != nil || a.DeviceCode == nil || a.UserCode == nil || a.VerificationURI == nil {
		return nil, fmt.Errorf("failed to parse the %s response", what)
	}
	d := &Device{DeviceCode: *a.DeviceCode, UserCode: *a.UserCode, VerificationURI: *a.VerificationURI,
		Interval: defaultPollSeconds, ExpiresIn: defaultDeviceLifetime}
	if a.CompleteURI != nil {
		d.CompleteURI = *a.CompleteURI
	}
	if a.Interval != nil && *a.Interval > 0 {
		d.Interval = *a.Interval
	}
	if a.ExpiresIn != nil && *a.ExpiresIn > 0 {
		d.ExpiresIn = *a.ExpiresIn
	}
	return d, nil
}

// redirectHint explains a redirect: Meta turns away a client it does not
// accept with a redirect to an "unsupported browser" page.
func redirectHint(status int) string {
	if redirect(status) {
		return "; the request was redirected away from the API, which usually means Meta rejected the client"
	}
	return ""
}

func (c *Client) museHeaders() [][2]string {
	return [][2]string{
		{"Content-Type", "application/x-www-form-urlencoded"},
		{"Accept", "application/json"},
		{"User-Agent", c.userAgent()},
	}
}

// StartMuseDevice starts a Muse Code device authorization.
func (c *Client) StartMuseDevice(ctx context.Context) (*Device, error) {
	status, body, err := c.do(ctx, call{method: "POST", url: c.urls().MuseDevice,
		headers: c.museHeaders(), body: form("client_id", museClientID)})
	if err != nil {
		return nil, sendError("failed to start Muse Code device authorization", err)
	}
	if !ok(status) {
		return nil, fmt.Errorf("Muse Code device authorization failed (HTTP %d)%s", status, redirectHint(status))
	}
	return parseDevice("Muse Code device authorization", body)
}

// pollAnswer is one device-token answer.
type pollAnswer struct {
	AccessToken      *string `json:"access_token"`
	Error            *string `json:"error"`
	ErrorDescription *string `json:"error_description"`
	Interval         *uint64 `json:"interval"`
}

// devicePoll is one provider's device-token poll.
type devicePoll struct {
	who string // "Muse Code" or "GitHub"
	// send posts one poll; the status is 0 when it could not be sent.
	send func(ctx context.Context) (int, []byte, error)
	// redirectFails ends the login on a redirect (Meta), else it is read as
	// an empty answer.
	redirectFails bool
	// serverInterval takes `interval` from a slow_down answer (GitHub).
	serverInterval bool
	// emptyFails ends the login on a success with no token (Meta), else it
	// polls again.
	emptyFails bool
	expired    string
}

// poll waits for the user. Waits and each request are bounded by the time
// left on the code, so the loop never outlives the deadline shown to the
// user, and never accepts a token that arrives after the code expired. A
// dropped poll is transient: the next tick retries it.
func (c *Client) poll(ctx context.Context, d *Device, p devicePoll) (string, error) {
	interval := c.pollInterval(d.Interval)
	deadline := time.Now().Add(c.pollInterval(d.ExpiresIn))
	timedOut := fmt.Errorf("%s login timed out waiting for approval", p.who)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			return "", timedOut
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(min(interval, left)):
		}
		left = time.Until(deadline)
		if left <= 0 {
			return "", timedOut
		}
		callCtx, cancel := context.WithTimeout(ctx, left)
		status, body, err := p.send(callCtx)
		cancel()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if time.Until(deadline) <= 0 {
			return "", timedOut
		}
		if err != nil {
			continue
		}
		if redirect(status) && p.redirectFails {
			return "", fmt.Errorf("%s login failed (HTTP %d)%s", p.who, status, redirectHint(status))
		}
		// Pending approval comes with an error status, so the answer is read
		// whatever the status.
		var a pollAnswer
		_ = json.Unmarshal(body, &a)
		code := ""
		if a.Error != nil {
			code = *a.Error
		}
		switch code {
		case "":
			if a.AccessToken != nil && *a.AccessToken != "" {
				return *a.AccessToken, nil
			}
			if p.emptyFails {
				return "", fmt.Errorf("%s login returned no access token", p.who)
			}
		case "authorization_pending":
		case "slow_down":
			if p.serverInterval && a.Interval != nil && *a.Interval > 0 {
				interval = c.pollInterval(*a.Interval)
			} else {
				interval += c.pollInterval(slowDownSeconds)
			}
		case "access_denied":
			return "", fmt.Errorf("%s login was denied", p.who)
		case "expired_token":
			return "", errors.New(p.expired)
		default:
			if desc := trimmed(a.ErrorDescription); desc != "" {
				return "", fmt.Errorf("%s login failed: %s (%s)", p.who, code, oneLine(desc, 200))
			}
			return "", fmt.Errorf("%s login failed: %s", p.who, oneLine(code, 64))
		}
	}
}

// oneLine collapses whitespace and cuts s to max bytes.
func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > max {
		s = strings.ToValidUTF8(s[:max], "") + "..."
	}
	return s
}

// PollMuseDevice waits for approval and returns the Meta identity token.
func (c *Client) PollMuseDevice(ctx context.Context, d *Device) (string, error) {
	return c.poll(ctx, d, devicePoll{
		who: "Muse Code",
		send: func(ctx context.Context) (int, []byte, error) {
			return c.do(ctx, call{method: "POST", url: c.urls().MuseDeviceToken, headers: c.museHeaders(),
				body: form("grant_type", deviceCodeGrant, "client_id", museClientID, "device_code", d.DeviceCode)})
		},
		redirectFails: true,
		emptyFails:    true,
		expired:       "Muse Code login request expired",
	})
}

// MuseKey is the answer of the Muse Code key endpoint. Meta does not
// document it; the fields follow oh-my-pi. Every field is optional.
type MuseKey struct {
	APIKey                  *string `json:"api_key"`
	IsSubsActive            *bool   `json:"is_subs_active"`
	RequirePayment          *bool   `json:"require_payment"`
	ActionURL               *string `json:"action_url"`
	RequirePaymentActionURL *string `json:"require_payment_action_url"`
	UserEmail               *string `json:"user_email"`
	UserID                  *string `json:"user_id"`
	SubsTierName            *string `json:"subs_tier_name"`
}

// RequestMuseKey calls the key endpoint with an identity token. onboard
// marks an interactive login; it is not a billing switch.
func (c *Client) RequestMuseKey(ctx context.Context, identity string, onboard bool) (*MuseKey, error) {
	body := "{}"
	if onboard {
		body = `{"onboard":true}`
	}
	status, answer, err := c.do(ctx, call{method: "POST", url: c.urls().MuseKey, headers: [][2]string{
		{"Authorization", "Bearer " + identity},
		{"Content-Type", "application/json"},
		{"Accept", "application/json"},
		{"x-api-version", museAPIVersion},
		{"User-Agent", c.userAgent()},
	}, body: []byte(body)})
	if err != nil {
		return nil, sendError("failed to call the Muse Code key endpoint", err)
	}
	if status == 401 || status == 403 {
		return nil, fmt.Errorf("Muse Code session expired (HTTP %d); run `zdx login --muse-code` again", status)
	}
	if !ok(status) {
		return nil, fmt.Errorf("Muse Code key request failed (HTTP %d)", status)
	}
	var key MuseKey
	if err := json.Unmarshal(answer, &key); err != nil {
		return nil, errors.New("failed to parse the Muse Code key response")
	}
	return &key, nil
}

// Credentials turns a key answer into credentials, refusing an inactive
// subscription or an answer without a key.
func (k *MuseKey) Credentials(identity string) (*Credentials, error) {
	if k.IsSubsActive != nil && !*k.IsSubsActive {
		return nil, errors.New("Muse Code subscription is inactive for this account")
	}
	key := trimmed(k.APIKey)
	if key == "" {
		action := trimmed(k.ActionURL)
		if action == "" {
			action = trimmed(k.RequirePaymentActionURL)
		}
		switch {
		case action != "":
			return nil, errors.New("A Muse Code subscription is required: " + action)
		case k.RequirePayment != nil && *k.RequirePayment:
			return nil, errors.New("A Muse Code subscription is required for this account")
		}
		return nil, errors.New("Meta did not issue a Muse Code API key")
	}
	creds := &Credentials{Type: "oauth", Refresh: identity, Access: key, Expires: NoExpiry}
	if id := trimmed(k.UserID); id != "" {
		creds.AccountID = &id
	} else if email := strings.ToLower(trimmed(k.UserEmail)); email != "" {
		creds.AccountID = &email
	}
	return creds, nil
}

func (c *Client) remintMuse(ctx context.Context, identity string) (*Credentials, error) {
	key, err := c.RequestMuseKey(ctx, identity, false)
	if err != nil {
		return nil, err
	}
	return key.Credentials(identity)
}
