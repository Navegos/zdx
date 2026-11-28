package bot

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/gateway/internal/engine"
	"github.com/tallesborges/zdx/apps/gateway/internal/intake"
)

// voiceTopic is the forum topic the voice scenario runs in (not realThread's).
const voiceTopic = int64(7)

const voiceThread = "telegram--100-topic-7"

// A voice note, end to end through the engine socket (the Rust service or
// the Go coordinator, whose runner answers transcribe_audio with Rust's
// own function), with transcription configured in the chat root against a
// mock OpenAI-compatible endpoint and synthetic audio:
//   - the transcript reaches the turn's model request once and is saved
//     once in the user's message, after one transcription request; the
//     reply goes to the originating topic once, with its delivery records;
//   - a transcription provider failure is logged and the turn still runs
//     once with the saved path (the agent can tell the user), as the Rust
//     bot does;
//   - a model failure after a voice note shows one visible error in the
//     topic and runs nothing again (one model request, the message saved
//     once);
//   - a text message afterwards is answered as usual, with no
//     transcription request.
func TestRealRustVoiceNoteEndToEnd(t *testing.T) {
	var mu sync.Mutex
	var stt []string
	failSTT := false
	sttMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_ = req.ParseMultipartForm(1 << 20)
		name := ""
		if fh := req.MultipartForm.File["file"]; len(fh) == 1 {
			name = fh[0].Filename
		}
		mu.Lock()
		stt = append(stt, name)
		failing := failSTT
		mu.Unlock()
		if failing {
			http.Error(w, `{"error":{"message":"synthetic outage"}}`, http.StatusInternalServerError)
			return
		}
		io.WriteString(w, `{"text":"VOICE-TRANSCRIPT water the plants"}`)
	}))
	defer sttMock.Close()
	sttCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(stt)
	}

	var r *realRust
	r = startRealRust(t, func(ctx context.Context, n int, w http.ResponseWriter) {
		r.mu.Lock()
		body := r.requests[n]
		r.mu.Unlock()
		_, last, _ := lastTurn(body)
		switch {
		case strings.Contains(last, "MODEL-FAILS"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"synthetic model refusal"}}`)
		case strings.Contains(last, "plain text please"):
			answer("TEXT-ANSWER")(ctx, n, w)
		default:
			answer(fmt.Sprintf("VOICE-ANSWER-%d", n+1))(ctx, n, w)
		}
	})
	if err := r.eng.RequireAll(context.Background(), engine.CapTranscribeAudio, engine.CapPrepareImage); err != nil {
		t.Fatalf("the service serves the media operations: %v", err)
	}
	root := r.h.RootForChat(-100)
	if err := os.MkdirAll(filepath.Join(root, ".zdx"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf("[transcription]\nmodel = \"openai:whisper-1\"\n\n[providers.openai]\napi_key = \"test-stt-key\"\nbase_url = %q\n", sttMock.URL)
	if err := os.WriteFile(filepath.Join(root, ".zdx", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	r.tg.files = map[string]string{"docs/v1": "OggS synthetic one", "docs/v2": "OggS synthetic two", "docs/v3": "OggS synthetic three"}
	store := filepath.Join(r.home, "telegram")
	media := testMedia{eng: r.eng, root: root}
	r.h.Attachments = &intake.Collector{Files: r.h.Telegram, Store: intake.DirStore{Root: store}, Transcriber: media, Images: media, Log: quiet}
	base := fmt.Sprintf(`"chat":{"id":-100,"type":"supergroup","is_forum":true},"message_thread_id":%d,"from":{"id":7,"is_bot":false}`, voiceTopic)
	voice := func(id int64, file, caption string) {
		extra := ""
		if caption != "" {
			extra = fmt.Sprintf(`,"caption":%q`, caption)
		}
		r.h.Dispatch(context.Background(), Incoming{Message: msg(t, fmt.Sprintf(`{"message_id":%d,%s,"voice":{"file_id":%q,"mime_type":"audio/ogg","file_size":18}%s}`, id, base, file, extra))})
	}
	settle := func(what string) {
		t.Helper()
		r.waitFor(what, 30*time.Second, func() bool { return r.settled(voiceThread) })
		r.h.Wait()
	}
	userTexts := func() []string { return threadMessages(r, voiceThread, "user") }

	// 1. A voice note with a transcript.
	voice(42, "v1", "")
	r.waitFor("the first answer", 30*time.Second, func() bool { return r.sent("VOICE-ANSWER-1") })
	settle("settled after the first voice note")
	if sttCount() != 1 || r.modelRequests() != 1 {
		t.Fatalf("one transcription and one model request: %d %d", sttCount(), r.modelRequests())
	}
	r.mu.Lock()
	first := r.requests[0]
	r.mu.Unlock()
	if _, last, _ := lastTurn(first); strings.Count(last, "VOICE-TRANSCRIPT water the plants") != 1 {
		t.Fatalf("the transcript reaches the turn once:\n%s", last)
	}
	if users := userTexts(); len(users) != 1 || strings.Count(users[0], "VOICE-TRANSCRIPT water the plants") != 1 {
		t.Fatalf("the message is saved once with its transcript: %q", users)
	}
	r.requireSentIn("VOICE-ANSWER-1", -100, voiceTopic)
	if n := len(r.sendsOf("VOICE-ANSWER-1")); n != 1 {
		t.Fatalf("the reply is sent once: %d", n)
	}
	if d := r.events(voiceThread, "delivery"); len(d) != 2 || d[0]["topic_id"] != float64(voiceTopic) {
		t.Fatalf("pending and final delivery records for topic %d: %v", voiceTopic, d)
	}

	// 2. The transcription provider fails: the turn runs once with the
	// saved path and no transcript.
	mu.Lock()
	failSTT = true
	mu.Unlock()
	voice(43, "v2", "")
	r.waitFor("the second answer", 30*time.Second, func() bool { return r.sent("VOICE-ANSWER-2") })
	settle("settled after the failed transcription")
	r.mu.Lock()
	second := r.requests[1]
	r.mu.Unlock()
	if _, last, _ := lastTurn(second); strings.Contains(last, "VOICE-TRANSCRIPT") || !strings.Contains(last, filepath.Join(store, "-100", "43_")) {
		t.Fatalf("a failed transcription keeps the saved path, no transcript:\n%s", last)
	}
	if sttCount() != 2 || r.modelRequests() != 2 || len(r.sendsOf("VOICE-ANSWER-2")) != 1 || len(userTexts()) != 2 {
		t.Fatalf("one more transcription, model request, answer, and message: %d %d %d %d", sttCount(), r.modelRequests(), len(r.sendsOf("VOICE-ANSWER-2")), len(userTexts()))
	}
	r.requireSentIn("VOICE-ANSWER-2", -100, voiceTopic)

	// 3. The model refuses the turn of a voice note: one visible error,
	// nothing run again.
	mu.Lock()
	failSTT = false
	mu.Unlock()
	voice(44, "v3", "MODEL-FAILS")
	// The error replaces the turn's status line, which was sent in the
	// topic: count it, and check where its status line went.
	failed := func() int {
		n := 0
		inTopic := map[float64]bool{}
		for _, c := range r.tg.calls {
			if c.method == "sendMessage" && c.body["chat_id"] == float64(-100) && c.body["message_thread_id"] == float64(voiceTopic) {
				inTopic[float64(c.id)] = true
			}
			if s, _ := c.body["text"].(string); strings.HasPrefix(s, "❌ Request failed.") && strings.Contains(s, "synthetic model refusal") {
				if c.method == "editMessageText" && !inTopic[toFloat(c.body["message_id"])] {
					t.Errorf("the error edits a message outside topic %d: %v", voiceTopic, c.body)
				}
				n++
			}
		}
		return n
	}
	r.waitFor("the visible error", 30*time.Second, func() bool {
		r.tg.mu.Lock()
		defer r.tg.mu.Unlock()
		return failed() == 1
	})
	settle("settled after the failed turn")
	time.Sleep(500 * time.Millisecond)
	r.tg.mu.Lock()
	errors := failed()
	r.tg.mu.Unlock()
	if errors != 1 || r.modelRequests() != 3 || sttCount() != 3 {
		t.Fatalf("one error, one model request, one transcription: %d %d %d", errors, r.modelRequests(), sttCount())
	}
	if users := userTexts(); len(users) != 3 || count(users, "MODEL-FAILS") != 1 {
		t.Fatalf("the failed turn's message is saved once: %q", users)
	}

	// 4. Ordinary text afterwards.
	in := userMessage(t, 45, "plain text please")
	in.Message.ThreadID = func() *int64 { v := voiceTopic; return &v }()
	r.h.Dispatch(context.Background(), in)
	r.waitFor("the text answer", 30*time.Second, func() bool { return r.sent("TEXT-ANSWER") })
	settle("settled after the text")
	if sttCount() != 3 || r.modelRequests() != 4 || len(r.sendsOf("TEXT-ANSWER")) != 1 {
		t.Fatalf("text needs no transcription and is answered once: %d %d", sttCount(), r.modelRequests())
	}
	r.requireSentIn("TEXT-ANSWER", -100, voiceTopic)
	r.requireRunner(voiceThread, 4)
	if r.coordinator != "" {
		if all := strings.Count(r.log(), " runs in a Rust runner "); all != 4 {
			t.Fatalf("the four turns are the coordinator's only turns: %d\n%s", all, r.log())
		}
	}
	for _, c := range r.tg.of("sendMessage") {
		if c.body["message_thread_id"] != float64(voiceTopic) {
			t.Fatalf("a message went outside topic %d: %v", voiceTopic, c.body)
		}
	}
}

func toFloat(v any) float64 {
	f, _ := v.(float64)
	return f
}
