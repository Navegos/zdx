package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
	"github.com/tallesborges/zdx/apps/gateway/internal/sandbox"
)

// installRoot is a temp install root of versioned generations: each
// generations/<name> holds a zdx-go and a zdx runner, never changed once
// written, and `current` links to one of them. Each runner is a wrapper
// that records its arguments in calls, then execs the real build kept in
// the same generation (so its own children, current_exe, stay there too).
type installRoot struct {
	t    *testing.T
	root string
}

func newInstallRoot(t *testing.T) *installRoot {
	t.Helper()
	return &installRoot{t: t, root: filepath.Join(t.TempDir(), "install")}
}

func (i *installRoot) gen(name string) string { return filepath.Join(i.root, "generations", name) }

func (i *installRoot) current() string { return filepath.Join(i.root, "current") }

// place puts a copy of src at dst: a hard link (the same immutable bytes),
// else a copy.
func place(t *testing.T, src, dst string) {
	t.Helper()
	if os.Link(src, dst) == nil {
		return
	}
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o755); err != nil {
		t.Fatal(err)
	}
}

// add writes generation name: coordinator and runner builds; runner ""
// leaves the generation without a runner.
func (i *installRoot) add(name, coordinator, runner string) {
	i.t.Helper()
	dir := i.gen(name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		i.t.Fatal(err)
	}
	place(i.t, coordinator, filepath.Join(dir, "zdx-go"))
	if runner == "" {
		return
	}
	place(i.t, runner, filepath.Join(dir, "zdx-real"))
	wrapper := "#!/bin/sh\necho \"$*\" >> '" + dir + "/calls'\nexec '" + dir + "/zdx-real' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(dir, "zdx"), []byte(wrapper), 0o755); err != nil {
		i.t.Fatal(err)
	}
}

// use points current at generation name atomically (a new link renamed
// over the old one), as an install or a rollback does.
func (i *installRoot) use(name string) {
	i.t.Helper()
	tmp := i.current() + ".next"
	_ = os.Remove(tmp)
	if err := os.Symlink(i.gen(name), tmp); err != nil {
		i.t.Fatal(err)
	}
	if err := os.Rename(tmp, i.current()); err != nil {
		i.t.Fatal(err)
	}
}

// calls are the runner invocations of generation name, one per line;
// none when it has run nothing.
func (i *installRoot) calls(name string) []string {
	data, err := os.ReadFile(filepath.Join(i.gen(name), "calls"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		i.t.Fatal(err)
	}
	if text := strings.TrimSpace(string(data)); text != "" {
		return strings.Split(text, "\n")
	}
	return nil
}

// launcher writes the install root's coordinator launcher: it resolves
// `current` once and starts that generation's zdx-go with that same
// generation's runner, so a flip during a start can never pair one
// generation's coordinator with another's runner. (The harness passes its
// own --runner; the launcher's comes last, and the last one wins.)
func (i *installRoot) launcher() string {
	i.t.Helper()
	path := filepath.Join(i.root, "zdx-coordinator")
	script := "#!/bin/sh\ngen=$(cd '" + i.current() + "' && pwd -P) || exit 1\nexec \"$gen/zdx-go\" \"$@\" --runner \"$gen/zdx\"\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		i.t.Fatal(err)
	}
	return path
}

// count is how many invocations of generation name contain each of words.
func (i *installRoot) count(name string, words ...string) int {
	n := 0
	for _, line := range i.calls(name) {
		all := line != ""
		for _, w := range words {
			all = all && strings.Contains(line, w)
		}
		if all {
			n++
		}
	}
	return n
}

// Go coordinator only: a running coordinator keeps the runner it resolved
// when it started, through an upgrade and a rollback of a versioned
// install root (A -> B -> A), and a newly started one takes the generation
// `current` names. Each stage has work in flight when `current` moves: a
// worker's prompt running, another queued behind it, and the review of
// its first result running. All of it finishes and is reviewed on the
// running server's generation, once each, and the new generation runs
// nothing until a new server starts on it. Then, with `current` pointing
// at a generation whose runner cannot serve the coordinator (an old build)
// or has none, a turn of the running server still runs on its own; after
// that server is killed mid-turn, starts on those generations fail at once,
// visibly, and change nothing (the killed turn's input stays pending,
// nothing reconciled, no model request); the start on A reconciles it
// (its failure saved once, never run again).
func TestRealRustCoordinatorKeepsItsRunnerThroughAnUpgradeAndRollback(t *testing.T) {
	if sandbox.Coordinator(t) == "" {
		t.Skip("an install root of the Go coordinator's generations")
	}
	coordinatorBin := sandbox.Coordinator(t)
	current := sandbox.RustBinary(t)
	old := sandbox.OldRunners(t)[0]

	var mu sync.Mutex
	blocked := map[string]chan struct{}{}
	release := map[string]chan struct{}{}
	gate := func(m map[string]chan struct{}, key string) chan struct{} {
		mu.Lock()
		defer mu.Unlock()
		if m[key] == nil {
			m[key] = make(chan struct{})
		}
		return m[key]
	}
	var onces sync.Map
	signal := func(key string) {
		o, _ := onces.LoadOrStore(key, &sync.Once{})
		o.(*sync.Once).Do(func() { close(gate(blocked, key)) })
	}
	// reviewed counts the review turns each worker result got (k + tag);
	// reviews are their replies, in order.
	reviewed := map[string]int{}
	var reviews []string
	crashed := make(chan struct{})
	var crashOnce sync.Once
	var r *realRust
	root := ""
	startOrchestrator(t, &r, func(ctx context.Context, n int, w http.ResponseWriter) {
		r.mu.Lock()
		body := r.requests[n]
		r.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		_, text, toolResult := lastTurn(body)
		orchestrator := strings.Contains(body, "ZDX Orchestrator")
		wait := func(key string) bool {
			signal(key)
			select {
			case <-gate(release, key):
				return true
			case <-ctx.Done():
				return false
			}
		}
		call := func(id, name string, input any) {
			data, _ := json.Marshal(input)
			io.WriteString(w, sseToolUse(id, name, string(data)))
		}
		tag := ""
		for _, s := range []string{"-A", "-B"} {
			if strings.Contains(text, "TAG"+s) {
				tag = s
			}
		}
		switch {
		case !orchestrator:
			for _, s := range []string{"-A", "-B"} {
				switch {
				case strings.Contains(text, "TASK-1"+s):
					io.WriteString(w, sse("W1"+s))
				case strings.Contains(text, "TASK-2"+s):
					if wait("task2" + s) {
						io.WriteString(w, sse("W2"+s))
					}
				case strings.Contains(text, "TASK-3"+s):
					io.WriteString(w, sse("W3"+s))
				}
			}
		case toolResult:
			id := lastToolUseID(body)
			s := id[len(id)-2:]
			worker, _ := dig(lastToolResult(body), "data", "thread_id").(string)
			if worker == "" {
				worker, _ = dig(lastToolResult(body), "data", "worker", "thread_id").(string)
			}
			switch strings.TrimSuffix(id, s) {
			case "toolu_create":
				call("toolu_send2"+s, "Send_Thread_Message", map[string]any{"thread_id": worker, "message": "TASK-2" + s})
			case "toolu_send2":
				call("toolu_send3"+s, "Send_Thread_Message", map[string]any{"thread_id": worker, "message": "TASK-3" + s})
			default:
				io.WriteString(w, sse("STARTED"+s))
			}
		case strings.Contains(text, "[worker update]"):
			// One review turn per result, or one for results batched
			// behind a running review (as the engine service batches
			// them): REVIEW-<results joined by +><tag>.
			for _, s := range []string{"-A", "-B"} {
				var ks []string
				for k := 1; k <= 3; k++ {
					if strings.Contains(text, fmt.Sprintf("Final message:\nW%d%s\n", k, s)) {
						ks = append(ks, strconv.Itoa(k))
					}
				}
				if len(ks) == 0 {
					continue
				}
				if ks[0] == "1" && !wait("review1"+s) {
					return
				}
				reply := "REVIEW-" + strings.Join(ks, "+") + s
				mu.Lock()
				for _, k := range ks {
					reviewed[k+s]++
				}
				reviews = append(reviews, reply)
				mu.Unlock()
				io.WriteString(w, sse(reply))
				return
			}
			io.WriteString(w, sse("REVIEW-?"))
		case strings.Contains(text, "CRASH-ME"):
			crashOnce.Do(func() { close(crashed) })
			<-ctx.Done()
		case tag != "" && strings.Contains(text, "please start the work"):
			call("toolu_create"+tag, "Create_Thread", map[string]any{"prompt": "TASK-1" + tag, "title": "work" + tag, "model": mockModel, "root": root})
		case strings.Contains(text, "PING"):
			io.WriteString(w, sse("PONG"))
		default:
			io.WriteString(w, sse("OK"))
		}
	})
	root = r.h.RootForChat(-100)

	inst := newInstallRoot(t)
	inst.add("A", coordinatorBin, current)
	inst.add("B", coordinatorBin, current)
	inst.add("C", coordinatorBin, old)
	inst.add("D", coordinatorBin, "")
	inst.use("A")
	r.coordinator = inst.launcher()
	r.runner = filepath.Join(inst.current(), "zdx")
	r.restartService()
	r.waitFor("the coordinator on A", 30*time.Second, func() bool { return r.settled(realThread) })
	time.Sleep(300 * time.Millisecond) // the bridge resubscribes
	serving := func(gen string) bool {
		want := "(runner " + resolved(t, filepath.Join(inst.gen(gen), "zdx")) + ")"
		lines := strings.Split(strings.TrimSpace(r.log()), "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.Contains(lines[i], "zdx-go coordinator: serving") {
				return strings.Contains(lines[i], want)
			}
		}
		return false
	}
	if !serving("A") {
		t.Fatalf("the coordinator serves with A's runner:\n%s", r.log())
	}
	msgID := int64(100)
	send := func(text string) {
		msgID++
		r.h.Dispatch(context.Background(), userMessage(t, msgID, text))
	}
	settle := func(what string) {
		t.Helper()
		r.waitFor(what, 60*time.Second, func() bool { return r.settled(realThread) })
		r.h.Wait()
	}

	// stage runs the work of tag on generation from, moves current to to
	// while the work is in flight, and checks that it all ran on from.
	stage := func(tag, from, to string) {
		t.Helper()
		calls := len(inst.calls(to))
		send("please start the work TAG" + tag)
		for _, key := range []string{"task2" + tag, "review1" + tag} {
			select {
			case <-gate(blocked, key):
			case <-time.After(60 * time.Second):
				t.Fatalf("%s never reached the model", key)
			}
		}
		threadID := realThread
		workers, err := r.eng.ListWorkers(context.Background(), &threadID)
		var w *engine.WorkerSnapshot
		for i := range workers {
			if f := workers[i].LatestFinalText; f != nil && *f == "W1"+tag {
				w = &workers[i]
			}
		}
		if err != nil || w == nil || w.Status != "running" || w.QueueDepth != 1 {
			t.Fatalf("%s: one prompt runs and one waits: %+v %v", tag, workers, err)
		}
		inst.use(to)
		close(gate(release, "task2"+tag))
		close(gate(release, "review1"+tag))
		r.waitFor("every result reviewed", 60*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return reviewed["1"+tag] > 0 && reviewed["2"+tag] > 0 && reviewed["3"+tag] > 0
		})
		settle("settled after " + tag)
		mu.Lock()
		var mine []string
		for _, rv := range reviews {
			if strings.HasSuffix(rv, tag) {
				mine = append(mine, rv)
			}
		}
		counts := []int{reviewed["1"+tag], reviewed["2"+tag], reviewed["3"+tag]}
		mu.Unlock()
		if counts[0] != 1 || counts[1] != 1 || counts[2] != 1 {
			t.Fatalf("%s: each result is reviewed once: %v (%v)", tag, counts, mine)
		}
		for _, rv := range mine {
			if n := len(r.sendsOf(rv)); n != 1 {
				t.Fatalf("%s: review %s sent %d times", tag, rv, n)
			}
		}
		t.Logf("%s reviews: %v", tag, mine)
		notices := 0
		for _, c := range r.tg.of("sendMessage") {
			if s, _ := c.body["text"].(string); strings.HasPrefix(s, "✅ Worker 🛠 ") && strings.Contains(s, ">work"+tag+"<") {
				notices++
			}
		}
		if notices != 3 || r.countPrefix(5, "❌") != 0 || len(r.sendsOf("STARTED"+tag)) != 1 {
			t.Fatalf("%s: three notices, no failure, one answer: %d", tag, notices)
		}
		if got := len(inst.calls(to)); got != calls {
			t.Fatalf("%s: generation %s ran %v while %s served", tag, to, inst.calls(to)[calls:], from)
		}
		// The three prompts, the turn, and its reviews, on from.
		if n := inst.count(from, " exec ", "--worker-exec"); n < 3 {
			t.Fatalf("%s: the worker prompts ran on %s: %d", tag, from, n)
		}
		t.Logf("%s on %s: %d runner calls on %s, %d on %s", tag, from, len(inst.calls(from)), from, len(inst.calls(to)), to)
	}
	ping := func(gen string) {
		t.Helper()
		before := inst.count(gen, " chat-turn ")
		send("PING")
		r.waitFor("pong", 60*time.Second, func() bool { return len(r.sendsOf("PONG")) > 0 && inst.count(gen, " chat-turn ") == before+1 })
		settle("settled after the ping")
	}
	restart := func(gen string) {
		t.Helper()
		r.restartService()
		r.waitFor("the coordinator again", 30*time.Second, func() bool { return r.settled(realThread) })
		time.Sleep(300 * time.Millisecond)
		if !serving(gen) {
			t.Fatalf("a new coordinator serves with %s's runner:\n%s", gen, r.log())
		}
	}

	// A -> B: A finishes its work on A; a new server takes B.
	stage("-A", "A", "B")
	restart("B")
	ping("B")
	// B -> A (rollback): B finishes its work on B; a new server takes A.
	stage("-B", "B", "A")
	restart("A")
	ping("A")

	// current at a generation that cannot serve: the running server's next
	// turn still runs on A (it reaches the model).
	inst.use("C")
	aTurns := inst.count("A", " chat-turn ")
	send("CRASH-ME")
	select {
	case <-crashed:
	case <-time.After(60 * time.Second):
		t.Fatal("the turn never reached the model")
	}
	if inst.count("A", " chat-turn ") != aTurns+1 || inst.count("C", " chat-turn ") != 0 {
		t.Fatalf("the turn runs on A: A %v C %v", inst.calls("A"), inst.calls("C"))
	}
	r.killService()
	// Scoped to this test's home: the coordinator's turn files are under
	// it, so a runner of another test (another package running at the same
	// time, the same thread id) never matches.
	runnerOfThisHome := "engine chat-turn --thread " + regexp.QuoteMeta(realThread) + " --input " + regexp.QuoteMeta(filepath.Join(r.home, "run", "go-turns"))
	r.waitFor("the runner gone", 15*time.Second, func() bool {
		return exec.Command("pgrep", "-f", runnerOfThisHome).Run() != nil
	})
	r.h.Wait()
	snapshot := func() string {
		var b strings.Builder
		for _, p := range []string{filepath.Join("threads", realThread+".jsonl"), filepath.Join("run", "engine.pid")} {
			data, _ := os.ReadFile(filepath.Join(r.home, p))
			b.Write(data)
		}
		for _, s := range r.keptStates() {
			b.WriteString(s + "\n")
		}
		r.mu.Lock()
		fmt.Fprintf(&b, "requests %d\n", len(r.requests))
		r.mu.Unlock()
		return b.String()
	}
	notices := len(r.events(realThread, "notice"))
	if kept := r.keptStates(); len(kept) != 1 || kept[0] != "pending:CRASH-ME" {
		t.Fatalf("the killed turn's input is pending: %q", kept)
	}
	before := snapshot()
	for gen, why := range map[string]string{"C": "cannot serve this coordinator", "D": "cannot be resolved"} {
		inst.use(gen)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, r.coordinator, "coordinator", "--root", root, "serve", "--runner", r.runner)
		cmd.Dir = root
		cmd.Env = childEnv(os.Environ(), r.home, "ANTHROPIC_API_KEY=test-api-key", "ANTHROPIC_BASE_URL="+r.providerURL)
		out, err := cmd.CombinedOutput()
		timedOut := ctx.Err() != nil
		cancel()
		if timedOut {
			t.Fatalf("%s: the start did not fail: %s", gen, out)
		}
		if err == nil || !strings.Contains(string(out), why) || strings.Contains(string(out), "serving") {
			t.Fatalf("%s: the start fails visibly (%v): %s", gen, err, out)
		}
		if after := snapshot(); after != before {
			t.Fatalf("%s: a failed start changed the home:\n%s\n---\n%s", gen, before, after)
		}
		if n := inst.count(gen, " chat-turn "); n != 0 || inst.count(gen, "reconcile-turn") != 0 {
			t.Fatalf("%s: ran a turn or a reconcile: %v", gen, inst.calls(gen))
		}
		t.Logf("%s refused: %s", gen, strings.TrimSpace(string(out)))
	}

	// Back to A: the start reconciles the killed turn on A, once.
	r.mu.Lock()
	requests := len(r.requests)
	r.mu.Unlock()
	inst.use("A")
	r.stopService, r.killService = r.serve()
	r.waitFor("the coordinator on A again", 30*time.Second, func() bool {
		kept := r.keptStates()
		return len(kept) == 1 && kept[0] == "recorded:CRASH-ME"
	})
	if !serving("A") || inst.count("A", "reconcile-turn") != 1 {
		t.Fatalf("A reconciles the killed turn once: %v\n%s", inst.calls("A"), r.log())
	}
	settle("settled after the reconcile")
	r.mu.Lock()
	after := len(r.requests)
	r.mu.Unlock()
	if after != requests {
		t.Fatalf("the killed turn ran again: %d -> %d model requests", requests, after)
	}
	if users := threadMessages(r, realThread, "user"); count(users, "CRASH-ME") != 1 {
		t.Fatalf("the killed turn's message is saved once: %q", users)
	}
	if n := len(r.events(realThread, "notice")); n != notices+1 {
		t.Fatalf("one failure saved for the killed turn: %d -> %d", notices, n)
	}
}

// resolved is path with every symlink resolved.
func resolved(t *testing.T, path string) string {
	t.Helper()
	out, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return out
}
