// Package cli is `zdx-go coordinator`, an opt-in first slice of a Go
// engine coordinator (package coordinator). Nothing in zdx execs it, and it
// changes no running service.
//
// Usage:
//
//	zdx-go coordinator [--root ROOT] turn --thread ID [--runner PATH] [--client service|chat|acp] -p TEXT
//	zdx-go coordinator [--root ROOT] turn --retry INPUT [--runner PATH] [--accept-ambiguous]
//	zdx-go coordinator inputs
//
// The ZDX home is $ZDX_HOME, else ~/.zdx. The runner is --runner, else
// $ZDX_COORDINATOR_RUNNER: an absolute path, never looked up on PATH.
//
// `turn` prints one JSON line per agent event ({"event": …}), then one
// {"outcome": …} line. Exit status: 0 saved, 3 not started (the input is
// kept and can be retried), 4 ambiguous (kept, never retried on its own),
// 2 invalid request or refused retry (nothing kept or changed), 1 other
// error. `inputs` prints one JSON
// line per kept input.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/tallesborges/zdx/apps/coordinator"
)

// RunnerEnv names the pinned runner when --runner is absent.
const RunnerEnv = "ZDX_COORDINATOR_RUNNER"

// Main runs `zdx-go coordinator ARGS` and returns the exit code.
func Main(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, args, os.Stdout, os.Stderr, os.LookupEnv)
}

func home(lookup func(string) (string, bool)) (string, error) {
	if h, ok := lookup("ZDX_HOME"); ok && h != "" {
		return filepath.Abs(h)
	}
	if h, ok := lookup("HOME"); ok && h != "" {
		return filepath.Join(h, ".zdx"), nil
	}
	return "", errors.New("ZDX_HOME and HOME are unset")
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer, lookup func(string) (string, bool)) int {
	global := flag.NewFlagSet("coordinator", flag.ContinueOnError)
	global.SetOutput(stderr)
	root := global.String("root", "", "config root (default: the current directory)")
	if err := global.Parse(args); err != nil {
		return 2
	}
	rest := global.Args()
	if len(rest) == 0 {
		fmt.Fprintln(stderr, "usage: zdx-go coordinator [--root ROOT] <turn|inputs> ARGS")
		return 2
	}
	zdxHome, err := home(lookup)
	if err != nil {
		fmt.Fprintln(stderr, "zdx-go coordinator:", err)
		return 1
	}
	switch rest[0] {
	case "inputs":
		inputs, err := coordinator.Inputs(zdxHome)
		enc := json.NewEncoder(stdout)
		for _, in := range inputs {
			_ = enc.Encode(in)
		}
		if err != nil {
			fmt.Fprintln(stderr, "zdx-go coordinator:", err)
			return 1
		}
		return 0
	case "turn":
		return turn(ctx, rest[1:], *root, zdxHome, stdout, stderr, lookup)
	}
	fmt.Fprintf(stderr, "zdx-go coordinator: unknown command %q\n", rest[0])
	return 2
}

func turn(ctx context.Context, args []string, root, zdxHome string, stdout, stderr io.Writer, lookup func(string) (string, bool)) int {
	fs := flag.NewFlagSet("turn", flag.ContinueOnError)
	fs.SetOutput(stderr)
	thread := fs.String("thread", "", "thread id")
	text := fs.String("p", "", "the message")
	runner := fs.String("runner", "", "absolute path of the pinned zdx runner (default $"+RunnerEnv+")")
	client := fs.String("client", "service", "instruction layer: service, chat, or acp")
	retry := fs.String("retry", "", "send a kept input again")
	acceptAmbiguous := fs.Bool("accept-ambiguous", false, "with --retry: send an input whose turn may have run already")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *runner == "" {
		*runner, _ = lookup(RunnerEnv)
	}
	if root == "" {
		var err error
		if root, err = os.Getwd(); err != nil {
			fmt.Fprintln(stderr, "zdx-go coordinator:", err)
			return 1
		}
	}
	root, _ = filepath.Abs(root)
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	t := coordinator.Turn{
		Home: zdxHome, Root: root, ThreadID: *thread, Text: *text, Client: *client, Runner: *runner,
		Emit: func(ev json.RawMessage) { _ = enc.Encode(map[string]json.RawMessage{"event": ev}) },
	}
	var out coordinator.Outcome
	var err error
	if *retry != "" {
		out, err = coordinator.Retry(ctx, t, *retry, *acceptAmbiguous)
	} else {
		if *runner == "" {
			fmt.Fprintf(stderr, "zdx-go coordinator: no runner: pass --runner or set $%s\n", RunnerEnv)
			return 2
		}
		out, err = coordinator.Run(ctx, t)
	}
	if err != nil {
		fmt.Fprintln(stderr, "zdx-go coordinator:", err)
		return 2
	}
	_ = enc.Encode(map[string]coordinator.Outcome{"outcome": out})
	switch out.Result {
	case coordinator.Saved:
		return 0
	case coordinator.NotStarted:
		fmt.Fprintf(stderr, "zdx-go coordinator: the turn did not start: %s\nThe message is kept as input %s; send it again with: zdx-go coordinator turn --retry %s --runner PATH\n", out.Reason, out.Input, out.Input)
		return 3
	default:
		fmt.Fprintf(stderr, "zdx-go coordinator: the turn may have run and was not saved: %s\nThe message is kept as input %s; check its thread before sending it again (--retry %s --accept-ambiguous)\n", out.Reason, out.Input, out.Input)
		return 4
	}
}
