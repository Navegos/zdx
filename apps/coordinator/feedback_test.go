//go:build unix

package coordinator

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tallesborges/zdx/apps/shared/protocol"
)

// prepareCase answers a fake runner's coordinator_feedback_prepare: it logs
// the line to $DIR/prepares, waits for $DIR/release, and answers a
// duplicate receipt.
const prepareCase = `case " $* " in *" thread-op "*)
IFS= read -r line
case "$line" in *coordinator_feedback_prepare*)
printf '%s\n' "$line" >> "$DIR/prepares"
while [ ! -e "$DIR/release" ]; do sleep 0.05; done
echo '{"reply":"feedback_prepared","status":"duplicate","receipt":{"status":"duplicate","thread_id":"telegram-7","annotations":0,"stale":false}}'
exit 0;; esac;; esac
`

func feedbackLine(id string) string {
	return `{"op":"feedback_submit","thread_id":"telegram-7","user_id":7,"root":"/r","submission":"{\"submission_id\":\"` + id + `\"}"}`
}

// The gate: FeedbackConcurrency submissions are prepared at once, the next
// is busy, and an id being sent is in_flight; once they end, the same id
// is sent again. A duplicate's receipt is the runner's, as a feedback
// reply.
func TestServerGatesFeedback(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	served(t, f, f.runner(prepareCase+echoRunner), []string{"PATH=/usr/bin:/bin"})
	var wg sync.WaitGroup
	replies := make(chan map[string]any, FeedbackConcurrency)
	for i := range FeedbackConcurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			replies <- raw(t, f.home, feedbackLine("sub-"+itoa(i)))
		}()
	}
	for deadline := time.Now().Add(10 * time.Second); strings.Count(f.read("prepares"), "\n") < FeedbackConcurrency; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("prepares %q", f.read("prepares"))
		}
	}
	if reply := raw(t, f.home, feedbackLine("sub-0")); reply["code"] != "in_flight" {
		t.Fatalf("the same id: %v", reply)
	}
	if reply := raw(t, f.home, feedbackLine("sub-other")); reply["code"] != "busy" || reply["message"] != "Another feedback upload is in progress. Try again in a moment." {
		t.Fatalf("a third: %v", reply)
	}
	f.touch("release")
	wg.Wait()
	close(replies)
	for reply := range replies {
		if reply["reply"] != "feedback" || reply["status"] != "duplicate" || reply["thread_id"] != "telegram-7" {
			t.Fatalf("%v", reply)
		}
	}
	if reply := raw(t, f.home, feedbackLine("sub-0")); reply["reply"] != "feedback" {
		t.Fatalf("the same id after: %v", reply)
	}
}

// queueCase answers a fake runner's feedback operations as Rust does for
// one bundle: prepare is a duplicate once $DIR/marked exists, else a
// prepared ordinary routed note; a mark writes (queued) or removes the
// marker, and a queued mark waits for $DIR/markgo after writing it.
const queueCase = `case " $* " in *" thread-op "*)
IFS= read -r line
case "$line" in *coordinator_feedback_prepare*)
echo prepare >> "$DIR/prepares"
if [ -e "$DIR/marked" ]; then
echo '{"reply":"feedback_prepared","status":"duplicate","receipt":{"status":"duplicate","thread_id":"telegram-7","annotations":1,"stale":false}}'
else
echo '{"reply":"feedback_prepared","status":"prepared","thread_id":"telegram-7","submission_id":"sub-1","kind":"ordinary","route":{"chat":-100,"topic":5},"root":"'"$DIR"'","text":"FEEDBACK-NOTE","images":[],"annotations":1,"stale":false,"artifact_name":"page.html"}'
fi
exit 0;;
*coordinator_feedback_mark*'"queued":true'*)
touch "$DIR/marked"
while [ ! -e "$DIR/markgo" ]; do sleep 0.02; done
echo '{"reply":"feedback_marked"}'; exit 0;;
*coordinator_feedback_mark*)
rm -f "$DIR/marked"; echo '{"reply":"feedback_marked"}'; exit 0;;
esac;; esac
`

func threadSettled(t *testing.T, home, thread string) bool {
	t.Helper()
	report, _ := raw(t, home, `{"op":"status","thread_id":"`+thread+`"}`)["report"].(map[string]any)
	threads, _ := report["threads"].([]any)
	for _, x := range threads {
		if th, _ := x.(map[string]any); th["thread_id"] == thread {
			return th["settled"] == true
		}
	}
	return report["settled"] == true
}

// A client that goes away while its feedback is being queued, then sends
// the same submission again (the Mini App's retry): while the first is
// still being queued the thread is not settled and the retry is
// in_flight, a legitimate answer that queues nothing; once the thread
// reports settled, the retry is never in_flight and is the duplicate the
// marker makes it; the note runs exactly once.
func TestFeedbackRetryAfterADisconnectRunsOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	served(t, f, f.runner(queueCase+echoRunner), []string{"PATH=/usr/bin:/bin"})
	conn, err := net.Dial("unix", protocol.SocketPath(f.home))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write([]byte(feedbackLine("sub-1") + "\n")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); !f.exists("marked"); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the marker was never written")
		}
	}
	conn.Close() // the user closes the Mini App mid-send
	if threadSettled(t, f.home, "telegram-7") {
		t.Fatal("the thread is settled while its feedback is being queued")
	}
	if reply := raw(t, f.home, feedbackLine("sub-1")); reply["code"] != "in_flight" {
		t.Fatalf("a retry while the first is queued: %v", reply)
	}
	f.touch("markgo")
	for deadline := time.Now().Add(20 * time.Second); !threadSettled(t, f.home, "telegram-7"); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never settled; log %q", f.read("log"))
		}
	}
	reply := raw(t, f.home, feedbackLine("sub-1"))
	if reply["reply"] != "feedback" || reply["status"] != "duplicate" {
		t.Fatalf("the retry once settled: %v", reply)
	}
	if log := f.read("log"); strings.Count(log, "start FEEDBACK-NOTE") != 1 || strings.Count(log, "end FEEDBACK-NOTE") != 1 {
		t.Fatalf("the note ran %q, want once", log)
	}
	if n := strings.Count(f.read("prepares"), "prepare"); n != 2 {
		t.Fatalf("%d prepares, want 2 (the first and the settled retry; the in_flight one prepares nothing)", n)
	}
}
