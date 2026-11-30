// Package cli is `zdx-go quota`. It prints the live subscription quota of every stored
// provider account: the reader `zdx quota [--json]` runs in its own place.
// It reads credentials through package quota, which renews an expiring
// access token through package oauth, and never runs zdx.
//
// Usage: zdx-go quota [--root ROOT] [--zdx-version VERSION] [--json]
//
// The ZDX home is $ZDX_HOME, else ~/.zdx. --root is accepted because every
// zdx-go command `zdx` runs gets it; quotas do not depend on it. The version is
// the zdx version for the providers' `zdx/<version>` user agent: `zdx`
// passes its own; without the flag it is the build-time version.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tallesborges/zdx/apps/shared/quota"
	"github.com/tallesborges/zdx/apps/shared/version"
)

const usage = `usage: zdx quota [--json]

Show the live subscription quota (session and weekly limits) of every
stored OAuth provider account.

  --json   Emit machine-readable JSON instead of a text summary`

// Main runs `zdx-go quota ARGS` and returns the exit code.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, args, os.Stdout, os.Stderr, quota.Options{})
}

// run is the command with its inputs explicit. base carries test overrides
// (home, environment, HTTP, endpoints); the version comes from the flags.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, base quota.Options) int {
	fs := flag.NewFlagSet("zdx-go quota", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.String("root", "", "project root (accepted from zdx; unused)")
	zdxVersion := fs.String("zdx-version", "", "zdx version for the provider user agent (default: the build-time version)")
	asJSON := fs.Bool("json", false, "emit machine-readable JSON instead of a text summary")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(stdout, usage)
		return 0
	} else if err != nil {
		fmt.Fprintf(stderr, "zdx-go quota: %v\n%s\n", err, usage)
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "zdx-go quota: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	v, err := version.Resolve(*zdxVersion)
	if err != nil {
		fmt.Fprintln(stderr, "zdx-go quota:", err)
		return 1
	}
	opts := base
	opts.Version = v
	snapshot, err := quota.Fetch(ctx, opts)
	if err != nil {
		fmt.Fprintln(stderr, "zdx-go quota:", err)
		return 1
	}
	if *asJSON {
		if _, err := stdout.Write(quota.CLIJSON(snapshot)); err != nil {
			return 1
		}
		return 0
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	if _, err := io.WriteString(stdout, quota.CLIText(snapshot, now())); err != nil {
		return 1
	}
	return 0
}
