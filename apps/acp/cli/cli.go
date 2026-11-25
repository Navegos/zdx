// Package cli is `zdx-go acp`: ZDX as an Agent Client Protocol agent on
// stdin and stdout, for editors such as Zed. `zdx acp` execs it. Turns run
// in the engine service; stdout carries only ACP messages, logs go to
// stderr.
package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/tallesborges/zdx/apps/acp/internal/acp"
	"github.com/tallesborges/zdx/apps/shared/chat"
	"github.com/tallesborges/zdx/apps/shared/protocol"
	"github.com/tallesborges/zdx/apps/shared/version"
)

const usage = `Usage: zdx-go acp [--root DIR] [--zdx-home DIR]

ZDX as an Agent Client Protocol (ACP v1) agent on stdin and stdout, for
editors such as Zed. Each session runs in the directory the editor names,
as a ZDX thread in the engine service (zdx service start engine).

  --root DIR       accepted for the zdx-go contract; sessions use the
                   editor's working directory
  --zdx-home DIR   ZDX home (default: $ZDX_HOME, else ~/.zdx)
`

// closeWait bounds how long the turns of running prompts get to stop when
// the editor goes away.
const closeWait = 15 * time.Second

func zdxHome(flagValue string, getenv func(string) string) (string, error) {
	home := flagValue
	if home == "" {
		home = getenv("ZDX_HOME")
	}
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("no home directory for the default ZDX home: %w", err)
		}
		home = filepath.Join(h, ".zdx")
	}
	return filepath.Abs(home)
}

// Main runs `zdx-go acp ARGS` and returns the exit code.
func Main(args []string) int {
	return run(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv)
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("zdx-go acp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	var root, home string
	fs.StringVar(&root, "root", ".", "")
	fs.StringVar(&home, "zdx-home", "", "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "zdx-go acp: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	home, err := zdxHome(home, getenv)
	if err != nil {
		fmt.Fprintln(stderr, "zdx-go acp:", err)
		return 2
	}
	sock := protocol.SocketPath(home)
	srv := acp.New(stdin, stdout, stderr, version.Zdx, func(root string) *chat.Client {
		return chat.NewAt(sock, root)
	})
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	go func() {
		if _, ok := <-signals; ok {
			srv.Close(closeWait)
			os.Exit(0)
		}
	}()
	if err := srv.Run(closeWait); err != nil {
		fmt.Fprintln(stderr, "zdx-go acp:", err)
		return 1
	}
	return 0
}
