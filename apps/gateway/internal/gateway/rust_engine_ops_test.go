package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
)

// coordinatorUnserved are the service capabilities the Go coordinator does
// not serve yet: against it, preflight must name exactly these, so the
// gateway refuses it until they are served.
var coordinatorUnserved = []string{engine.CapFeedbackSubmit, engine.CapArtifactViews, engine.CapMonitorViews}

func sendTo(chat float64, prefix string) func(flowCall) bool {
	return func(c flowCall) bool {
		return c.Method == "sendMessage" && c.Body["chat_id"] == chat && strings.HasPrefix(flowText(c), prefix)
	}
}

// The engine operations of /new, the chat default model, /btw, and the Git
// routes' thread_root through the whole gateway, on either service: the
// Rust engine service, or (sandbox.CoordinatorEnv) the Go coordinator with
// that zdx as its runner. The same checks pass on both, so the
// coordinator's answers are the service's. Preflight is ready against the
// Rust service and names exactly coordinatorUnserved against the
// coordinator. A recap whose helper model fails shows the helper's error.
// No step uses an operation the coordinator does not serve.
func TestRealGatewayEngineOps(t *testing.T) {
	// Every helper model is the mock's: nothing may pick a default
	// provider.
	cfg := fmt.Sprintf("model = %q\ntitle_model = %q\ntldr_model = %q\nhandoff_model = %q\nprompt_builder_model = %q\n[telegram]\nbot_token = \"1:SYNTHETIC\"\nallowlist_user_ids = [7]\nallowlist_chat_ids = [-100, -200, -300]\n",
		flowModel, flowModel, flowModel, flowModel, flowModel)
	g := startRealGateway(t, cfg)
	ctx := context.Background()
	if err := os.MkdirAll(filepath.Join(g.root, ".zdx"), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("preflight", func(t *testing.T) {
		env := []string{"PATH=" + os.Getenv("PATH"), "TMPDIR=" + os.Getenv("TMPDIR"), "HOME=" + g.home, "ZDX_HOME=" + g.home}
		r := Preflight(ctx, PreflightOptions{Home: g.home, Root: g.root, Zdx: os.Getenv("ZDX_GATEWAY_RUST_ZDX"), Env: env})
		want := g.unserved()
		if r.Ready != (len(want) == 0) || !slices.Equal(r.Problems, want) || len(r.Warnings) != 0 {
			t.Fatalf("preflight %+v, want problems %q", r, want)
		}
	})

	t.Run("new clears a group's history", func(t *testing.T) {
		const thread = "telegram--300"
		file := filepath.Join(g.home, "threads", thread+".jsonl")
		from := g.mark()
		g.sayGroup("first synthetic question")
		g.wait("the first answer", from, sendTo(-300, "MOCK-"))
		g.waitSettled(thread)

		from = g.mark()
		g.sayGroup(slowMark + " question")
		for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			g.mu.Lock()
			asked := len(g.prompts) > 0 && strings.Contains(g.prompts[len(g.prompts)-1], slowMark)
			g.mu.Unlock()
			if asked {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the slow turn never asked its model")
			}
		}
		g.sayGroup("/new")
		refused := g.wait("the refusal", from, sendTo(-300, "❌"))
		if got := flowText(refused); got != "❌ thread '"+thread+"' has work queued or running; cancel it first" {
			t.Fatalf("refusal %q", got)
		}
		if _, err := os.Stat(file); err != nil {
			t.Fatalf("a refused /new deleted the thread: %v", err)
		}
		g.releaseSlow()
		g.wait("the slow answer", from, sendTo(-300, "MOCK-"))
		g.waitSettled(thread)

		from = g.mark()
		g.sayGroup("/new")
		g.wait("the reset", from, sendTo(-300, "History cleared. Start a new conversation anytime."))
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("the thread file is still there: %v", err)
		}
		g.sayGroup("after the reset")
		g.wait("the answer after the reset", from, sendTo(-300, "MOCK-"))
		g.waitSettled(thread)
		b, err := os.ReadFile(file)
		if err != nil || strings.Contains(string(b), "first synthetic question") || !strings.Contains(string(b), "after the reset") {
			t.Fatalf("the new history: %s %v", b, err)
		}
	})

	t.Run("general sets the chat default", func(t *testing.T) {
		config := filepath.Join(g.root, ".zdx", "config.toml")
		from := g.mark()
		g.say(0, "/model set anthropic:claude-sonnet-5-5")
		g.wait("the default set", from, sendIn(0, "✅ Default model set to <code>anthropic:claude-sonnet-5-5</code>."))
		if b, err := os.ReadFile(config); err != nil || !strings.Contains(string(b), "claude-sonnet-5-5") {
			t.Fatalf("workspace config %s %v", b, err)
		}
		from = g.mark()
		g.say(0, "/model set mode:gone")
		g.wait("the refusal", from, sendIn(0, "❌"))

		from = g.mark()
		g.say(0, "/model")
		card := g.wait("the chat model picker", from, sendIn(0, "Current model"))
		g.tap(card.ID, 0, "Anthropic")
		g.wait("the models", from, func(c flowCall) bool {
			_, ok := g.tg.button(card.ID, "claude-opus-5-5")
			return c.Method == "editMessageText" && ok
		})
		g.tap(card.ID, 0, "claude-opus-5-5")
		g.wait("the thinking levels", from, func(c flowCall) bool {
			_, ok := g.tg.button(card.ID, "high")
			return c.Method == "editMessageText" && ok
		})
		picked := g.mark()
		g.tap(card.ID, 0, "high")
		g.wait("the chat default set", picked, func(c flowCall) bool {
			return c.Method == "editMessageText" && strings.Contains(flowText(c), "claude-opus-5-5")
		})
		if b, err := os.ReadFile(config); err != nil || !strings.Contains(string(b), "claude-opus-5-5") {
			t.Fatalf("workspace config %s %v", b, err)
		}
		// The rest runs on the flow model again.
		g.say(0, "/model set "+flowModel)
		g.wait("the default reset", from, sendIn(0, "✅ Default model set to <code>"+flowModel+"</code>."))
	})

	t.Run("btw opens a side topic and the git routes find its root", func(t *testing.T) {
		const source = "telegram--100-topic-5"
		from := g.mark()
		g.say(5, "synthetic source question")
		g.wait("the source answer", from, sendIn(5, "MOCK-"))
		g.waitSettled(source)

		from = g.mark()
		g.say(5, "/btw")
		g.wait("the /btw ask", from, func(c flowCall) bool { return c.Method == "sendMessage" && flowTopic(c) == 5 })
		g.say(5, "what is the synthetic weather")
		side := g.wait("the side topic", from, func(c flowCall) bool { return c.Method == "createForumTopic" })
		sideTopic := side.Body["topic"].(float64)
		g.wait("the side answer", from, sendIn(sideTopic, "MOCK-"))
		g.wait("the side notice", from, sendIn(5, "💬 <b>Side question created</b>"))
		sideThread := fmt.Sprintf("telegram--100-topic-%d", int64(sideTopic))
		g.waitSettled(sideThread)
		meta, err := os.ReadFile(filepath.Join(g.home, "threads", sideThread+".jsonl"))
		if err != nil || !strings.Contains(string(meta), `"handoff_from":"`+source+`"`) {
			t.Fatalf("the side thread's lineage: %s %v", meta, err)
		}
		g.mu.Lock()
		seeded := strings.Contains(g.prompts[len(g.prompts)-1], "what is the synthetic weather")
		g.mu.Unlock()
		if !seeded {
			t.Fatal("the side turn did not get the question")
		}

		if out, err := exec.Command("git", "-C", g.root, "init", "-q").CombinedOutput(); err != nil {
			t.Fatalf("git init: %s %v", out, err)
		}
		if err := os.WriteFile(filepath.Join(g.root, "synthetic.txt"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mini := &MiniAppEngine{Client: g.eng}
		for _, id := range []string{source, sideThread, ""} {
			body, err := mini.GitStatus(ctx, id)
			if err != nil || !strings.Contains(string(body), "synthetic.txt") {
				t.Fatalf("git status of %q: %s %v", id, body, err)
			}
		}
		out, err := g.eng.View(ctx, engine.View{Op: engine.ViewThreadRoot, ThreadID: ptrTo(source)})
		var sel struct {
			RootPath     string `json:"root_path"`
			FallbackRoot string `json:"fallback_root"`
		}
		if err != nil || json.Unmarshal(out.Body, &sel) != nil || !sameDir(sel.RootPath, g.root) || !sameDir(sel.FallbackRoot, g.root) {
			t.Fatalf("thread_root %s %v", out.Body, err)
		}
		if _, err := g.eng.View(ctx, engine.View{Op: engine.ViewThreadRoot, ThreadID: ptrTo("../escape")}); err == nil {
			t.Fatal("thread_root took an invalid id")
		}
	})

	t.Run("a failed recap shows the helper's error and the topic goes on", func(t *testing.T) {
		const thread = "telegram--100-topic-5"
		from := g.mark()
		g.failing.Store(true)
		g.say(5, "/tldr")
		failed := g.wait("the failed recap", from, editTo("⚠️ TLDR failed:"))
		g.failing.Store(false)
		if !strings.Contains(flowText(failed), "synthetic refusal") {
			t.Fatalf("the recap error %q", flowText(failed))
		}
		from = g.mark()
		g.say(5, "/tldr")
		g.wait("the recap", from, editTo("📝 <b>TLDR</b>"))
		g.say(5, "after the recap")
		g.wait("the answer", from, sendIn(5, "MOCK-"))
		g.waitSettled(thread)
	})

	if g.coordinator {
		b, _ := os.ReadFile(g.logPath)
		if !strings.Contains(string(b), "zdx-go coordinator: serving") || !strings.Contains(string(b), "runs in a Rust runner") {
			t.Fatalf("the Go coordinator did not serve these turns:\n%s", b)
		}
	}
}
