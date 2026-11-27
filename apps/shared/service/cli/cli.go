// Package cli is `zdx-go service`, the launchd lifecycle every `zdx
// service` subcommand execs (crates/zdx-cli/src/cli/commands/service.rs,
// GoProgram contract):
//
//	zdx-go service --root ROOT <command> ARGS
//
//	install [TARGET] [--program PATH]
//	uninstall [TARGET]
//	start [TARGET]
//	stop [TARGET] [--force]
//	restart [TARGET] [--force | --queue [--thread ID] [--json]]
//	restart-peers [--force] [--json]
//	run-queued-restart [--json]
//	status [--json] [--observe]
//	logs [TARGET] [--lines N] [--err]
//
// TARGET is bot, scheduler, engine, or all (the default). After `--` every
// argument is positional, so a target is never read as a flag (zdx passes
// `FLAGS -- TARGET`). Output is what
// the Rust commands printed. It never runs zdx itself; the bot's preflight
// runs the bot program.
package cli

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"

	"github.com/tallesborges/zdx/apps/shared/service"
)

// Main runs `zdx-go service ARGS` and returns the exit code.
func Main(args []string) int {
	h := service.FromEnv()
	return Run(&h, args, os.Stdout, os.Stderr)
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{fmt.Sprintf(format, a...)} }

// flags is one subcommand's parsed arguments: at most one positional target
// and the named flags.
type flags struct {
	target string
	bools  map[string]bool
	values map[string]string
}

// parse reads args with the boolean flags bools and the value flags values.
func parse(args []string, bools, values []string, positional bool) (flags, error) {
	f := flags{target: "all", bools: map[string]bool{}, values: map[string]string{}}
	isBool := map[string]bool{}
	for _, b := range bools {
		isBool[b] = true
	}
	isValue := map[string]bool{}
	for _, v := range values {
		isValue[v] = true
	}
	seenTarget, positionalOnly := false, false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" && !positionalOnly {
			positionalOnly = true
			continue
		}
		if positionalOnly || !strings.HasPrefix(a, "--") {
			if !positional || seenTarget {
				return f, usagef("unexpected argument %q", a)
			}
			f.target, seenTarget = a, true
			continue
		}
		name, value, hasValue := strings.Cut(a[2:], "=")
		switch {
		case isBool[name] && !hasValue:
			f.bools[name] = true
		case isValue[name]:
			if !hasValue {
				if i+1 >= len(args) {
					return f, usagef("--%s needs a value", name)
				}
				i++
				value = args[i]
			}
			f.values[name] = value
		default:
			return f, usagef("unknown flag %q", a)
		}
	}
	return f, nil
}

// Run runs one `zdx-go service` invocation against h.
func Run(h *service.Host, args []string, stdout, stderr io.Writer) int {
	root := "."
	for len(args) > 0 && strings.HasPrefix(args[0], "--root") {
		name, value, hasValue := strings.Cut(args[0], "=")
		if name != "--root" {
			break
		}
		if !hasValue {
			if len(args) < 2 {
				fmt.Fprintln(stderr, "zdx-go service: --root needs a value")
				return 2
			}
			value, args = args[1], args[1:]
		}
		root, args = value, args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, "zdx-go service: missing command (install, uninstall, start, stop, restart, restart-peers, run-queued-restart, status, logs)")
		return 2
	}
	a := &app{h: h, root: root, stdout: stdout}
	commands := map[string]func([]string) error{
		"install": a.install, "uninstall": a.uninstall, "start": a.start, "stop": a.stop,
		"restart": a.restart, "restart-peers": a.restartPeers, "run-queued-restart": a.runQueued,
		"status": a.status, "logs": a.logs,
	}
	cmd, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(stderr, "zdx-go service: unknown command %q\n", args[0])
		return 2
	}
	err := cmd(args[1:])
	var usage usageError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usage):
		fmt.Fprintln(stderr, "zdx-go service:", err)
		return 2
	}
	fmt.Fprintln(stderr, err)
	return 1
}

type app struct {
	h      *service.Host
	root   string
	stdout io.Writer
}

func (a *app) println(s string) { fmt.Fprintln(a.stdout, s) }

func (a *app) printJSON(v any) error {
	b, err := jsonLine(v)
	if err != nil {
		return err
	}
	a.println(string(b))
	return nil
}

func (a *app) install(args []string) error {
	f, err := parse(args, nil, []string{"program"}, true)
	if err != nil {
		return err
	}
	services, err := service.ParseTarget(f.target)
	if err != nil {
		return err
	}
	program, hasProgram := f.values["program"]
	if hasProgram && len(services) > 1 {
		return fmt.Errorf("--program sets one service's program; install `%s` without it, or name one service", f.target)
	}
	programs := make([]string, len(services))
	for i, s := range services {
		programs[i] = a.h.DefaultProgramFor(s)
		if hasProgram {
			programs[i] = program
		}
	}
	// Every program is checked before any service is installed.
	for i, s := range services {
		if err := service.CheckProgram(s, programs[i]); err != nil {
			return err
		}
	}
	for i, s := range services {
		msg, err := a.h.Install(s, programs[i], a.root)
		if err != nil {
			return err
		}
		a.println(msg)
	}
	a.println("Logs: " + a.h.LogPath(service.Bot, true))
	return nil
}

func (a *app) eachTarget(args []string, bools []string, do func(service.Service, flags) (string, error)) error {
	f, err := parse(args, bools, nil, true)
	if err != nil {
		return err
	}
	services, err := service.ParseTarget(f.target)
	if err != nil {
		return err
	}
	for _, s := range services {
		msg, err := do(s, f)
		if err != nil {
			return err
		}
		a.println(msg)
	}
	return nil
}

func (a *app) uninstall(args []string) error {
	return a.eachTarget(args, nil, func(s service.Service, _ flags) (string, error) { return a.h.Uninstall(s) })
}

func (a *app) start(args []string) error {
	return a.eachTarget(args, nil, func(s service.Service, _ flags) (string, error) { return a.h.Start(s) })
}

func (a *app) stop(args []string) error {
	return a.eachTarget(args, []string{"force"}, func(s service.Service, f flags) (string, error) {
		msg, err := a.h.Stop(s, f.bools["force"])
		var blocked *service.Blocked
		if errors.As(err, &blocked) {
			return "", fmt.Errorf("%w; wait for it to finish, or retry with `--force` to drop it", err)
		}
		return msg, err
	})
}

func (a *app) restart(args []string) error {
	f, err := parse(args, []string{"force", "queue", "json"}, []string{"thread"}, true)
	if err != nil {
		return err
	}
	_, hasThread := f.values["thread"]
	switch {
	case f.bools["force"] && f.bools["queue"]:
		return usagef("--force cannot be used with --queue")
	case !f.bools["queue"] && (hasThread || f.bools["json"]):
		return usagef("--thread and --json need --queue")
	}
	services, err := service.ParseTarget(f.target)
	if err != nil {
		return err
	}
	if f.bools["queue"] {
		return a.queue(services, f)
	}
	lines, err := a.h.Restart(services, f.bools["force"])
	var blocked *service.Blocked
	if errors.As(err, &blocked) {
		return fmt.Errorf("%w; queue it with `--queue`, wait for active work to finish, or retry with `--force` to interrupt it", err)
	}
	if err != nil {
		return err
	}
	for _, l := range lines {
		a.println(l)
	}
	return nil
}

// queue hands the restart to the bot, which performs it once no agent run
// is active. The thread to announce in is --thread, else ZDX_THREAD_ID.
func (a *app) queue(services []service.Service, f flags) error {
	thread, ok := f.values["thread"]
	if !ok {
		thread, ok = os.LookupEnv("ZDX_THREAD_ID")
	}
	var threadID *string
	if ok && strings.TrimSpace(thread) != "" {
		threadID = &thread
	}
	out, err := a.h.Queue(services, threadID)
	if err != nil {
		return err
	}
	active := len(a.h.ActiveRuns())
	if f.bools["json"] {
		return a.printJSON(queueJSON(out, active))
	}
	names := make([]string, len(out.Request.Services))
	for i, s := range out.Request.Services {
		names[i] = string(s)
	}
	if out.AlreadyPending {
		a.println("A restart was already queued; it now covers " + strings.Join(names, ", ") + ".")
	} else {
		a.println("Restart queued for " + strings.Join(names, ", ") + ".")
	}
	a.println("The bot performs it as soon as no agent run is active (" + strconv.Itoa(active) + " active now). Check with `zdx service status`.")
	return nil
}

func (a *app) restartPeers(args []string) error {
	f, err := parse(args, []string{"force", "json"}, nil, false)
	if err != nil {
		return err
	}
	lines, err := a.h.RestartPeers(f.bools["force"])
	var blocked *service.Blocked
	switch {
	case err == nil && f.bools["json"]:
		return a.printJSON(peersJSON{Outcome: "restarted", Text: strings.Join(lines, ", ")})
	case err == nil:
		for _, l := range lines {
			a.println(l)
		}
		return nil
	case f.bools["json"] && errors.As(err, &blocked):
		return a.printJSON(peersJSON{Outcome: "blocked", Text: err.Error()})
	}
	return err
}

func (a *app) runQueued(args []string) error {
	f, err := parse(args, []string{"json"}, nil, false)
	if err != nil {
		return err
	}
	run := a.h.RunQueued()
	if f.bools["json"] {
		return a.printJSON(run)
	}
	if run.Message != nil {
		a.println(*run.Message)
	} else {
		a.println(run.Status)
	}
	return nil
}

func (a *app) status(args []string) error {
	f, err := parse(args, []string{"json", "observe"}, nil, false)
	if err != nil {
		return err
	}
	a.h.Observe = f.bools["observe"]
	return a.h.WriteStatus(a.stdout, f.bools["json"])
}

func (a *app) logs(args []string) error {
	f, err := parse(args, []string{"err"}, []string{"lines"}, true)
	if err != nil {
		return err
	}
	lines := 40
	if v, ok := f.values["lines"]; ok {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			return usagef("invalid --lines %q", v)
		}
		lines = int(min(n, math.MaxInt32))
	}
	services, err := service.ParseTarget(f.target)
	if err != nil {
		return err
	}
	return a.h.WriteLogs(a.stdout, services, lines, f.bools["err"])
}

func jsonLine(v any) ([]byte, error) { return service.EncodeJSON(v, false) }

type peersJSON struct {
	Outcome string `json:"outcome"`
	Text    string `json:"text"`
}

// queueJSON is `restart --queue --json`; keys sorted, as the Rust CLI
// printed them.
func queueJSON(out service.QueueOutcome, active int) any {
	return struct {
		ActiveRuns     int  `json:"active_runs"`
		AlreadyPending bool `json:"already_pending"`
		Request        any  `json:"request"`
	}{active, out.AlreadyPending, out.Request.Sorted()}
}
