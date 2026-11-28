package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
)

// guardEnv sends every non-loopback request of a child to a closed
// loopback port: only the test's mocks answer.
var guardEnv = []string{"HTTPS_PROXY=http://127.0.0.1:9", "HTTP_PROXY=http://127.0.0.1:9", "ALL_PROXY=http://127.0.0.1:9", "NO_PROXY=127.0.0.1,localhost"}

// The bot started as the service starts it, on the Go coordinator: the
// real `zdx-go coordinator serve` (runner: the real zdx) owns the socket of
// a temp home; the real `zdx-go gateway preflight` binary says it is
// ready; then Serve (the bot service's startup: pidfile, the settings
// `zdx telegram settings` resolves, the Mini App build, supervision, Run)
// runs against it with a fake Bot API and a loopback Mini App server. A
// polled topic message gets its answer; Mini App feedback gets the chat
// notice and one answer in the same topic, and a retry is a duplicate.
// The turns ran in the coordinator's runner.
func TestRealGatewayServesOnTheCoordinator(t *testing.T) {
	// Only a coordinator run applies: a run against the Rust service skips
	// it, strict or not (strict fails only what a run should have
	// checked). In a coordinator run a missing zdx still fails strict.
	coordinator := sandbox.Coordinator(t)
	if coordinator == "" {
		t.Skip("a coordinator-only check: " + sandbox.CoordinatorEnv + " is not set, so this run serves the socket with the Rust service")
	}
	bin := sandbox.RustBinary(t)
	home, err := os.MkdirTemp("", "zc")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	root := t.TempDir()
	cfg := fmt.Sprintf("model = %q\n[telegram]\nbot_token = %q\nallowlist_user_ids = [7]\nallowlist_chat_ids = [-100]\n[telegram.server]\nenabled = true\nport = 4141\n", e2eModel, token)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var prompts []string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		prompts = append(prompts, string(b))
		n := len(prompts)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, e2eSSE(fmt.Sprintf("CO-ANSWER-%d", n)))
	}))
	defer provider.Close()
	env := append([]string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.Getenv("TMPDIR"), "HOME=" + home, "ZDX_HOME=" + home,
		"ANTHROPIC_API_KEY=test-api-key", "ANTHROPIC_BASE_URL=" + provider.URL}, guardEnv...)

	logPath := filepath.Join(home, "coordinator.log")
	logFile, _ := os.Create(logPath)
	defer logFile.Close()
	coordinatorLog := func() string { b, _ := os.ReadFile(logPath); return string(b) }
	cmd := exec.Command(coordinator, "coordinator", "--root", root, "serve", "--runner", bin)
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
	for start := time.Now(); ; time.Sleep(20 * time.Millisecond) {
		_, err := engine.NewClient(socket).StatusReport(context.Background(), nil)
		if err == nil {
			break
		}
		if !errors.Is(err, engine.ErrRequestNotSent) || time.Since(start) > 30*time.Second {
			t.Fatalf("coordinator not ready: %v\n%s", err, coordinatorLog())
		}
	}

	webDist := t.TempDir()
	if err := os.WriteFile(filepath.Join(webDist, "index.html"), []byte("<html>synthetic shell</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The preflight the bot service install runs, as its binary.
	pf := exec.Command(coordinator, "gateway", "preflight", "--root", root, "--json", "--zdx", bin, "--web-dist", webDist)
	pf.Dir, pf.Env = root, env
	out, err := pf.Output()
	var result PreflightResult
	if err != nil || json.Unmarshal(out, &result) != nil {
		t.Fatalf("preflight: %v %s", err, out)
	}
	if !result.Ready || len(result.Problems) != 0 || len(result.Warnings) != 0 {
		t.Fatalf("preflight against the coordinator: %s", out)
	}

	tg := &e2eTelegram{nextID: 500}
	tg.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if method == "getUpdates" {
			tg.mu.Lock()
			tg.polls++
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

	gwLog := &lockedLog{}
	logger := slog.New(slog.NewTextHandler(gwLog, nil))
	addr := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, ServeOptions{
			Home: home, Root: root, Zdx: bin, Env: env, WebDist: webDist,
			Telegram: telegram.Options{BaseURL: tg.srv.URL, Logger: quiet}, HTTPAddr: "127.0.0.1:0",
			Ready: func(a net.Addr) { addr <- a }, DrainTimeout: 20 * time.Second, Log: logger,
		})
	}()
	var base string
	select {
	case a := <-addr:
		base = "http://" + a.String()
	case err := <-done:
		t.Fatalf("serve ended at startup: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("serve never became ready")
	}
	wait := func(what string, pred func() bool) {
		t.Helper()
		for deadline := time.Now().Add(45 * time.Second); !pred(); time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				tg.mu.Lock()
				calls := fmt.Sprint(tg.calls)
				tg.mu.Unlock()
				g := gwLog.String()
				t.Fatalf("timed out waiting for %s\ncalls: %s\ngateway log:\n%s\ncoordinator log:\n%s", what, calls, g, coordinatorLog())
			}
		}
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

	tg.push(`{"update_id":1,"message":{"message_id":11,"message_thread_id":5,"is_topic_message":true,"chat":{"id":-100,"type":"supergroup","is_forum":true},"from":{"id":7,"is_bot":false},"text":"hello coordinator"}}`)
	wait("the reply", func() bool { return tg.sent(textIn(5, "CO-ANSWER-1")) })

	thread := "telegram--100-topic-5"
	art := filepath.Join(home, "artifacts", "threads", thread)
	if err := os.MkdirAll(art, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(art, "report.html"), []byte("<html><body><h1>Hi</h1></body></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) (int, []byte) {
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		req.Header.Set("Authorization", "tma "+initData(7, time.Now()))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	status, vb := do(http.MethodGet, "/api/threads/"+thread+"/artifacts/version?path=report.html", "")
	var version struct {
		SHA256 string `json:"sha256"`
	}
	if status != 200 || json.Unmarshal(vb, &version) != nil || version.SHA256 == "" {
		t.Fatalf("version %d %s", status, vb)
	}
	if status, b := do(http.MethodGet, "/api/monitor", ""); status != 200 || !bytes.Contains(b, []byte(`"services"`)) {
		t.Fatalf("monitor %d %.300s", status, b)
	}
	submission, _ := json.Marshal(map[string]any{
		"submission_id": "sub-co-0001", "artifact_path": "report.html", "artifact_sha256": version.SHA256,
		"annotations": []any{map[string]any{"intent": "change", "comment": "Make the heading blue", "target": map[string]any{"kind": "page"}}},
	})
	feedbackPath := "/api/threads/" + thread + "/artifacts/feedback"
	if status, b := do(http.MethodPost, feedbackPath, string(submission)); status != http.StatusAccepted || !strings.Contains(string(b), `"queued"`) {
		t.Fatalf("feedback %d %s\n%s", status, b, coordinatorLog())
	}
	wait("the feedback notice", func() bool {
		return tg.sent(textIn(5, "📝 Feedback on <b>report.html</b> from the Mini App (1 note)."))
	})
	wait("the feedback answer", func() bool { return tg.sent(textIn(5, "CO-ANSWER-2")) })
	if status, b := do(http.MethodPost, feedbackPath, string(submission)); status != http.StatusOK || !strings.Contains(string(b), `"duplicate"`) {
		t.Fatalf("again %d %s", status, b)
	}
	// A refusal: another sender's chat is not allowed; nothing is queued.
	if status, b := do(http.MethodPost, "/api/threads/telegram--200-topic-1/artifacts/feedback", string(submission)); status < 400 {
		t.Fatalf("feedback into a chat outside the allowlist: %d %s", status, b)
	}
	time.Sleep(500 * time.Millisecond)
	mu.Lock()
	requests := len(prompts)
	last := prompts[len(prompts)-1]
	mu.Unlock()
	if requests != 2 || !strings.Contains(last, "Make the heading blue") {
		t.Fatalf("model requests %d (want the message and one feedback turn); last %.400s", requests, last)
	}
	if n := count(func(c map[string]any) bool {
		s, _ := c["text"].(string)
		return strings.HasPrefix(s, "📝 Feedback on")
	}); n != 1 {
		t.Fatalf("feedback notices %d, want 1", n)
	}
	if n := count(textIn(5, "CO-ANSWER-2")); n != 1 {
		t.Fatalf("feedback answers %d, want 1", n)
	}
	if n := count(func(c map[string]any) bool {
		return c["message_thread_id"] != nil && c["message_thread_id"] != float64(5)
	}); n != 0 {
		t.Fatalf("%d calls went to another topic", n)
	}
	if log := coordinatorLog(); strings.Count(log, "runs in a Rust runner") != 2 || !strings.Contains(log, "artifact feedback queued") {
		t.Fatalf("the coordinator did not run both turns:\n%s", log)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// lockedLog collects the gateway's log for failure messages.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
