// Package cli is `zdx-go auth`: provider logins and the OAuth helper Rust
// runs. `zdx login` and `zdx logout` exec `login` and `logout` in their own
// place; the model clients (crates/zdx-providers/src/oauth.rs) run `helper`
// when a stored access token has expired or Meta rejected a Muse Code key.
//
// Usage:
//
//	zdx-go auth [--root ROOT] [--zdx-version V] login --provider P [--account NAME]
//	zdx-go auth [--root ROOT] logout --provider P [--account NAME]
//	zdx-go auth helper < REQUEST.json
//
// The store is $ZDX_HOME/oauth.json (else ~/.zdx). A browser opens unless
// ZDX_NO_BROWSER is set.
//
// helper reads one JSON request on stdin, so no secret is on the command
// line, and writes one JSON reply on stdout:
//
//	{"protocol":1,"op":"refresh","provider":P,"account":NAME|null,"zdx_version":V}
//	{"protocol":1,"op":"remint","provider":"muse-code","account":NAME|null,"rejected":KEY,"zdx_version":V}
//
// A reply is {"protocol":1,"credentials":{"access":...,"expires":...,"account_id":...}}
// (never the refresh token), or {"protocol":1,"error":{"code":C,"message":M}}
// with code `not_logged_in` or `failed` (exit 0), or `invalid` for a request
// that cannot be read (exit 2).
package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/tallesborges/zdx/apps/shared/oauth"
	"github.com/tallesborges/zdx/apps/shared/version"
)

// Protocol is the helper's request and reply version. Rust refuses a reply
// of another version, so a helper from another build fails clearly.
const Protocol = 1

const usage = `usage: zdx-go auth [--root ROOT] [--zdx-version V] login --provider P [--account NAME]
       zdx-go auth [--root ROOT] logout --provider P [--account NAME]
       zdx-go auth helper < REQUEST.json

Providers: anthropic, claude-cli, openai-codex, google-antigravity,
grok-build, muse-code, github-copilot. Run login and logout through
zdx login and zdx logout.`

// Main runs `zdx-go auth ARGS` and returns the exit code.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	home, err := oauth.ResolveHome(os.LookupEnv)
	if err != nil {
		fmt.Fprintln(os.Stderr, "zdx-go auth:", err)
		return 1
	}
	env := environment{
		client: oauth.Client{Store: oauth.Store{Home: home}},
		stdin:  os.Stdin, stdout: os.Stdout, stderr: os.Stderr,
		interactive: isTerminal(os.Stdin),
	}
	if _, set := os.LookupEnv("ZDX_NO_BROWSER"); !set {
		env.browser = openBrowser
	}
	return run(ctx, args, env)
}

// environment is the command's inputs, explicit for tests.
type environment struct {
	client         oauth.Client
	stdin          io.Reader
	stdout, stderr io.Writer
	interactive    bool
	browser        func(string)
}

func run(ctx context.Context, args []string, env environment) int {
	fs := flag.NewFlagSet("zdx-go auth", flag.ContinueOnError)
	fs.SetOutput(env.stderr)
	fs.Usage = func() { fmt.Fprintln(env.stderr, usage) }
	fs.String("root", "", "project root (accepted from zdx; unused)")
	zdxVersion := fs.String("zdx-version", "", "zdx version for the provider user agent (default: the build-time version)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(env.stderr, usage)
		return 2
	}
	command, rest := fs.Arg(0), fs.Args()[1:]
	if command == "helper" {
		return helper(ctx, env, rest)
	}
	if command != "login" && command != "logout" {
		fmt.Fprintf(env.stderr, "zdx-go auth: unknown command %q\n%s\n", command, usage)
		return 2
	}
	sub := flag.NewFlagSet("zdx-go auth "+command, flag.ContinueOnError)
	sub.SetOutput(env.stderr)
	provider := sub.String("provider", "", "provider key")
	account := sub.String("account", "", "named account (default: the default account)")
	if err := sub.Parse(rest); err != nil {
		return 2
	}
	if sub.NArg() > 0 || *provider == "" {
		fmt.Fprintln(env.stderr, usage)
		return 2
	}
	if v, err := version.Resolve(*zdxVersion); err == nil {
		env.client.Version = v
	}
	if command == "logout" {
		err := env.client.Logout(ctx, env.stdout, *provider, *account)
		return report(env, err)
	}
	if *provider == oauth.MuseCode && env.client.Version == "" {
		fmt.Fprintln(env.stderr, "Error:", version.ErrUnknown)
		return 1
	}
	terminal := oauth.Terminal{
		In: bufio.NewReader(env.stdin), Out: env.stdout,
		Interactive: env.interactive, OpenBrowser: env.browser,
	}
	return report(env, env.client.Login(ctx, terminal, *provider, *account))
}

func report(env environment, err error) int {
	if err == nil {
		return 0
	}
	fmt.Fprintln(env.stderr, "Error:", err)
	return 1
}

type request struct {
	Protocol   int     `json:"protocol"`
	Op         string  `json:"op"`
	Provider   string  `json:"provider"`
	Account    *string `json:"account"`
	Rejected   string  `json:"rejected"`
	ZdxVersion string  `json:"zdx_version"`
}

type replyCredentials struct {
	Access    string  `json:"access"`
	Expires   uint64  `json:"expires"`
	AccountID *string `json:"account_id"`
}

type replyError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type reply struct {
	Protocol    int               `json:"protocol"`
	Credentials *replyCredentials `json:"credentials,omitempty"`
	Error       *replyError       `json:"error,omitempty"`
}

func helper(ctx context.Context, env environment, args []string) int {
	if len(args) > 0 {
		fmt.Fprintln(env.stderr, usage)
		return 2
	}
	write := func(r reply) {
		r.Protocol = Protocol
		_ = json.NewEncoder(env.stdout).Encode(r)
	}
	fail := func(code, message string) { write(reply{Error: &replyError{Code: code, Message: message}}) }
	var req request
	if err := json.NewDecoder(io.LimitReader(env.stdin, 1<<20)).Decode(&req); err != nil {
		fail("invalid", "read the request: not valid JSON")
		return 2
	}
	if req.Protocol != Protocol {
		fail("invalid", fmt.Sprintf("protocol %d is not supported (this helper speaks %d)", req.Protocol, Protocol))
		return 2
	}
	account := ""
	if req.Account != nil {
		account = *req.Account
	}
	key := oauth.Key(req.Provider, account)
	client := env.client
	client.Version = req.ZdxVersion
	var creds *oauth.Credentials
	var err error
	switch req.Op {
	case "refresh":
		if !oauth.Refreshable(req.Provider) {
			fail("invalid", fmt.Sprintf("%q has no token refresh", req.Provider))
			return 2
		}
		creds, err = client.Refresh(ctx, key, 0)
	case "remint":
		if req.Provider != oauth.MuseCode || req.Rejected == "" {
			fail("invalid", "remint needs provider muse-code and the rejected key")
			return 2
		}
		creds, err = client.Remint(ctx, key, req.Rejected)
	default:
		fail("invalid", fmt.Sprintf("unknown op %q", req.Op))
		return 2
	}
	switch {
	case errors.Is(err, oauth.ErrNotLoggedIn):
		fail("not_logged_in", err.Error())
	case err != nil:
		fail("failed", err.Error())
	default:
		write(reply{Credentials: &replyCredentials{Access: creds.Access, Expires: creds.Expires, AccountID: creds.AccountID}})
	}
	return 0
}

// openBrowser opens url with the system opener, best effort, without
// waiting for it.
func openBrowser(url string) {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	cmd := exec.Command(name, url)
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}
