package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
	"github.com/tallesborges/zdx/apps/gateway/internal/sandbox"
	"github.com/tallesborges/zdx/apps/gateway/internal/telegram"
	"github.com/tallesborges/zdx/apps/shared/chat"
)

// e2eToolSSE is one Anthropic streaming answer that calls a tool.
func e2eToolSSE(id, name string, input any) string {
	data, _ := json.Marshal(input)
	quoted, _ := json.Marshal(string(data))
	return `event: message_start
data: {"type":"message_start","message":{"id":"msg_t","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + string(quoted) + `}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}

`
}

// lastMessage is the text and the tool_use_id of the tool result of a model
// request's last message.
func lastMessage(body string) (text, toolResult string) {
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(body), &req) != nil || len(req.Messages) == 0 {
		return "", ""
	}
	last := req.Messages[len(req.Messages)-1].Content
	var s string
	if json.Unmarshal(last, &s) == nil {
		return s, ""
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
		ID   string `json:"tool_use_id"`
	}
	_ = json.Unmarshal(last, &blocks)
	for _, b := range blocks {
		switch b.Type {
		case "text":
			text += b.Text + "\n"
		case "tool_result":
			toolResult = b.ID
		}
	}
	return text, toolResult
}

// The whole gateway (as Run wires it, with the Mini App server) on either
// service, with an orchestrator topic, two real workers, a fake Bot API, and
// a mock model, for both `[workers] update_delivery` settings:
//   - while worker A works, the Mini App lists both workers live (A
//     running, B completed) and the thread list's rollup counts them;
//   - each result gets one completion notice in the topic, before the
//     answer that reviews it;
//   - a user's message sent while the turn runs joins it (source user);
//   - steer: both results join the running turn too (source
//     worker_update), and no review turn follows; queue: both wait and run
//     as one batched review turn after it, delivered once.
//
// Every answer goes to topic 5 once, and both workers end completed.
func TestRealGatewayWorkerResultDelivery(t *testing.T) {
	for _, delivery := range []string{"steer", "queue"} {
		t.Run(delivery, func(t *testing.T) { workerResultDelivery(t, delivery) })
	}
}

func workerResultDelivery(t *testing.T, delivery string) {
	bin := sandbox.RustBinary(t)
	coordinator := sandbox.Coordinator(t)
	home, err := os.MkdirTemp("", "zw")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	root := t.TempDir()
	cfg := fmt.Sprintf("model = %q\n[workers]\nupdate_delivery = %q\n[telegram]\nallowlist_user_ids = [7]\nallowlist_chat_ids = [-100]\n", e2eModel, delivery)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var prompts []string
	gate := func() chan struct{} { return make(chan struct{}) }
	aStarted, releaseA, releaseTurn := gate(), gate(), gate()
	var aOnce, turnOnce sync.Once
	turnWaiting := gate()
	var workerIDs []string
	// turnDone: the turn's answer was given; reviews: the review turns'
	// last messages.
	turnDone := false
	var reviews []string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body := string(b)
		mu.Lock()
		prompts = append(prompts, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		text, result := lastMessage(body)
		answer := func(s string) { io.WriteString(w, e2eSSE(s)) }
		switch {
		case !strings.Contains(body, "ZDX Orchestrator") && strings.Contains(text, "TASK-A"):
			aOnce.Do(func() { close(aStarted) })
			select {
			case <-releaseA:
			case <-r.Context().Done():
				return
			}
			answer("RESULT-A")
		case !strings.Contains(body, "ZDX Orchestrator") && strings.Contains(text, "TASK-B"):
			answer("RESULT-B")
		case !strings.Contains(body, "ZDX Orchestrator"):
			answer("WORKER-?")
		case result == "toolu_cA":
			io.WriteString(w, e2eToolSSE("toolu_cB", "Create_Thread", map[string]any{"prompt": "TASK-B", "title": "worker b", "model": e2eModel, "root": root}))
		case result == "toolu_cB":
			// The turn waits here until both workers are done, then runs one
			// more tool round: its safe point takes what was steered in.
			turnOnce.Do(func() { close(turnWaiting) })
			select {
			case <-releaseTurn:
			case <-r.Context().Done():
				return
			}
			io.WriteString(w, e2eToolSSE("toolu_st", "Get_Thread_Status", map[string]any{}))
		case !turnDone && strings.Contains(body, `"tool_use_id":"toolu_st"`):
			// After the status round, with whatever joined the turn.
			mu.Lock()
			turnDone = true
			mu.Unlock()
			answer("TURN-DONE")
		case result != "":
			answer("TOOL-?")
		case turnDone && strings.Contains(text, "[worker update]"):
			mu.Lock()
			reviews = append(reviews, text)
			mu.Unlock()
			answer("BATCH-REVIEWED")
		case strings.Contains(text, "please start two workers"):
			io.WriteString(w, e2eToolSSE("toolu_cA", "Create_Thread", map[string]any{"prompt": "TASK-A", "title": "worker a", "model": e2eModel, "root": root}))
		default:
			answer("OK")
		}
	}))
	defer provider.Close()
	env := append([]string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.Getenv("TMPDIR"), "HOME=" + home, "ZDX_HOME=" + home,
		"ANTHROPIC_API_KEY=test-api-key", "ANTHROPIC_BASE_URL=" + provider.URL}, guardEnv...)

	logPath := filepath.Join(home, "service.log")
	logFile, _ := os.Create(logPath)
	defer logFile.Close()
	serviceLog := func() string { b, _ := os.ReadFile(logPath); return string(b) }
	cmd := exec.Command(bin, "--root", root, "engine", "serve")
	if coordinator != "" {
		cmd = exec.Command(coordinator, "coordinator", "--root", root, "serve", "--runner", bin)
	}
	cmd.Dir, cmd.Env = root, env
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	}()
	socket := engine.SocketPath(home)
	eng := engine.NewClient(socket)
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		_, err := eng.StatusReport(context.Background(), nil)
		if err == nil {
			break
		}
		if !errors.Is(err, engine.ErrRequestNotSent) || time.Since(start) > 30*time.Second {
			t.Fatalf("service not ready: %v\n%s", err, serviceLog())
		}
	}
	thread := "telegram--100-topic-5"
	setup, err := eng.SubmitFollow(context.Background(), engine.Submit{ThreadID: &thread, Root: root, Text: "setup"})
	if err != nil {
		t.Fatalf("create the orchestrator thread: %v\n%s", err, serviceLog())
	}
	for range setup.Turn.Events {
	}
	setup.Turn.Wait()

	// The thread's agent events: who each injected message came from.
	sub, err := chat.New(home, root).Subscribe(context.Background(), thread)
	if err != nil {
		t.Fatal(err)
	}
	var injected []string
	var injectedMu sync.Mutex
	go func() {
		for ev := range sub.Events {
			if ev.Type != chat.EventAgent {
				continue
			}
			var a struct{ Type, Source, Text string }
			if json.Unmarshal(ev.Inner, &a) == nil && a.Type == "user_message_injected" {
				first, _, _ := strings.Cut(a.Text, "\n")
				injectedMu.Lock()
				injected = append(injected, a.Source+": "+first)
				injectedMu.Unlock()
			}
		}
	}()

	tg := &e2eTelegram{nextID: 500}
	tg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if method == "getUpdates" {
			tg.mu.Lock()
			batch := tg.updates
			tg.updates = nil
			tg.mu.Unlock()
			if len(batch) == 0 {
				select {
				case <-r.Context().Done():
				case <-time.After(20 * time.Millisecond):
				}
			}
			io.WriteString(w, `{"ok":true,"result":[`+strings.Join(batch, ",")+`]}`)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		body := map[string]any{}
		_ = json.Unmarshal(raw, &body)
		body["method"] = method
		tg.mu.Lock()
		tg.nextID++
		id := tg.nextID
		tg.calls = append(tg.calls, body)
		tg.mu.Unlock()
		if method == "sendMessage" {
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"chat":{"id":-100,"type":"supergroup"},"date":1}}`, id)
			return
		}
		io.WriteString(w, `{"ok":true,"result":true}`)
	}))
	defer tg.srv.Close()

	settings := Settings{BotToken: token, AllowlistUserIDs: []int64{7}, AllowlistChatIDs: []int64{-100}, Root: root}
	settings.Server.Enabled, settings.Server.Port = true, 1
	addr := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Settings: settings, Socket: socket, Home: home, Log: quiet, DrainTimeout: 20 * time.Second,
			Telegram: telegram.Options{BaseURL: tg.srv.URL, Logger: quiet}, HTTPAddr: "127.0.0.1:0",
			Ready: func(a net.Addr) { addr <- a },
			Build: func(d Deps) (Components, error) {
				return BotComponents(d.Work, d, settings, ServiceParts(d, settings)), nil
			},
		})
	}()
	base := "http://" + (<-addr).String()
	defer func() {
		cancel()
		<-done
	}()
	wait := func(what string, pred func() bool) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); !pred(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				tg.mu.Lock()
				calls := fmt.Sprint(tg.calls)
				tg.mu.Unlock()
				mu.Lock()
				var lasts []string
				for i, body := range prompts {
					text, result := lastMessage(body)
					lasts = append(lasts, fmt.Sprintf("%d orch=%v result=%q %.200q", i, strings.Contains(body, "ZDX Orchestrator"), result, text))
				}
				mu.Unlock()
				t.Fatalf("timed out waiting for %s\nmodel requests:\n%s\ncalls: %s\nservice log:\n%s", what, strings.Join(lasts, "\n"), calls, serviceLog())
			}
		}
	}
	get := func(path string, out any) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, base+path, nil)
		req.Header.Set("Authorization", "tma "+initData(7, time.Now()))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || json.Unmarshal(b, out) != nil {
			t.Fatalf("GET %s: %d %s", path, resp.StatusCode, b)
		}
	}
	type workerRow struct {
		ThreadID   string  `json:"thread_id"`
		Title      string  `json:"title"`
		Status     string  `json:"status"`
		Live       bool    `json:"live"`
		QueueDepth int     `json:"queue_depth"`
		LastError  *string `json:"last_error"`
	}
	workers := func() map[string]workerRow {
		var body struct {
			Workers []workerRow `json:"workers"`
		}
		get("/api/threads/"+thread+"/workers", &body)
		out := map[string]workerRow{}
		for _, w := range body.Workers {
			out[w.Title] = w
		}
		return out
	}
	rollup := func() map[string]any {
		var body struct {
			Threads []struct {
				ID      string         `json:"id"`
				Workers map[string]any `json:"workers"`
			} `json:"threads"`
		}
		get("/api/threads", &body)
		for _, th := range body.Threads {
			if th.ID == thread {
				return th.Workers
			}
		}
		return nil
	}
	count := func(pred func(map[string]any) bool) int {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		n := 0
		for _, c := range tg.calls {
			if pred(c) {
				n++
			}
		}
		return n
	}
	index := func(pred func(map[string]any) bool) []int {
		tg.mu.Lock()
		defer tg.mu.Unlock()
		var out []int
		for i, c := range tg.calls {
			if pred(c) {
				out = append(out, i)
			}
		}
		return out
	}
	message := func(id int, text string) string {
		return fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,"message_thread_id":5,"is_topic_message":true,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":7,"is_bot":false},"text":%q}}`, id, id+10, text)
	}

	tg.push(message(1, "please start two workers"))
	select {
	case <-aStarted:
	case <-time.After(60 * time.Second):
		t.Fatalf("worker A never asked the model\n%s", serviceLog())
	}
	wait("worker b done and the turn waiting", func() bool {
		select {
		case <-turnWaiting:
		default:
			return false
		}
		return workers()["worker b"].Status == "completed"
	})
	// The Mini App, while worker A works.
	live := workers()
	if a, b := live["worker a"], live["worker b"]; len(live) != 2 || a.Status != "running" || !a.Live || b.Status != "completed" || !b.Live {
		t.Fatalf("the Mini App's live workers: %+v", live)
	}
	for _, w := range live {
		workerIDs = append(workerIDs, w.ThreadID)
	}
	if r := rollup(); r["total"] != float64(2) || r["running"] != float64(1) || r["settled"] != float64(1) || r["unknown"] != float64(0) {
		t.Fatalf("the thread list's worker rollup: %v", r)
	}
	// A user's message while the turn runs joins it.
	tg.push(message(2, "USER-STEER keep going"))
	// Polled, composed, and admitted while A still works.
	time.Sleep(1500 * time.Millisecond)
	close(releaseA)
	wait("both workers completed", func() bool {
		ws := workers()
		return ws["worker a"].Status == "completed" && ws["worker b"].Status == "completed"
	})
	// Both notices are out before the turn continues.
	notice := func(c map[string]any) bool {
		s, _ := c["text"].(string)
		return c["method"] == "sendMessage" && c["message_thread_id"] == float64(5) && strings.HasPrefix(s, "✅ Worker 🛠 ")
	}
	wait("both notices", func() bool { return count(notice) == 2 })
	close(releaseTurn)
	wait("the turn's answer", func() bool { return tg.sent(textIn(5, "TURN-DONE")) })
	review := "TURN-DONE"
	if delivery == "queue" {
		review = "BATCH-REVIEWED"
		wait("the batched review", func() bool { return tg.sent(textIn(5, "BATCH-REVIEWED")) })
	}
	wait("settled", func() bool {
		rep, err := eng.StatusReport(context.Background(), &thread)
		return err == nil && len(rep.Threads) == 1 && rep.Threads[0].Settled
	})
	time.Sleep(time.Second)

	mu.Lock()
	updateTurns, batched := len(reviews), 0
	for _, text := range reviews {
		if strings.Contains(text, "RESULT-A") && strings.Contains(text, "RESULT-B") {
			batched++
		}
	}
	mu.Unlock()
	injectedMu.Lock()
	got := append([]string(nil), injected...)
	injectedMu.Unlock()
	sources := map[string]int{}
	for _, s := range got {
		src, _, _ := strings.Cut(s, ": ")
		sources[src]++
	}
	switch delivery {
	case "steer":
		if updateTurns != 0 || sources["worker_update"] != 2 || sources["user"] != 1 {
			t.Fatalf("steer: both results and the user's message join the running turn, no review turn: %d review turns, injected %q", updateTurns, got)
		}
		if tg.sent(textIn(5, "BATCH-REVIEWED")) {
			t.Fatal("steer: a review turn ran")
		}
	case "queue":
		if updateTurns != 1 || batched != 1 || sources["worker_update"] != 0 || sources["user"] != 1 {
			t.Fatalf("queue: the user's message joins the turn; both results run as one review turn: %d review turns (%d batched), injected %q", updateTurns, batched, got)
		}
	}
	if n := count(textIn(5, "TURN-DONE")); n != 1 {
		t.Fatalf("one turn answer: %d", n)
	}
	if n := count(textIn(5, review)); n != 1 {
		t.Fatalf("one review answer: %d", n)
	}
	notices, answers := index(notice), index(textIn(5, review))
	if len(notices) != 2 || notices[1] > answers[0] {
		t.Fatalf("two notices, before the review answer: %v %v", notices, answers)
	}
	if n := count(func(c map[string]any) bool {
		return c["message_thread_id"] != nil && c["message_thread_id"] != float64(5)
	}); n != 0 {
		t.Fatalf("%d calls outside topic 5", n)
	}
	final := workers()
	if a, b := final["worker a"], final["worker b"]; a.Status != "completed" || b.Status != "completed" || a.QueueDepth != 0 || b.QueueDepth != 0 {
		t.Fatalf("both workers end completed: %+v", final)
	}
	if r := rollup(); r["total"] != float64(2) || r["settled"] != float64(2) {
		t.Fatalf("the final rollup: %v", r)
	}
	if coordinator != "" {
		turns := strings.Count(serviceLog(), " of thread "+thread+" runs in a Rust runner ")
		want := 2 // setup, the turn
		if delivery == "queue" {
			want = 3 // and the batched review
		}
		if turns != want {
			t.Fatalf("the coordinator ran %d turns of the thread, want %d\n%s", turns, want, serviceLog())
		}
	}
	t.Logf("%s: injected %q; workers %v", delivery, got, workerIDs)
}
