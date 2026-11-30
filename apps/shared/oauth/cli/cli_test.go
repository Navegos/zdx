package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tallesborges/zdx/apps/shared/oauth"
	"github.com/tallesborges/zdx/apps/shared/sandbox"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

type result struct {
	code           int
	stdout, stderr string
}

func runWith(t *testing.T, c oauth.Client, stdin string, args ...string) result {
	t.Helper()
	var stdout, stderr strings.Builder
	code := run(context.Background(), args, environment{
		client: c, stdin: strings.NewReader(stdin), stdout: &stdout, stderr: &stderr,
	})
	return result{code, stdout.String(), stderr.String()}
}

func TestHelperRefreshRepliesWithoutTheRefreshToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"access_token":"new-access","refresh_token":"rotated-SECRET","expires_in":3600}`))
	}))
	defer srv.Close()
	home := t.TempDir()
	c := oauth.Client{Store: oauth.Store{Home: home}, Endpoints: oauth.Endpoints{ClaudeToken: srv.URL}}
	if err := c.Store.Save(&oauth.Cache{Entries: map[string]*oauth.Credentials{
		"claude-cli@work": {Type: "oauth", Refresh: "r", Access: "old", Expires: 1, AccountID: nil},
	}}); err != nil {
		t.Fatal(err)
	}
	r := runWith(t, c, `{"protocol":1,"op":"refresh","provider":"claude-cli","account":"work","zdx_version":"1.0.0"}`, "helper")
	if r.code != 0 || strings.Contains(r.stdout, "SECRET") || strings.Contains(r.stdout, "refresh") {
		t.Fatalf("reply = %+v", r)
	}
	var reply struct {
		Protocol    int
		Credentials struct {
			Access    string
			Expires   uint64
			AccountID *string `json:"account_id"`
		}
	}
	if err := json.Unmarshal([]byte(r.stdout), &reply); err != nil || reply.Protocol != 1 || reply.Credentials.Access != "new-access" || reply.Credentials.Expires < 2 {
		t.Errorf("reply = %s (%v)", r.stdout, err)
	}
	stored, _ := c.Store.Load()
	if stored.Get("claude-cli@work").Refresh != "rotated-SECRET" {
		t.Error("rotated refresh token not stored")
	}
}

func TestHelperErrors(t *testing.T) {
	c := oauth.Client{Store: oauth.Store{Home: t.TempDir()}}
	for name, tc := range map[string]struct {
		stdin string
		code  int
		want  string
	}{
		"not logged in":  {`{"protocol":1,"op":"refresh","provider":"grok-build","account":null}`, 0, `"code":"not_logged_in"`},
		"bad json":       {`{`, 2, `"code":"invalid"`},
		"other protocol": {`{"protocol":2,"op":"refresh","provider":"grok-build"}`, 2, `"code":"invalid"`},
		"no refresh":     {`{"protocol":1,"op":"refresh","provider":"muse-code"}`, 2, `"code":"invalid"`},
		"remint no key":  {`{"protocol":1,"op":"remint","provider":"muse-code"}`, 2, `"code":"invalid"`},
		"unknown op":     {`{"protocol":1,"op":"login","provider":"grok-build"}`, 2, `"code":"invalid"`},
	} {
		r := runWith(t, c, tc.stdin, "helper")
		if r.code != tc.code || !strings.Contains(r.stdout, tc.want) || !strings.Contains(r.stdout, `"protocol":1`) {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

func TestLoginAndLogoutCommands(t *testing.T) {
	home := t.TempDir()
	c := oauth.Client{Store: oauth.Store{Home: home}}
	r := runWith(t, c, "", "--root", home, "logout", "--provider", "anthropic")
	if r.code != 0 || !strings.Contains(r.stdout, "Anthropic uses API keys.") {
		t.Errorf("anthropic = %+v", r)
	}
	r = runWith(t, c, "", "--root", home, "--zdx-version", "1.0.0", "login", "--provider", "claude-cli", "--account", "we:ird")
	if r.code != 1 || !strings.Contains(r.stderr, "cannot contain") {
		t.Errorf("account = %+v", r)
	}
	r = runWith(t, c, "", "login", "--provider", "nope")
	if r.code != 1 || !strings.Contains(r.stderr, "unknown provider") {
		t.Errorf("provider = %+v", r)
	}
	r = runWith(t, c, "", "login")
	if r.code != 2 {
		t.Errorf("no provider = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(home, oauth.CacheFile)); !os.IsNotExist(err) {
		t.Error("store written")
	}
}
