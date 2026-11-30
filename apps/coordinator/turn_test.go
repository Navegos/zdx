//go:build unix

package coordinator

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/sandbox"
)

func TestMain(m *testing.M) { os.Exit(sandbox.Main(m.Run)) }

const finishedLine = `{"event":{"type":"turn_finished","status":{"status":"completed"},"final_text":"FAKE","messages":[],"prior_message_count":0}}`

// helloAndGo is a fake runner's check: its hello, then the go on stdin
// (recorded in $DIR/go) and the line that follows it (stdinHeldLine, in
// $DIR/held).
const helloAndGo = `printf '%s\n' '{"hello":{"protocol":2}}'
IFS= read -r go
printf '%s' "$go" > "$DIR/go"
IFS= read -r held
printf '%s' "$held" > "$DIR/held"
`

type fixture struct {
	t    *testing.T
	home string
	root string
	dir  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	base, err := os.MkdirTemp("", "co")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	base, _ = filepath.EvalSymlinks(base)
	f := &fixture{t: t, home: filepath.Join(base, "h"), root: filepath.Join(base, "r"), dir: filepath.Join(base, "d")}
	for _, d := range []string{f.home, f.root, f.dir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// runner writes a fake runner script; $DIR is the fixture's scratch
// directory, and the script records its arguments in $DIR/args. Its
// `reconcile-turn` fails (an old build), unless runnerWith gives one.
func (f *fixture) runner(body string) string {
	return f.runnerWith(body, "echo \"error: unrecognized subcommand 'reconcile-turn'\" >&2\nexit 2\n")
}

// script writes a runner script that is only body ($DIR set).
func (f *fixture) script(body string) string {
	f.t.Helper()
	path := filepath.Join(f.dir, "zdx")
	if err := os.WriteFile(path, []byte("#!/bin/sh\nDIR='"+f.dir+"'\n"+body), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// mirrorsCase answers what a server asks a fake runner when it starts:
// `coordinator_worker_mirrors` with none, `coordinator_runner_ops` with
// every operation the server relays (checkRunnerOps), and
// `coordinator_service_config` with $DIR/update_delivery (default queue). It runs the script
// again on any other thread-op line, so the rest of the script reads it as
// before.
var mirrorsCase = `case " $* " in *" thread-op "*) if [ -z "$FAKE_REPLAYED" ]; then
IFS= read -r req
case "$req" in *coordinator_worker_mirrors*) echo '{"reply":"worker_mirrors","mirrors":[]}'; exit 0;;
*coordinator_runner_ops*) echo '` + runnerOpsReply(relayedOps()) + `'; exit 0;;
*coordinator_service_config*) printf '{"reply":"service_config","update_delivery":"%s"}\n' "$(cat "$DIR/update_delivery" 2>/dev/null || echo queue)"; exit 0;; esac
printf '%s\n' "$req" | FAKE_REPLAYED=1 "$0" "$@"; exit $?
fi;; esac
`

// runnerWith is runner with a `reconcile-turn` body; it records its
// arguments in $DIR/rargs and its input file in $DIR/rinput.json.
func (f *fixture) runnerWith(body, reconcile string) string {
	f.t.Helper()
	path := filepath.Join(f.dir, "zdx")
	script := "#!/bin/sh\nDIR='" + f.dir + "'\n" + mirrorsCase + "case \" $* \" in *\" reconcile-turn \"*)\n" +
		"printf '%s\\n' \"$@\" > \"$DIR/rargs\"\ncp \"$(sed -n '/^--input$/{n;p;}' \"$DIR/rargs\")\" \"$DIR/rinput.json\"\n" +
		reconcile + "\nexit 0;;\nesac\nprintf '%s\\n' \"$@\" > \"$DIR/args\"\n" + body
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		f.t.Fatal(err)
	}
	return path
}

// runnerOpsReply is a runner's answer to coordinator_runner_ops.
func runnerOpsReply(ops []string) string {
	b, _ := json.Marshal(map[string]any{"reply": "runner_ops", "ops": ops})
	return string(b)
}

func (f *fixture) turn(runner string) Turn {
	return Turn{Home: f.home, Root: f.root, ThreadID: "thread-1", Text: "hello", Client: "service",
		Runner: runner, Env: []string{"PATH=/usr/bin:/bin"}, HelloTimeout: 30 * time.Second, CancelGrace: 2 * time.Second}
}

func (f *fixture) exists(name string) bool {
	_, err := os.Stat(filepath.Join(f.dir, name))
	return err == nil
}

func (f *fixture) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(f.dir, name))
	return string(b)
}

// kept checks the one kept input: its state and text.
func (f *fixture) kept(state string) Input {
	f.t.Helper()
	inputs, err := Inputs(f.home)
	if err != nil || len(inputs) != 1 {
		f.t.Fatalf("want one kept input, got %+v (%v)", inputs, err)
	}
	in := inputs[0]
	if in.State != state || in.Text != "hello" || in.ThreadID != "thread-1" {
		f.t.Fatalf("kept input: %+v, want state %s", in, state)
	}
	info, _ := os.Stat(inputPath(f.home, in.ID))
	if info.Mode().Perm() != 0o600 {
		f.t.Fatalf("input mode %v", info.Mode())
	}
	return in
}

// clean checks that nothing of the turn is left: no turn files, and the
// lease is free.
func (f *fixture) clean() {
	f.t.Helper()
	entries, _ := os.ReadDir(filepath.Join(f.home, "run", "go-turns"))
	if len(entries) != 0 {
		f.t.Fatalf("turn files left: %v", entries)
	}
	lease, err := lockLease(f.home, "thread-1")
	if err != nil {
		f.t.Fatalf("the lease is not free: %v", err)
	}
	releaseLease(lease)
}

// A child forked while the lease is released shares its open file until it
// execs (a turn of another thread starting its runner). Releasing the lease
// frees the thread anyway.
func TestAReleasedLeaseIsFreeWhileAForkedCopyIsOpen(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	lease, err := lockLease(home, "thread-1")
	if err != nil {
		t.Fatal(err)
	}
	// What the forked child holds until its exec closes it.
	copyFd, err := syscall.Dup(int(lease.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(copyFd)
	releaseLease(lease)
	again, err := lockLease(home, "thread-1")
	if err != nil {
		t.Fatalf("the lease is not free after its release: %v", err)
	}
	releaseLease(again)
}

func run1(t *testing.T, turn Turn) Outcome {
	t.Helper()
	out, err := Run(context.Background(), turn)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A runner that never got the go ran nothing: the outcome is not_started,
// the input is kept (retryable), and nothing is left behind. Each way a
// runner can refuse: missing, a build that rejects --protocol, another
// protocol, an explicit refusal, an exit, silence, and a busy thread.
func TestARunnerThatNeverGotTheGoKeepsTheInput(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		body    string
		missing bool
		busy    bool
		reason  string
	}{
		"missing":       {missing: true, reason: "missing or not executable"},
		"old build":     {body: "echo \"error: unexpected argument '--protocol' found\" >&2\nexit 2\n", reason: "unexpected argument '--protocol'"},
		"protocol 1":    {body: "printf '%s\\n' '{\"hello\":{\"protocol\":1}}'\nIFS= read -r go && [ -n \"$go\" ] && touch \"$DIR/go\"\nsleep 5\n", reason: "child protocol 1, this coordinator 2"},
		"refused":       {body: "printf '%s\\n' '{\"refused\":{\"reason\":\"synthetic refusal\"}}'\n", reason: "synthetic refusal"},
		"exits":         {body: "exit 0\n", reason: "exited before it answered"},
		"silent":        {body: "sleep 5\n", reason: "did not answer the check in time"},
		"unknown lines": {body: "printf '%s\\n' 'noise' '{\"from_the_future\":1}'\nexit 0\n", reason: "exited before it answered"},
		"busy":          {body: helloAndGo + finishedLine + "\n", busy: true, reason: "busy"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			runner := f.runner(c.body)
			if c.missing {
				runner = filepath.Join(f.dir, "absent")
			}
			turn := f.turn(runner)
			// Long enough to start a shell while the other tests run theirs
			// (seen: over 5s under -race); only the silent runner waits for
			// it, and it sleeps longer.
			turn.HelloTimeout = 20 * time.Second
			if name == "silent" {
				turn.HelloTimeout = 2 * time.Second
			}
			if c.busy {
				lease, err := lockLease(f.home, "thread-1")
				if err != nil {
					t.Fatal(err)
				}
				defer releaseLease(lease)
			}
			out := run1(t, turn)
			if out.Result != NotStarted || !strings.Contains(out.Reason, c.reason) {
				t.Fatalf("outcome %+v, want not_started with %q", out, c.reason)
			}
			in := f.kept(StateNotStarted)
			if !in.Retryable() || out.Input != in.ID {
				t.Fatalf("kept %+v, outcome %+v", in, out)
			}
			if f.exists("go") {
				t.Fatal("the runner got the go")
			}
			if c.busy {
				if f.exists("args") {
					t.Fatal("a busy thread started the runner")
				}
				return
			}
			f.clean()
		})
	}
}

// The runner gets exactly the protocol 2 arguments and input, and the
// lease as descriptor 3, locked.
func TestTheRunnerGetsTheProtocolTwoInputAndTheLease(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	// The runner checks that descriptor 3 is the thread's lease file and
	// that another open file of it cannot be locked meanwhile.
	body := `ls -l /dev/fd/3 > /dev/null 2>&1 && echo yes > "$DIR/fd3"
input=$(sed -n '/^--input$/{n;p;}' "$DIR/args")
cp "$input" "$DIR/input.json"
` + helloAndGo + `printf '%s\n' '` + finishedLine + `' '"persisted"'
`
	turn := f.turn(f.runner(body))
	turn.Client = "chat"
	var events []string
	turn.Emit = func(ev json.RawMessage) { events = append(events, string(ev)) }
	out := run1(t, turn)
	if out.Result != Saved || out.Status != "completed" || out.FinalText != "FAKE" {
		t.Fatalf("outcome %+v", out)
	}
	if len(events) != 1 || !strings.Contains(events[0], "turn_finished") {
		t.Fatalf("events %v", events)
	}
	if got := f.read("go"); got != `"go"` {
		t.Fatalf("go line %q", got)
	}
	if got := f.read("held"); got != `"stdin_held"` {
		t.Fatalf("the line after the go %q", got)
	}
	want := []string{"--root", f.root, "engine", "chat-turn", "--thread", "thread-1", "--input"}
	args := strings.Split(strings.TrimSpace(f.read("args")), "\n")
	if len(args) != 14 || strings.Join(args[:7], " ") != strings.Join(want, " ") ||
		args[8] != "--steer-file" || args[10] != "--run-lease-fd" || args[11] != "3" || args[12] != "--protocol" || args[13] != "2" {
		t.Fatalf("args %q", args)
	}
	var input map[string]any
	if err := json.Unmarshal([]byte(f.read("input.json")), &input); err != nil {
		t.Fatal(err)
	}
	wantInput := `{"client":"chat","config_root":"` + f.root + `","images":[],"profile":null,"rerun":false,"route":null,"text":"hello"}`
	if got, _ := json.Marshal(input); string(got) != wantInput {
		t.Fatalf("input\n got %s\nwant %s", got, wantInput)
	}
	if f.read("fd3") != "yes\n" {
		t.Fatal("descriptor 3 was not open in the runner")
	}
	if inputs, _ := Inputs(f.home); len(inputs) != 0 {
		t.Fatalf("a saved turn keeps no input: %+v", inputs)
	}
	f.clean()
}

// After the go: turn_finished then an exit without "persisted" is the
// saved outcome (protocol 2 sends it only once the turn is on disk); an
// exit before turn_finished with a runner that cannot reconcile, and a turn
// line before the hello (never reconciled with that runner), stay
// ambiguous. Neither is sent again: a retry asks for a reconcile.
func TestEndsAfterTheGo(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		body   string
		result string
		reason string
	}{
		"finished, no persisted": {body: helloAndGo + "printf '%s\\n' '" + finishedLine + "'\nkill -9 $$\n", result: Saved},
		"dies after the go":      {body: helloAndGo + "echo 'synthetic crash' >&2\nexit 3\n", result: Ambiguous, reason: "cannot reconcile"},
		"line before hello":      {body: "printf '%s\\n' '{\"event\":{\"type\":\"assistant_delta\",\"text\":\"x\"}}'\nsleep 5\n", result: Ambiguous, reason: "before its hello"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			out := run1(t, f.turn(f.runner(c.body)))
			if out.Result != c.result || !strings.Contains(out.Reason, c.reason) {
				t.Fatalf("outcome %+v, want %s with %q", out, c.result, c.reason)
			}
			if c.result == Ambiguous {
				in := f.kept(StateAmbiguous)
				if in.Retryable() {
					t.Fatal("an ambiguous input is retryable")
				}
				if _, err := Retry(context.Background(), f.turn(""), in.ID, true); err == nil || !strings.Contains(err.Error(), "reconcile it first") {
					t.Fatalf("retry of an ambiguous input: %v", err)
				}
			}
			f.clean()
		})
	}
}

// A cancel during the check runs nothing: the runner never gets the go,
// and the input is kept as not started. A cancel after the go interrupts
// the runner (SIGINT), which saves the turn.
func TestCancel(t *testing.T) {
	t.Parallel()
	t.Run("during the check", func(t *testing.T) {
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(300 * time.Millisecond); cancel() }()
		out, err := Run(ctx, f.turn(f.runner("sleep 5\n")))
		if err != nil || out.Result != NotStarted || !strings.Contains(out.Reason, "cancelled") {
			t.Fatalf("%+v %v", out, err)
		}
		f.kept(StateNotStarted)
		f.clean()
	})
	t.Run("after the go", func(t *testing.T) {
		f := newFixture(t)
		interrupted := `{"event":{"type":"turn_finished","status":{"status":"interrupted"},"final_text":"","messages":[],"prior_message_count":0}}`
		if err := os.WriteFile(filepath.Join(f.dir, "end"), []byte(interrupted+"\n\"persisted\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		body := helloAndGo + "trap 'cat \"$DIR/end\"; exit 0' INT\ntouch \"$DIR/running\"\nwhile :; do sleep 0.1; done\n"
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for !f.exists("running") {
				time.Sleep(20 * time.Millisecond)
			}
			cancel()
		}()
		out, err := Run(ctx, f.turn(f.runner(body)))
		if err != nil || out.Result != Saved || out.Status != "interrupted" {
			t.Fatalf("%+v %v", out, err)
		}
		f.clean()
	})
}

// A thread-control call of an ordinary turn is refused on the runner's
// stdin and runs nothing.
func TestAThreadControlCallIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	body := helloAndGo + `printf '%s\n' '{"tool_call":{"id":7,"tool":"Create_Thread","input":{}}}'
IFS= read -r reply
printf '%s' "$reply" > "$DIR/reply"
printf '%s\n' '` + finishedLine + `' '"persisted"'
`
	if out := run1(t, f.turn(f.runner(body))); out.Result != Saved {
		t.Fatalf("%+v", out)
	}
	var reply struct {
		ID     int `json:"id"`
		Output struct {
			OK    bool `json:"ok"`
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		} `json:"output"`
	}
	if err := json.Unmarshal([]byte(f.read("reply")), &reply); err != nil || reply.ID != 7 || reply.Output.OK || reply.Output.Error.Code != "orchestrator_unavailable" {
		t.Fatalf("reply %q (%v)", f.read("reply"), err)
	}
}

// A not-started input is sent again with --retry and removed once saved.
func TestRetryOfANotStartedInput(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	out := run1(t, f.turn(filepath.Join(f.dir, "absent")))
	in := f.kept(StateNotStarted)
	good := f.runner(helloAndGo + "printf '%s\\n' '" + finishedLine + "' '\"persisted\"'\n")
	t2 := f.turn(good)
	t2.ThreadID, t2.Text = "", ""
	again, err := Retry(context.Background(), t2, out.Input, false)
	if err != nil || again.Result != Saved {
		t.Fatalf("%+v %v", again, err)
	}
	if !strings.Contains(f.read("args"), "thread-1") {
		t.Fatal("the retry ran another thread")
	}
	if _, err := LoadInput(f.home, in.ID); err == nil {
		t.Fatal("the saved input is still kept")
	}
}

// Invalid requests take nothing.
func TestInvalidRequestsKeepNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, mutate := range []func(*Turn){
		func(t *Turn) { t.ThreadID = "../x" },
		func(t *Turn) { t.Runner = "zdx" },
		func(t *Turn) { t.Root = "relative" },
		func(t *Turn) { t.Client = "bot" },
		func(t *Turn) { t.Text = "" },
	} {
		turn := f.turn(filepath.Join(f.dir, "absent"))
		mutate(&turn)
		if _, err := Run(context.Background(), turn); err == nil {
			t.Fatalf("accepted %+v", turn)
		}
	}
	if inputs, _ := Inputs(f.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}
}

// Serial: a runner that a parallel test forks keeps a copy of the read end
// until it execs, so the reader is not gone yet.
func TestGoWriteToAGoneReaderWroteNothing(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	n, err := w.Write(goLine)
	if !nothingWritten(n, err) {
		t.Fatalf("n=%d err=%v (EPIPE %v)", n, err, syscall.EPIPE)
	}
}

// reconciled is a fake runner's reconcile answer.
func reconciled(state string, wrote, lastUser bool, protocol int) string {
	line, _ := json.Marshal(map[string]any{"reconciled": map[string]any{
		"protocol": protocol, "state": state, "wrote_failure": wrote, "last_user": lastUser, "reason": "synthetic",
	}})
	return "printf '%s\\n' '" + string(line) + "'"
}

const diesAfterTheGo = helloAndGo + "exit 3\n"

// A runner that stopped after the go reconciles the thread under the
// lease, with the line count the thread had before the runner started; the
// coordinator keeps what it found and runs nothing more.
func TestARunnerThatStoppedAfterTheGoIsReconciled(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		reconcile string
		result    string
		reason    string
	}{
		"nothing saved":     {reconciled("not_recorded", false, true, 2), NotStarted, "nothing of the turn ran"},
		"answer last":       {reconciled("unknown", false, true, 2), Ambiguous, "does not say"},
		"message saved":     {reconciled("failed", true, true, 2), Recorded, "its failure was saved"},
		"failure saved":     {reconciled("failed", false, true, 2), Recorded, "ended failed"},
		"later message":     {reconciled("superseded", false, false, 2), Recorded, "a later message follows"},
		"thread unclear":    {reconciled("unknown", false, false, 2), Ambiguous, "does not say"},
		"other protocol":    {reconciled("failed", false, true, 1), Ambiguous, "child protocol 1"},
		"unknown state":     {reconciled("answered", false, true, 2), Ambiguous, "unknown state"},
		"unreadable answer": {"echo nonsense", Ambiguous, "cannot be read"},
		"cannot reconcile":  {"exit 2", Ambiguous, "cannot reconcile"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			threads := filepath.Join(f.home, "threads")
			if err := os.MkdirAll(threads, 0o700); err != nil {
				t.Fatal(err)
			}
			// Two whole lines and a cut one: three, as Rust counts them.
			if err := os.WriteFile(filepath.Join(threads, "thread-1.jsonl"), []byte("{}\n{}\n{"), 0o600); err != nil {
				t.Fatal(err)
			}
			out := run1(t, f.turn(f.runnerWith(diesAfterTheGo, c.reconcile)))
			if out.Result != c.result || !strings.Contains(out.Reason, c.reason) {
				t.Fatalf("outcome %+v, want %s with %q", out, c.result, c.reason)
			}
			rargs := strings.Split(strings.TrimSpace(f.read("rargs")), "\n")
			want := []string{"--root", f.root, "engine", "reconcile-turn", "--thread", "thread-1", "--input"}
			if len(rargs) != 14 || strings.Join(rargs[:7], " ") != strings.Join(want, " ") ||
				rargs[8] != "--since-lines" || rargs[9] != "3" || rargs[10] != "--run-lease-fd" || rargs[11] != "3" || rargs[13] != "2" {
				t.Fatalf("reconcile args %q", rargs)
			}
			if !strings.Contains(f.read("rinput.json"), `"text":"hello"`) {
				t.Fatalf("reconcile input %s", f.read("rinput.json"))
			}
			in := f.kept(c.result)
			if in.SinceLines == nil || *in.SinceLines != 3 {
				t.Fatalf("since %v", in.SinceLines)
			}
			f.clean()
		})
	}
}

// A recorded input is answered again only with rerun, and only after the
// runner confirms under the lease that its message is the thread's last
// one without an answer: the rerun sends no message (rerun: true, no
// text). Otherwise nothing runs.
func TestARecordedInputRerunsOnlyWhenItsMessageIsLastAndUnanswered(t *testing.T) {
	t.Parallel()
	record := func(f *fixture) Input {
		run1(t, f.turn(f.runnerWith(diesAfterTheGo, reconciled("failed", true, true, 2))))
		in := f.kept(StateRecorded)
		os.Remove(filepath.Join(f.dir, "args"))
		return in
	}
	saves := helloAndGo + "input=$(sed -n '/^--input$/{n;p;}' \"$DIR/args\")\ncp \"$input\" \"$DIR/input.json\"\nprintf '%s\\n' '" + finishedLine + "' '\"persisted\"'\n"

	t.Run("without rerun", func(t *testing.T) {
		f := newFixture(t)
		in := record(f)
		if _, err := Retry(context.Background(), f.turn(""), in.ID, false); err == nil || !strings.Contains(err.Error(), "--rerun") {
			t.Fatalf("%v", err)
		}
		f.kept(StateRecorded)
	})
	t.Run("last and unanswered", func(t *testing.T) {
		f := newFixture(t)
		in := record(f)
		out, err := Retry(context.Background(), f.turn(f.runnerWith(saves, reconciled("failed", false, true, 2))), in.ID, true)
		if err != nil || out.Result != Saved || out.FinalText != "FAKE" {
			t.Fatalf("%+v %v", out, err)
		}
		var input map[string]any
		_ = json.Unmarshal([]byte(f.read("input.json")), &input)
		if input["rerun"] != true || input["text"] != "" {
			t.Fatalf("rerun input %v", input)
		}
		if !strings.Contains(f.read("rinput.json"), `"text":"hello"`) {
			t.Fatal("the check did not name the saved message")
		}
		if inputs, _ := Inputs(f.home); len(inputs) != 0 {
			t.Fatalf("kept %+v", inputs)
		}
	})
	for name, c := range map[string]struct {
		reconcile string
		result    string
	}{
		"a later message": {reconciled("failed", false, false, 2), Recorded},
		"answer last":     {reconciled("unknown", false, true, 2), Ambiguous},
		"thread unclear":  {reconciled("unknown", false, false, 2), Ambiguous},
		"cannot check":    {"exit 2", Recorded},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			in := record(f)
			out, err := Retry(context.Background(), f.turn(f.runnerWith(saves, c.reconcile)), in.ID, true)
			if err != nil || out.Result != c.result {
				t.Fatalf("%+v %v", out, err)
			}
			if f.exists("args") {
				t.Fatal("the rerun ran")
			}
			f.kept(c.result)
		})
	}
}

// Reconcile of an input whose coordinator stopped mid-attempt: without a
// line count, no runner was started, so nothing ran (no runner needed);
// with one, the runner reconciles. A record without an owner (from before
// steers were marked) and without a line count may have been a steer: it
// is ambiguous. One a live coordinator keeps pending is refused and stays
// as it is. A failed turn the runner saved keeps the input as recorded;
// Discard drops an input and changes no thread.
func TestReconcileAndDiscard(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	stamp := now()
	early := Input{ID: "aaaa", ThreadID: "thread-1", Root: f.root, Client: "service", Text: "hello", State: StatePending, Runner: "/absent", Owner: deadPID(t), CreatedAt: stamp, UpdatedAt: stamp}
	ownerless := early
	ownerless.ID, ownerless.Owner = "cccc", 0
	live := exec.Command("/bin/sleep", "60")
	if err := live.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = live.Process.Kill(); _ = live.Wait() }()
	running := early
	running.ID, running.Owner = "dddd", live.Process.Pid
	for _, in := range []Input{early, ownerless, running} {
		if err := save(f.home, in); err != nil {
			t.Fatal(err)
		}
	}
	out, err := Reconcile(context.Background(), Turn{Home: f.home}, "aaaa")
	if err != nil || out.Result != NotStarted {
		t.Fatalf("%+v %v", out, err)
	}
	if out, err := Reconcile(context.Background(), Turn{Home: f.home}, "cccc"); err != nil || out.Result != Ambiguous {
		t.Fatalf("ownerless: %+v %v", out, err)
	}
	if _, err := Reconcile(context.Background(), Turn{Home: f.home}, "dddd"); err == nil || !strings.Contains(err.Error(), "still active") {
		t.Fatalf("a live owner's input: %v", err)
	}
	if in, _ := LoadInput(f.home, "dddd"); in.State != StatePending || in.UpdatedAt != stamp {
		t.Fatalf("a live owner's input changed: %+v", in)
	}
	since := 0
	late := early
	late.ID, late.SinceLines = "bbbb", &since
	if err := save(f.home, late); err != nil {
		t.Fatal(err)
	}
	runner := f.runnerWith("exit 0\n", reconciled("unknown", false, true, 2))
	out, err = Reconcile(context.Background(), Turn{Home: f.home, Runner: runner}, "bbbb")
	if err != nil || out.Result != Ambiguous {
		t.Fatalf("%+v %v", out, err)
	}
	if in, err := LoadInput(f.home, "bbbb"); err != nil || in.State != StateAmbiguous {
		t.Fatalf("%+v %v", in, err)
	}
	failedLine := `{"event":{"type":"turn_finished","status":{"status":"failed","message":"synthetic provider error"},"final_text":"","messages":[],"prior_message_count":0}}`
	out = run1(t, f.turn(f.runner(helloAndGo+"printf '%s\\n' '"+failedLine+"' '\"persisted\"'\n")))
	if out.Result != Recorded || out.Status != "failed" || !strings.Contains(out.Reason, "synthetic provider error") {
		t.Fatalf("%+v", out)
	}
	inputs, _ := Inputs(f.home)
	for _, in := range inputs {
		if err := Discard(f.home, in.ID); err != nil {
			t.Fatal(err)
		}
	}
	if inputs, _ := Inputs(f.home); len(inputs) != 0 {
		t.Fatalf("kept %+v", inputs)
	}
	if Discard(f.home, "../x") == nil {
		t.Fatal("discarded an invalid id")
	}
}
